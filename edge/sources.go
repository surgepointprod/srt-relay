package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/surgepointprod/srt-relay/internal/control"
	"github.com/surgepointprod/srt-relay/internal/srt"
	"github.com/surgepointprod/srt-relay/internal/zcam"
)

// ChunkSize is 7 MPEG-TS packets, the standard SRT live payload.
const ChunkSize = 1316

// Source produces MPEG-TS chunks and (optionally) accepts bitrate changes.
type Source interface {
	Run(ctx context.Context, out func([]byte))
	SetBitrate(kbps int) error // returns errBitrateUnsupported if not controllable
	Status() *control.EncoderStatus
}

var errBitrateUnsupported = errors.New("bitrate not controllable for this input")

// readChunks splits a TS byte stream into 1316-byte chunks.
func readChunks(r io.Reader, out func([]byte), bytesIn *atomic.Int64) error {
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		buf := make([]byte, ChunkSize)
		n, err := io.ReadFull(br, buf)
		if n > 0 {
			bytesIn.Add(int64(n))
			out(buf[:n])
		}
		if err != nil {
			if errors.Is(err, io.ErrUnexpectedEOF) {
				return io.EOF
			}
			return err
		}
	}
}

// ---- ffmpeg-backed source (Z CAM remux, SDI encode) ----

type ffmpegSource struct {
	name     string
	bin      string
	args     func(kbps int) []string
	mu       sync.Mutex
	cmd      *exec.Cmd
	kbps     int
	restarts int
	lastErr  string
	running  bool
	codec    string
	bytesIn  atomic.Int64
	rate     float64
	lastRate time.Time
	lastByte int64
	restart  chan struct{}
	liveRate bool // bitrate changes need an encoder restart
}

func (f *ffmpegSource) Run(ctx context.Context, out func([]byte)) {
	for ctx.Err() == nil {
		f.mu.Lock()
		args := f.args(f.kbps)
		cmd := exec.CommandContext(ctx, f.bin, args...)
		f.cmd = cmd
		f.mu.Unlock()
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			f.setErr(err)
			return
		}
		stderr, _ := cmd.StderrPipe()
		if err := cmd.Start(); err != nil {
			f.setErr(err)
			time.Sleep(time.Second)
			continue
		}
		f.mu.Lock()
		f.running = true
		f.mu.Unlock()
		log.Printf("%s: %s %s", f.name, f.bin, strings.Join(args, " "))
		go func() {
			sc := bufio.NewScanner(stderr)
			for sc.Scan() {
				line := sc.Text()
				f.mu.Lock()
				f.lastErr = line
				f.mu.Unlock()
				log.Printf("%s ffmpeg: %s", f.name, line)
			}
		}()
		_ = readChunks(stdout, out, &f.bytesIn)
		_ = cmd.Wait()
		f.mu.Lock()
		f.running = false
		f.restarts++
		f.mu.Unlock()
		if ctx.Err() != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-f.restart:
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func (f *ffmpegSource) setErr(err error) {
	f.mu.Lock()
	f.lastErr = err.Error()
	f.mu.Unlock()
}

// SetBitrate restarts the encoder at the new rate (SDI path).
func (f *ffmpegSource) SetBitrate(kbps int) error {
	if !f.liveRate {
		return errBitrateUnsupported
	}
	f.mu.Lock()
	if kbps == f.kbps {
		f.mu.Unlock()
		return nil
	}
	f.kbps = kbps
	cmd := f.cmd
	f.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	select {
	case f.restart <- struct{}{}:
	default:
	}
	return nil
}

func (f *ffmpegSource) Status() *control.EncoderStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	b := f.bytesIn.Load()
	if !f.lastRate.IsZero() {
		if dt := now.Sub(f.lastRate).Seconds(); dt > 0.5 {
			f.rate = float64(b-f.lastByte) * 8 / dt / 1e6
			f.lastRate, f.lastByte = now, b
		}
	} else {
		f.lastRate, f.lastByte = now, b
	}
	st := &control.EncoderStatus{Running: f.running, Mode: f.name, Codec: f.codec, Restarts: f.restarts, InputMbps: float64(int(f.rate*100)) / 100}
	if f.liveRate {
		st.BitrateKbps = f.kbps
	}
	if !f.running {
		st.LastError = f.lastErr
	}
	return st
}

// lowLatencyMux are the MPEG-TS muxer flags used everywhere: no mux delay, flush every packet.
var lowLatencyMux = []string{"-f", "mpegts", "-mpegts_flags", "+resend_headers", "-muxdelay", "0", "-muxpreload", "0", "-flush_packets", "1", "pipe:1"}

// ZCamRemuxArgs: zero re-encode pass-through of the camera's network stream.
func ZCamRemuxArgs(rtsp string) []string {
	a := []string{"-hide_banner", "-loglevel", "warning", "-nostdin",
		"-fflags", "nobuffer", "-flags", "low_delay", "-probesize", "500000", "-analyzeduration", "500000"}
	if strings.HasPrefix(rtsp, "rtsp://") {
		a = append(a, "-rtsp_transport", "tcp")
	}
	// Pass-through: no re-encode. dump_extra repeats SPS/PPS (VPS for HEVC) on every keyframe so a
	// decoder (D300) joining mid-stream or after a Starlink outage locks on at the next IDR.
	a = append(a, "-i", rtsp, "-map", "0", "-c", "copy", "-bsf:v", "dump_extra=freq=keyframe")
	return append(a, lowLatencyMux...)
}

// SDIEncodeArgs builds a low-latency encode: no B-frames, zerolatency tune, short closed GOP, low-delay VBV.
func SDIEncodeArgs(c *Config, kbps int) []string {
	s := c.Input.SDI
	gop := int(s.GOPSeconds*s.FPS + 0.5)
	if gop < 1 {
		gop = 1
	}
	a := []string{"-hide_banner", "-loglevel", "warning", "-nostdin"}
	if s.HWAccel == "vaapi" {
		a = append(a, "-vaapi_device", "/dev/dri/renderD128")
	}
	switch s.Device {
	case "decklink":
		a = append(a, "-f", "decklink", "-i", s.DeckLink)
	case "v4l2":
		a = append(a, "-f", "v4l2", "-i", s.V4L2)
		if s.ALSA != "" {
			a = append(a, "-f", "alsa", "-i", s.ALSA)
		}
	case "test":
		a = append(a, "-re", "-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=1280x720:rate=%g", s.FPS),
			"-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000")
	}
	b := strconv.Itoa(kbps) + "k"
	buf := strconv.Itoa(kbps/2) + "k" // ~500 ms VBV
	g := strconv.Itoa(gop)
	hevc := s.Codec == "hevc"
	switch s.HWAccel {
	case "vaapi":
		enc := "h264_vaapi"
		if hevc {
			enc = "hevc_vaapi"
		}
		a = append(a, "-vf", "format=nv12,hwupload", "-c:v", enc, "-rc_mode", "CBR", "-bf", "0", "-g", g)
	case "nvenc":
		enc := "h264_nvenc"
		if hevc {
			enc = "hevc_nvenc"
		}
		a = append(a, "-c:v", enc, "-preset", "p1", "-tune", "ull", "-zerolatency", "1", "-rc", "cbr", "-bf", "0", "-g", g, "-delay", "0")
	case "qsv":
		enc := "h264_qsv"
		if hevc {
			enc = "hevc_qsv"
		}
		a = append(a, "-c:v", enc, "-preset", "veryfast", "-look_ahead", "0", "-low_delay_brc", "1", "-bf", "0", "-g", g)
	default:
		if hevc {
			a = append(a, "-c:v", "libx265", "-preset", "ultrafast", "-tune", "zerolatency",
				"-x265-params", fmt.Sprintf("bframes=0:keyint=%d:min-keyint=%d:scenecut=0:repeat-headers=1", gop, gop))
		} else {
			a = append(a, "-c:v", "libx264", "-preset", "veryfast", "-tune", "zerolatency", "-bf", "0",
				"-g", g, "-keyint_min", g, "-sc_threshold", "0", "-x264-params", "nal-hrd=cbr:force-cfr=1")
			a = append(a, "-pix_fmt", "yuv420p")
		}
	}
	a = append(a, "-b:v", b, "-maxrate", b, "-bufsize", buf, "-c:a", "aac", "-b:a", "192k", "-ar", "48000")
	return append(a, lowLatencyMux...)
}

// NewZCamSource: remux the Z CAM's RTSP/SRT stream; bitrate is driven over HTTP by the ABR loop.
func NewZCamSource(c *Config) Source {
	rtsp := c.Input.ZCam.RTSPURL
	if rtsp == "" {
		rtsp = zcam.New(c.Input.ZCam.Host).RTSPURL()
	}
	return &ffmpegSource{name: "zcam", bin: c.FFmpeg, codec: "copy", restart: make(chan struct{}, 1),
		args: func(int) []string { return ZCamRemuxArgs(rtsp) }}
}

// NewSDISource: capture + low-latency encode; bitrate changes restart the encoder.
func NewSDISource(c *Config, startKbps int) Source {
	codec := c.Input.SDI.Codec + "/" + c.Input.SDI.HWAccel
	return &ffmpegSource{name: "sdi", bin: c.FFmpeg, codec: codec, kbps: startKbps, liveRate: true, restart: make(chan struct{}, 1),
		args: func(k int) []string { return SDIEncodeArgs(c, k) }}
}

// ---- LAN pass-through (Kiloview E3 or any encoder) ----

type lanSource struct {
	listen  string
	bytesIn atomic.Int64
	mu      sync.Mutex
	running bool
	lastErr string
	rate    float64
	lastAt  time.Time
	lastB   int64
}

// NewLANSource receives UDP/MPEG-TS or a local SRT caller without touching the payload.
func NewLANSource(c *Config) Source { return &lanSource{listen: c.Input.LAN.Listen} }

func (l *lanSource) SetBitrate(int) error { return errBitrateUnsupported }

func (l *lanSource) Status() *control.EncoderStatus {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	b := l.bytesIn.Load()
	if !l.lastAt.IsZero() && now.Sub(l.lastAt) > 500*time.Millisecond {
		l.rate = float64(b-l.lastB) * 8 / now.Sub(l.lastAt).Seconds() / 1e6
		l.lastAt, l.lastB = now, b
	} else if l.lastAt.IsZero() {
		l.lastAt, l.lastB = now, b
	}
	return &control.EncoderStatus{Running: l.running, Mode: "lan", Codec: "pass-through", InputMbps: float64(int(l.rate*100)) / 100, LastError: l.lastErr}
}

func (l *lanSource) Run(ctx context.Context, out func([]byte)) {
	u, err := url.Parse(l.listen)
	if err != nil {
		l.lastErr = err.Error()
		return
	}
	switch u.Scheme {
	case "udp":
		l.runUDP(ctx, u.Host, out)
	case "srt":
		l.runSRT(ctx, u, out)
	default:
		l.lastErr = "lan.listen must be udp:// or srt://"
	}
}

func (l *lanSource) runUDP(ctx context.Context, addr string, out func([]byte)) {
	ua, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		l.lastErr = err.Error()
		return
	}
	var conn *net.UDPConn
	if ua.IP != nil && ua.IP.IsMulticast() {
		conn, err = net.ListenMulticastUDP("udp", nil, ua)
	} else {
		conn, err = net.ListenUDP("udp", ua)
	}
	if err != nil {
		l.lastErr = err.Error()
		return
	}
	_ = conn.SetReadBuffer(8 << 20)
	go func() { <-ctx.Done(); conn.Close() }()
	l.mu.Lock()
	l.running = true
	l.mu.Unlock()
	buf := make([]byte, 65536)
	for {
		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			l.mu.Lock()
			l.running = false
			l.mu.Unlock()
			return
		}
		l.bytesIn.Add(int64(n))
		for off := 0; off < n; off += ChunkSize {
			end := min(off+ChunkSize, n)
			out(append([]byte(nil), buf[off:end]...))
		}
	}
}

func (l *lanSource) runSRT(ctx context.Context, u *url.URL, out func([]byte)) {
	host, ps, _ := net.SplitHostPort(u.Host)
	port, _ := strconv.Atoi(ps)
	ls, err := srt.NewSocket()
	if err != nil {
		l.lastErr = err.Error()
		return
	}
	lat, _ := strconv.Atoi(u.Query().Get("latency"))
	if lat == 0 {
		lat = 20 // LAN: tiny latency
	}
	_ = ls.Apply(srt.Options{LatencyMs: lat})
	if err := ls.Bind(host, port); err != nil {
		l.lastErr = err.Error()
		return
	}
	_ = ls.Listen(1)
	go func() { <-ctx.Done(); ls.Close() }()
	for ctx.Err() == nil {
		s, peer, err := ls.Accept()
		if err != nil {
			return
		}
		log.Printf("lan: SRT encoder connected from %s", peer)
		l.mu.Lock()
		l.running = true
		l.mu.Unlock()
		buf := make([]byte, 1500)
		for {
			n, err := s.Recv(buf)
			if err != nil {
				break
			}
			l.bytesIn.Add(int64(n))
			out(append([]byte(nil), buf[:n]...))
		}
		s.Close()
		l.mu.Lock()
		l.running = false
		l.mu.Unlock()
	}
}
