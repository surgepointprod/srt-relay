package main

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"
)

// EncoderInfo describes one grading encoder choice.
type EncoderInfo struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Available bool   `json:"available"`
	Detail    string `json:"detail,omitempty"`
}

// ColorCaps is the host capability summary for the grading pipeline.
type ColorCaps struct {
	FFmpeg   string        `json:"ffmpeg"`
	FFmpegOK bool          `json:"ffmpeg_ok"`
	ZMQ      bool          `json:"zmq"`
	LiveMode string        `json:"live_mode"` // zmq (zero-drop live updates) | restart
	Encoders []EncoderInfo `json:"encoders"`
	AutoPick string        `json:"auto_encoder"`
	Probed   bool          `json:"probed"`
}

type capsCache struct {
	mu      sync.Mutex
	caps    ColorCaps
	ffmpeg  string
	probing bool
}

var gcaps capsCache

func runProbe(ffmpeg string, args ...string) (bool, string) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput()
	if err == nil {
		return true, ""
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	msg := ""
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if l != "" && !strings.HasPrefix(l, "frame=") {
			msg = l
			break
		}
	}
	if msg == "" {
		msg = err.Error()
	}
	if len(msg) > 160 {
		msg = msg[:160]
	}
	return false, msg
}

func probeCaps(ffmpeg string) ColorCaps {
	c := ColorCaps{FFmpeg: ffmpeg, Encoders: []EncoderInfo{}, Probed: true}
	if p, err := exec.LookPath(ffmpeg); err == nil {
		c.FFmpegOK = true
		c.FFmpeg = p
	}
	if !c.FFmpegOK {
		c.LiveMode = "restart"
		for _, e := range [][2]string{{"vaapi", "VA-API"}, {"nvenc", "NVENC"}, {"videotoolbox", "VideoToolbox"}, {"x264", "x264"}} {
			c.Encoders = append(c.Encoders, EncoderInfo{ID: e[0], Name: e[1], Detail: "ffmpeg not found"})
		}
		c.AutoPick = "x264"
		return c
	}
	// zmq filter present?
	if out, err := exec.Command(ffmpeg, "-hide_banner", "-filters").Output(); err == nil {
		for _, l := range strings.Split(string(out), "\n") {
			f := strings.Fields(l)
			if len(f) >= 2 && f[1] == "zmq" {
				c.ZMQ = true
			}
		}
	}
	c.LiveMode = "restart"
	if c.ZMQ {
		c.LiveMode = "zmq"
	}

	src := []string{"-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=size=256x144:rate=5", "-frames:v", "3"}

	// VA-API
	va := EncoderInfo{ID: "vaapi", Name: "VA-API"}
	dev := vaapiDevice()
	switch {
	case dev == "":
		va.Detail = "no /dev/dri render node"
	default:
		args := append([]string{"-hide_banner", "-loglevel", "error", "-vaapi_device", dev, "-f", "lavfi", "-i", "testsrc2=size=256x144:rate=5", "-frames:v", "3",
			"-vf", "format=nv12,hwupload"}, "-c:v", "h264_vaapi", "-f", "null", "-")
		ok, msg := runProbe(ffmpeg, args...)
		va.Available, va.Detail = ok, dev
		if !ok {
			va.Detail = msg
		}
	}
	c.Encoders = append(c.Encoders, va)

	// NVENC
	nv := EncoderInfo{ID: "nvenc", Name: "NVENC"}
	ok, msg := runProbe(ffmpeg, append(append([]string{}, src...), "-c:v", "h264_nvenc", "-f", "null", "-")...)
	nv.Available = ok
	if !ok {
		nv.Detail = msg
	}
	c.Encoders = append(c.Encoders, nv)

	// VideoToolbox (macOS)
	vt := EncoderInfo{ID: "videotoolbox", Name: "VideoToolbox"}
	if runtime.GOOS == "darwin" {
		ok, msg := runProbe(ffmpeg, append(append([]string{}, src...), "-c:v", "h264_videotoolbox", "-f", "null", "-")...)
		vt.Available = ok
		if !ok {
			vt.Detail = msg
		}
	} else {
		vt.Detail = "macOS only"
	}
	c.Encoders = append(c.Encoders, vt)

	// x264
	x := EncoderInfo{ID: "x264", Name: "x264"}
	ok, msg = runProbe(ffmpeg, append(append([]string{}, src...), "-c:v", "libx264", "-preset", "veryfast", "-f", "null", "-")...)
	x.Available = ok
	if !ok {
		x.Detail = msg
	}
	c.Encoders = append(c.Encoders, x)

	c.AutoPick = "x264"
	for _, e := range c.Encoders {
		if e.Available && e.ID != "x264" {
			c.AutoPick = e.ID
			break
		}
	}
	return c
}

func vaapiDevice() string {
	for _, d := range []string{"/dev/dri/renderD128", "/dev/dri/renderD129", "/dev/dri/renderD130"} {
		if _, err := os.Stat(d); err == nil {
			return d
		}
	}
	return ""
}

// colorCaps returns cached capabilities, probing in the background on first use.
func colorCaps(ffmpeg string) ColorCaps {
	if ffmpeg == "" {
		ffmpeg = "ffmpeg"
	}
	gcaps.mu.Lock()
	defer gcaps.mu.Unlock()
	if gcaps.caps.Probed && gcaps.ffmpeg == ffmpeg {
		return gcaps.caps
	}
	if !gcaps.probing {
		gcaps.probing = true
		go func() {
			c := probeCaps(ffmpeg)
			gcaps.mu.Lock()
			gcaps.caps, gcaps.ffmpeg, gcaps.probing = c, ffmpeg, false
			gcaps.mu.Unlock()
		}()
	}
	return ColorCaps{FFmpeg: ffmpeg, LiveMode: "", Encoders: []EncoderInfo{}}
}

// colorCapsWait returns capabilities, probing synchronously if needed (used when starting a grader).
func colorCapsWait(ffmpeg string) ColorCaps {
	if ffmpeg == "" {
		ffmpeg = "ffmpeg"
	}
	for {
		gcaps.mu.Lock()
		if gcaps.caps.Probed && gcaps.ffmpeg == ffmpeg {
			c := gcaps.caps
			gcaps.mu.Unlock()
			return c
		}
		gcaps.mu.Unlock()
		c := probeCaps(ffmpeg)
		gcaps.mu.Lock()
		gcaps.caps, gcaps.ffmpeg, gcaps.probing = c, ffmpeg, false
		gcaps.mu.Unlock()
		return c
	}
}

// resolveEncoder picks the encoder to use for the requested setting.
// Returns the chosen encoder and, when a requested hardware encoder is unusable, a note.
func resolveEncoder(req string, caps ColorCaps) (string, string) {
	avail := map[string]bool{}
	for _, e := range caps.Encoders {
		avail[e.ID] = e.Available
	}
	if req == "" || req == "auto" {
		if caps.AutoPick != "" {
			return caps.AutoPick, ""
		}
		return "x264", ""
	}
	if avail[req] {
		return req, ""
	}
	fb := caps.AutoPick
	if fb == "" {
		fb = "x264"
	}
	return fb, req + " unavailable; using " + fb
}
