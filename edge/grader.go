package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/surgepointprod/srt-relay/internal/control"
)

// gradeStage sits between the SRT receiver and the local output of one receiver channel.
// While grading is disabled every chunk is handed straight to the output (untouched passthrough,
// no ffmpeg, no decode). While enabled, chunks are fed to a managed ffmpeg grading subprocess whose
// re-encoded MPEG-TS output is written to the same local output.
type gradeStage struct {
	channelID  string
	ffmpeg     string
	lutDir     string
	previewDir string
	logs       *LogBuffer
	out        Output

	mu       sync.Mutex
	cfg      ColorConfig
	proc     *gradeProc
	want     bool // grading should be running
	closed   bool
	lastErr  string
	restarts int
	fallback bool // grading failed; passing through ungraded
	ctx      context.Context
}

// ColorStatus is the per-channel grading status in GET /api/status.
type ColorStatus struct {
	Enabled     bool   `json:"enabled"`
	Bypass      bool   `json:"bypass"`
	Active      bool   `json:"active"`
	LUT         string `json:"lut,omitempty"`
	Encoder     string `json:"encoder"`
	EncoderUsed string `json:"encoder_active,omitempty"`
	BitrateKbps int    `json:"bitrate_kbps"`
	LiveMode    string `json:"live_mode,omitempty"`
	Preview     bool   `json:"preview"`
	Restarts    int    `json:"restarts"`
	FramesOut   int64  `json:"bytes_out"`
	LastError   string `json:"last_error,omitempty"`
	Note        string `json:"note,omitempty"`
}

type gradeProc struct {
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	zmqAddr  string
	useZMQ   bool
	encoder  string
	note     string
	preview  string
	started  time.Time
	done     chan struct{}
	bytesOut atomic.Int64
	exited   atomic.Bool
	stderr   *tailBuf
	applied  ColorConfig
	writeMu  sync.Mutex
}

type tailBuf struct {
	mu sync.Mutex
	b  []byte
}

func (t *tailBuf) Write(p []byte) (int, error) {
	t.mu.Lock()
	t.b = append(t.b, p...)
	if len(t.b) > 4096 {
		t.b = t.b[len(t.b)-4096:]
	}
	t.mu.Unlock()
	return len(p), nil
}

func (t *tailBuf) last() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	lines := strings.Split(strings.TrimSpace(string(t.b)), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			return l
		}
	}
	return ""
}

func newGradeStage(ctx context.Context, channelID, ffmpeg, lutDir string, out Output, logs *LogBuffer) *gradeStage {
	if ffmpeg == "" {
		ffmpeg = "ffmpeg"
	}
	safe := slugifyChannelID(channelID)
	g := &gradeStage{
		channelID:  channelID,
		ffmpeg:     ffmpeg,
		lutDir:     lutDir,
		previewDir: filepath.Join(os.TempDir(), "srt-edge-preview-"+strconv.Itoa(os.Getpid())),
		logs:       logs,
		out:        out,
		cfg:        defaultColor(),
		ctx:        ctx,
	}
	_ = safe
	go func() {
		<-ctx.Done()
		g.close()
	}()
	return g
}

func (g *gradeStage) previewPath() string {
	return filepath.Join(g.previewDir, slugifyChannelID(g.channelID)+".jpg")
}

// Write routes one received chunk.
func (g *gradeStage) Write(b []byte) {
	g.mu.Lock()
	p := g.proc
	g.mu.Unlock()
	if p == nil {
		g.out.Write(b)
		return
	}
	p.writeMu.Lock()
	_, err := p.stdin.Write(b)
	p.writeMu.Unlock()
	if err != nil {
		// Grading process is gone: keep the output alive with passthrough until it is restarted.
		g.out.Write(b)
	}
}

func (g *gradeStage) Status() *control.EncoderStatus { return g.out.Status() }

// SetConfig applies a new grading configuration. Only this channel's grading subprocess is affected;
// the SRT connection is never touched. The stage mutex is released while talking to ffmpeg over zmq
// so received TS chunks keep flowing (ffmpeg only acts on zmq commands when frames pass through it).
func (g *gradeStage) SetConfig(c ColorConfig) {
	g.mu.Lock()
	g.setConfigLocked(c)
	g.mu.Unlock()
}

func (g *gradeStage) setConfigLocked(c ColorConfig) {
	if g.closed {
		return
	}
	prev := g.cfg
	g.cfg = c
	if !c.Enabled {
		g.want = false
		if g.proc != nil {
			g.stopProcLocked()
			emitLog(g.logs, "info", g.channelID, "color: grading disabled, passthrough restored")
		}
		g.fallback = false
		g.lastErr = ""
		_ = os.Remove(g.previewPath())
		return
	}
	g.want = true
	if g.proc == nil || restartKey(prev) != restartKey(c) || !prev.Enabled {
		g.startProcLocked()
		return
	}
	if prev == c {
		return
	}
	if g.proc.useZMQ {
		p := g.proc
		g.mu.Unlock()
		err := pushLive(p, c)
		g.mu.Lock()
		if g.proc != p || g.closed || !g.want {
			return
		}
		if err == nil {
			return
		}
		emitLog(g.logs, "warn", g.channelID, "color: live zmq update failed (%v); restarting grading", err)
	}
	g.startProcLocked()
}

func (g *gradeStage) stopProcLocked() {
	p := g.proc
	if p == nil {
		return
	}
	g.proc = nil
	p.writeMu.Lock()
	_ = p.stdin.Close()
	p.writeMu.Unlock()
	select {
	case <-p.done:
	case <-time.After(3 * time.Second):
		_ = p.cmd.Process.Kill()
		<-p.done
	}
}

func freeLoopbackPort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	return port, nil
}

func fnum(v float64) string { return strconv.FormatFloat(v, 'f', 3, 64) }

// filterEscape quotes a value for use inside an ffmpeg filtergraph option.
func filterEscape(s string) string {
	var b strings.Builder
	b.WriteByte('\'')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '\\', ':', '[', ']', ',', ';':
			b.WriteByte('\\')
			b.WriteByte(c)
		case '\'':
			b.WriteString(`'\\\'`)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('\'')
	return b.String()
}

// buildGradeArgs builds the ffmpeg command line for one grading process.
func buildGradeArgs(c ColorConfig, lutPath, encoder, preview string, zmqPort int) []string {
	en := "1"
	if c.Bypass {
		en = "0"
	}
	var chain []string
	if lutPath != "" {
		chain = append(chain, "lut3d@lut=file="+filterEscape(lutPath)+":interp=tetrahedral:enable="+en)
	}
	chain = append(chain, fmt.Sprintf("eq@grade=brightness=%s:contrast=%s:saturation=%s:gamma=%s:enable=%s",
		fnum(c.Brightness), fnum(c.Contrast), fnum(c.Saturation), fnum(c.Gamma), en))
	bv := balanceValues(c)
	cb := "colorbalance@bal="
	var parts []string
	for _, k := range []string{"rs", "gs", "bs", "rm", "gm", "bm", "rh", "gh", "bh"} {
		parts = append(parts, k+"="+fnum(bv[k]))
	}
	cb += strings.Join(parts, ":") + ":enable=" + en
	chain = append(chain, cb)
	if zmqPort > 0 {
		chain = append(chain, "zmq@ctl=bind_address="+filterEscape(fmt.Sprintf("tcp://127.0.0.1:%d", zmqPort)))
	}
	fc := "[0:v]" + strings.Join(chain, ",") + ",split=2[gm][gp];"
	br := strconv.Itoa(c.BitrateKbps) + "k"
	buf := strconv.Itoa(c.BitrateKbps/2) + "k"
	args := []string{"-hide_banner", "-nostdin", "-y", "-loglevel", "warning"}
	switch encoder {
	case "vaapi":
		fc += "[gm]format=nv12,hwupload[vout];[gp]fps=1,scale=640:-2,format=yuvj420p[pv]"
	default:
		fc += "[gm]format=yuv420p[vout];[gp]fps=1,scale=640:-2,format=yuvj420p[pv]"
	}
	if encoder == "vaapi" {
		args = append(args, "-vaapi_device", vaapiDevice())
	}
	args = append(args,
		"-flags", "low_delay",
		"-probesize", "1000000", "-analyzeduration", "1000000",
		"-f", "mpegts", "-i", "pipe:0",
		"-filter_complex", fc,
		"-map", "[vout]", "-map", "0:a?",
	)
	switch encoder {
	case "vaapi":
		args = append(args, "-c:v", "h264_vaapi", "-b:v", br, "-maxrate", br, "-g", "60")
	case "nvenc":
		args = append(args, "-c:v", "h264_nvenc", "-preset", "p1", "-tune", "ll", "-rc", "cbr", "-b:v", br, "-maxrate", br, "-bufsize", buf, "-g", "60", "-bf", "0")
	case "videotoolbox":
		args = append(args, "-c:v", "h264_videotoolbox", "-realtime", "1", "-b:v", br, "-maxrate", br, "-g", "60")
	default:
		args = append(args, "-c:v", "libx264", "-preset", "veryfast", "-tune", "zerolatency", "-b:v", br, "-maxrate", br, "-bufsize", buf, "-g", "60")
	}
	args = append(args,
		"-c:a", "copy",
		"-f", "mpegts", "-muxdelay", "0", "-muxpreload", "0", "-flush_packets", "1", "pipe:1",
		"-map", "[pv]", "-c:v", "mjpeg", "-q:v", "5", "-f", "image2", "-update", "1", "-atomic_writing", "1", preview,
	)
	return args
}

func (g *gradeStage) startProcLocked() {
	g.stopProcLocked()
	c := g.cfg
	caps := colorCapsWait(g.ffmpeg)
	if !caps.FFmpegOK {
		g.lastErr = "ffmpeg not found (" + g.ffmpeg + "); passing through ungraded"
		g.fallback = true
		emitLog(g.logs, "error", g.channelID, "color: %s", g.lastErr)
		return
	}
	lutPath := ""
	if c.LUT != "" {
		lutPath = filepath.Join(g.lutDir, c.LUT)
		if _, err := os.Stat(lutPath); err != nil {
			g.lastErr = "LUT " + c.LUT + " not found; passing through ungraded"
			g.fallback = true
			emitLog(g.logs, "error", g.channelID, "color: %s", g.lastErr)
			return
		}
	}
	enc, note := resolveEncoder(c.Encoder, caps)
	if err := os.MkdirAll(g.previewDir, 0o750); err != nil {
		g.lastErr = "preview dir: " + err.Error()
	}
	_ = os.Remove(g.previewPath())
	zmqPort := 0
	if caps.ZMQ {
		if p, err := freeLoopbackPort(); err == nil {
			zmqPort = p
		}
	}
	args := buildGradeArgs(c, lutPath, enc, g.previewPath(), zmqPort)
	cmd := exec.Command(g.ffmpeg, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		g.lastErr = err.Error()
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		g.lastErr = err.Error()
		return
	}
	tb := &tailBuf{}
	cmd.Stderr = tb
	if err := cmd.Start(); err != nil {
		g.lastErr = "start ffmpeg: " + err.Error()
		g.fallback = true
		emitLog(g.logs, "error", g.channelID, "color: %s", g.lastErr)
		return
	}
	p := &gradeProc{cmd: cmd, stdin: stdin, encoder: enc, note: note, preview: g.previewPath(), started: time.Now(), done: make(chan struct{}), stderr: tb, applied: c}
	if zmqPort > 0 {
		p.zmqAddr = fmt.Sprintf("127.0.0.1:%d", zmqPort)
		p.useZMQ = true
	}
	g.proc = p
	g.fallback = false
	g.lastErr = ""
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := stdout.Read(buf)
			if n > 0 {
				p.bytesOut.Add(int64(n))
				g.out.Write(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()
	go func() {
		err := cmd.Wait()
		p.exited.Store(true)
		close(p.done)
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.proc != p || g.closed || !g.want {
			return
		}
		// Unexpected exit while grading is wanted: report, pass through, retry after a delay.
		g.proc = nil
		g.restarts++
		msg := tb.last()
		if msg == "" && err != nil {
			msg = err.Error()
		}
		g.lastErr = "grading ffmpeg exited: " + msg
		g.fallback = true
		emitLog(g.logs, "error", g.channelID, "color: %s (passing through ungraded, retrying)", g.lastErr)
		go func() {
			time.Sleep(2 * time.Second)
			g.mu.Lock()
			defer g.mu.Unlock()
			if g.want && !g.closed && g.proc == nil {
				g.startProcLocked()
			}
		}()
	}()
	mode := "restart"
	if p.useZMQ {
		mode = "zmq"
	}
	emitLog(g.logs, "info", g.channelID, "color: grading started (encoder %s, %d kbps, lut %q, live updates: %s)", enc, c.BitrateKbps, c.LUT, mode)
}

// liveCommands returns the zmq commands that bring the running filters to config c.
func liveCommands(c ColorConfig, lutLoaded bool) []string {
	en := "1"
	if c.Bypass {
		en = "0"
	}
	cmds := []string{
		"eq@grade brightness " + fnum(c.Brightness),
		"eq@grade contrast " + fnum(c.Contrast),
		"eq@grade saturation " + fnum(c.Saturation),
		"eq@grade gamma " + fnum(c.Gamma),
	}
	bv := balanceValues(c)
	for _, k := range []string{"rs", "gs", "bs", "rm", "gm", "bm", "rh", "gh", "bh"} {
		cmds = append(cmds, "colorbalance@bal "+k+" "+fnum(bv[k]))
	}
	cmds = append(cmds, "eq@grade enable "+en, "colorbalance@bal enable "+en)
	if lutLoaded {
		cmds = append(cmds, "lut3d@lut enable "+en)
	}
	return cmds
}

func pushLive(p *gradeProc, c ColorConfig) error {
	var lastErr error
	for _, cmd := range liveCommands(c, c.LUT != "") {
		var err error
		for attempt := 0; attempt < 10; attempt++ {
			var reply string
			reply, err = zmtpCommand(p.zmqAddr, cmd, 1500*time.Millisecond)
			if err == nil {
				if !strings.HasPrefix(strings.TrimSpace(reply), "0") {
					err = fmt.Errorf("%s: %s", cmd, strings.TrimSpace(reply))
				}
				break
			}
			if p.exited.Load() {
				break
			}
			time.Sleep(150 * time.Millisecond)
		}
		if err != nil {
			lastErr = err
			break
		}
	}
	if lastErr == nil {
		p.applied = c
	}
	return lastErr
}

func (g *gradeStage) close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.closed = true
	g.want = false
	g.stopProcLocked()
	_ = os.Remove(g.previewPath())
}

// ColorStatus reports the grading state of this channel.
func (g *gradeStage) ColorStatus() ColorStatus {
	g.mu.Lock()
	defer g.mu.Unlock()
	c := g.cfg
	st := ColorStatus{Enabled: c.Enabled, Bypass: c.Bypass, LUT: c.LUT, Encoder: c.Encoder, BitrateKbps: c.BitrateKbps, Restarts: g.restarts, LastError: g.lastErr}
	if g.proc != nil {
		st.Active = true
		st.EncoderUsed = g.proc.encoder
		st.Note = g.proc.note
		st.LiveMode = "restart"
		if g.proc.useZMQ {
			st.LiveMode = "zmq"
		}
		st.FramesOut = g.proc.bytesOut.Load()
		if fi, err := os.Stat(g.proc.preview); err == nil && fi.Size() > 0 {
			st.Preview = true
		}
	}
	return st
}

// Preview returns the latest preview JPEG, if grading is active and a frame exists.
func (g *gradeStage) Preview() ([]byte, bool) {
	g.mu.Lock()
	p := g.proc
	g.mu.Unlock()
	if p == nil {
		return nil, false
	}
	b, err := os.ReadFile(p.preview)
	if err != nil || len(b) < 4 {
		return nil, false
	}
	return b, true
}
