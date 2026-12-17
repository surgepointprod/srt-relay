package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/surgepointprod/srt-relay/internal/control"
	"github.com/surgepointprod/srt-relay/internal/srt"
)

// Output receives TS chunks from the relay and hands them to the local decoder.
type Output interface {
	Start(ctx context.Context) error
	Write(b []byte)
	Status() *control.EncoderStatus
}

// NewOutput builds the configured receiver output.
func NewOutput(c *Config) (Output, error) {
	switch c.Output.Mode {
	case "udp":
		return &udpOut{addr: c.Output.UDP}, nil
	case "srt":
		return &srtOut{listen: c.Output.SRTListen}, nil
	case "decklink":
		return &decklinkOut{ffmpeg: c.FFmpeg, device: c.Output.DeckLink}, nil
	}
	return nil, fmt.Errorf("output.mode must be udp, srt or decklink")
}

type udpOut struct {
	addr string
	conn *net.UDPConn
	n    atomic.Int64
}

func (u *udpOut) Start(ctx context.Context) error {
	ua, err := net.ResolveUDPAddr("udp", u.addr)
	if err != nil {
		return err
	}
	c, err := net.DialUDP("udp", nil, ua)
	if err != nil {
		return err
	}
	_ = c.SetWriteBuffer(8 << 20)
	u.conn = c
	go func() { <-ctx.Done(); c.Close() }()
	return nil
}

func (u *udpOut) Write(b []byte) {
	if _, err := u.conn.Write(b); err == nil {
		u.n.Add(int64(len(b)))
	}
}

func (u *udpOut) Status() *control.EncoderStatus {
	return &control.EncoderStatus{Running: true, Mode: "udp " + u.addr, Codec: "pass-through"}
}

// srtOut is a local SRT listener (LAN) a Kiloview D300 can call into.
type srtOut struct {
	listen string
	mu     sync.Mutex
	cur    *srt.Socket
	peer   string
}

func (o *srtOut) Start(ctx context.Context) error {
	host, ps, err := net.SplitHostPort(o.listen)
	if err != nil {
		return err
	}
	port, _ := strconv.Atoi(ps)
	l, err := srt.NewSocket()
	if err != nil {
		return err
	}
	_ = l.Apply(srt.Options{LatencyMs: 20})
	if err := l.Bind(host, port); err != nil {
		return err
	}
	if err := l.Listen(2); err != nil {
		return err
	}
	go func() { <-ctx.Done(); l.Close() }()
	go func() {
		for {
			s, peer, err := l.Accept()
			if err != nil {
				return
			}
			_ = s.SetSndSyn(false)
			o.mu.Lock()
			if o.cur != nil {
				o.cur.Close()
			}
			o.cur, o.peer = s, peer
			o.mu.Unlock()
			log.Printf("output: decoder %s connected to local SRT listener", peer)
		}
	}()
	return nil
}

func (o *srtOut) Write(b []byte) {
	o.mu.Lock()
	s := o.cur
	o.mu.Unlock()
	if s == nil {
		return
	}
	if _, err := s.Send(b); err != nil && err != srt.ErrWouldBlock {
		o.mu.Lock()
		if o.cur == s {
			o.cur = nil
		}
		o.mu.Unlock()
		s.Close()
	}
}

func (o *srtOut) Status() *control.EncoderStatus {
	o.mu.Lock()
	defer o.mu.Unlock()
	return &control.EncoderStatus{Running: o.cur != nil, Mode: "srt listener " + o.listen, Codec: "pass-through"}
}

// decklinkOut decodes to SDI through ffmpeg's DeckLink output.
type decklinkOut struct {
	ffmpeg, device string
	mu             sync.Mutex
	w              io.WriteCloser
	running        bool
	restarts       int
}

func (d *decklinkOut) Start(ctx context.Context) error {
	go func() {
		for ctx.Err() == nil {
			cmd := exec.CommandContext(ctx, d.ffmpeg, "-hide_banner", "-loglevel", "warning", "-fflags", "nobuffer", "-flags", "low_delay",
				"-f", "mpegts", "-i", "pipe:0", "-pix_fmt", "uyvy422", "-f", "decklink", d.device)
			w, err := cmd.StdinPipe()
			if err != nil {
				return
			}
			if err := cmd.Start(); err != nil {
				log.Printf("decklink output: %v", err)
				return
			}
			d.mu.Lock()
			d.w, d.running = w, true
			d.mu.Unlock()
			_ = cmd.Wait()
			d.mu.Lock()
			d.w, d.running = nil, false
			d.restarts++
			d.mu.Unlock()
		}
	}()
	return nil
}

func (d *decklinkOut) Write(b []byte) {
	d.mu.Lock()
	w := d.w
	d.mu.Unlock()
	if w != nil {
		_, _ = w.Write(b)
	}
}

func (d *decklinkOut) Status() *control.EncoderStatus {
	d.mu.Lock()
	defer d.mu.Unlock()
	return &control.EncoderStatus{Running: d.running, Mode: "decklink " + d.device, Restarts: d.restarts}
}
