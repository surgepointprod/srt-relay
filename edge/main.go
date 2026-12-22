// Command srt-edge is the Linux edge agent (Raspberry Pi 5 / N100) that sits at
// the camera site (sender) or the production trailer (receiver).
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/surgepointprod/srt-relay/internal/abr"
	"github.com/surgepointprod/srt-relay/internal/control"
	"github.com/surgepointprod/srt-relay/internal/srt"
	"github.com/surgepointprod/srt-relay/internal/zcam"
)

// Version of the edge agent.
const Version = "0.2.0"

// Agent runs one independent stream/channel worker (sender or receiver).
type Agent struct {
	channelID string
	cfg       *Config
	tr        *Transport
	src       Source
	out       Output
	ctrl      *abr.Controller
	cam       *zcam.Client
	start     time.Time
	logs      *LogBuffer
	mu        sync.Mutex
	applied   control.EdgeConfig
	zs        *control.ZCamStatus
	httpc     *http.Client

	lutDir string
	grade  *gradeStage

	colorMu      sync.Mutex
	pendingColor *ColorConfig
}

// setColor applies a grading configuration to this channel's receiver stage.
// If the stage is not created yet, it is applied when the receiver starts.
func (a *Agent) setColor(c ColorConfig) {
	a.colorMu.Lock()
	g := a.grade
	if g == nil {
		cp := c
		a.pendingColor = &cp
	}
	a.colorMu.Unlock()
	if g != nil {
		g.SetConfig(c)
	}
}

func envOr(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return def
}

func main() {
	cfgPath := flag.String("config", "/etc/srt-edge/config.json", "config file")
	wanIfaces := flag.String("wan-ifaces", "", "comma-separated WAN interfaces or source IPs, optional :weight (eth0:10,wwan0:5)")
	wanMode := flag.String("wan-mode", "", "single | broadcast | backup | srtla")
	printArgs := flag.Bool("print-ffmpeg", false, "print the ffmpeg command for the configured input and exit")
	httpAddr := flag.String("http", envOr("SRT_EDGE_HTTP", ":8080"), "local setup & status web UI listen address (SRT_EDGE_HTTP); empty or off disables it")
	webDir := flag.String("web", envOr("SRT_EDGE_WEB", ""), "directory with the local web UI (SRT_EDGE_WEB); default /opt/srt-relay/edge/web or ./edge/web, built-in page if missing")
	flag.Parse()
	serveHTTP := *httpAddr != "" && *httpAddr != "off"
	if !*printArgs {
		runSupervised(*cfgPath, *wanIfaces, *wanMode, *httpAddr, *webDir, serveHTTP)
		return
	}
	cfg, err := LoadConfig(*cfgPath)
	if err != nil {
		log.Fatal(err)
	}
	if *wanIfaces != "" {
		cfg.WAN.Links = ParseWANIfaces(*wanIfaces)
	}
	if *wanMode != "" {
		cfg.WAN.Mode = *wanMode
	}
	if chs := cfg.EffectiveChannels(); len(chs) > 0 {
		cfg = cfg.ChannelRuntimeConfig(chs[0])
	} else {
		cfg.Defaults()
	}
	if *printArgs {
		switch cfg.Input.Mode {
		case "zcam":
			fmt.Println(cfg.FFmpeg, strings.Join(ZCamRemuxArgs(zcam.New(cfg.Input.ZCam.Host).RTSPURL()), " "))
		case "sdi":
			fmt.Println(cfg.FFmpeg, strings.Join(SDIEncodeArgs(cfg, cfg.ABR.MaxKbps), " "))
		}
	}
}

func (a *Agent) abrConfig(t control.ABR) abr.Config {
	c := a.cfg.ABR
	return abr.Config{Enabled: t.Enabled, MinKbps: t.MinKbps, MaxKbps: t.MaxKbps,
		StableFor: time.Duration(c.StableSec * float64(time.Second)), UpInterval: time.Duration(c.UpIntervalS * float64(time.Second)),
		StepDownPct: c.StepDownPct, StepUpPct: c.StepUpPct}
}

func (a *Agent) runSender(ctx context.Context) error {
	cfg := a.cfg
	start := cfg.ABR.StartKbps
	if start == 0 {
		start = cfg.ABR.MaxKbps
	}
	switch cfg.Input.Mode {
	case "zcam":
		a.src = NewZCamSource(cfg)
		if cfg.Input.ZCam.Control == nil || *cfg.Input.ZCam.Control {
			a.cam = zcam.New(cfg.Input.ZCam.Host)
			a.zs = &control.ZCamStatus{Host: cfg.Input.ZCam.Host}
		}
	case "sdi":
		a.src = NewSDISource(cfg, start)
	case "lan":
		a.src = NewLANSource(cfg)
	default:
		return fmt.Errorf("unknown input mode %q", cfg.Input.Mode)
	}
	a.ctrl = abr.New(a.abrConfig(control.ABR{Enabled: cfg.ABR.Enabled, MinKbps: cfg.ABR.MinKbps, MaxKbps: cfg.ABR.MaxKbps}), start)
	if a.cam != nil {
		a.pollCamera(ctx)
		if cfg.ABR.Enabled {
			a.setCameraBitrate(ctx, a.ctrl.Current())
		}
	}
	go a.tr.Run(ctx, nil)
	go a.src.Run(ctx, a.tr.Send)
	t := time.NewTicker(time.Second)
	defer t.Stop()
	camTick := 0
	for {
		select {
		case <-ctx.Done():
			return nil
		case now := <-t.C:
			s, err := a.tr.Poll(now)
			if err == nil && s != nil {
				d := a.ctrl.Step(abr.Input{LossPct: s.LossPct, RTTMs: s.RTTMs, SndBufMs: s.BufferMs, LatencyMs: s.LatencyMs,
					SendMbps: s.BitrateMbps, BandwidthMbps: s.EstBandwidthMbps, Drops: s.DropPkts}, now)
				if d.Changed {
					emitLog(a.logs, "info", a.channelID, "abr: %s -> %d kbps (%s)", d.State, d.Kbps, d.Reason)
					a.applyBitrate(ctx, d.Kbps)
				}
			}
			if a.cam != nil {
				camTick++
				if camTick%5 == 0 {
					go a.pollCamera(ctx)
				}
			}
		}
	}
}

func (a *Agent) applyBitrate(ctx context.Context, kbps int) {
	if a.cam != nil {
		go a.setCameraBitrate(ctx, kbps)
		return
	}
	if err := a.src.SetBitrate(kbps); err != nil && err != errBitrateUnsupported {
		emitLog(a.logs, "error", a.channelID, "encoder bitrate: %v", err)
	}
}

func (a *Agent) setCameraBitrate(ctx context.Context, kbps int) {
	c, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	err := a.cam.SetBitrate(c, int64(kbps)*1000)
	a.mu.Lock()
	defer a.mu.Unlock()
	if err != nil {
		a.zs.LastError = err.Error()
		emitLog(a.logs, "error", a.channelID, "zcam: set bitrate %d kbps: %v", kbps, err)
		return
	}
	a.zs.LastSetKbps, a.zs.LastSetAt, a.zs.LastError = kbps, time.Now().UnixMilli(), ""
	a.zs.SetCount++
	a.zs.BitrateKbps = kbps
}

func (a *Agent) pollCamera(ctx context.Context) {
	c, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	info, err := a.cam.Info(c)
	a.mu.Lock()
	defer a.mu.Unlock()
	if err != nil {
		a.zs.Reachable, a.zs.LastError = false, err.Error()
		return
	}
	a.zs.Reachable, a.zs.Model, a.zs.Firmware, a.zs.Serial = true, info.Model, info.SW, info.SN
	a.mu.Unlock()
	st, err := a.cam.QueryStream(c)
	a.mu.Lock()
	if err == nil {
		if st.Bitrate > 0 {
			a.zs.BitrateKbps = int(st.Bitrate / 1000)
		}
		if st.Width > 0 {
			a.zs.Resolution = fmt.Sprintf("%dx%d", st.Width, st.Height)
			if st.FPS > 0 {
				a.zs.Resolution += fmt.Sprintf("p%g", st.FPS)
			}
		}
		a.zs.Codec = st.Venc
	}
}

func (a *Agent) runReceiver(ctx context.Context) error {
	out, err := NewOutput(a.cfg)
	if err != nil {
		return err
	}
	if err := out.Start(ctx); err != nil {
		return fmt.Errorf("output %s: %w", a.cfg.Output.Mode, err)
	}
	a.out = out
	stage := newGradeStage(ctx, a.channelID, a.cfg.FFmpeg, a.lutDir, out, a.logs)
	a.colorMu.Lock()
	a.grade = stage
	pc := a.pendingColor
	a.colorMu.Unlock()
	if pc != nil {
		stage.SetConfig(*pc)
	}
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-t.C:
				_, _ = a.tr.Poll(now)
			}
		}
	}()
	a.tr.Run(ctx, func(s *srt.Socket) {
		buf := make([]byte, 1500)
		for {
			n, err := s.Recv(buf)
			if err != nil {
				s.Close()
				return
			}
			stage.Write(buf[:n])
		}
	})
	return nil
}

// apply installs a legacy remote EdgeConfig patch pushed from the dashboard.
func (a *Agent) apply(ctx context.Context, c control.EdgeConfig) {
	emitLog(a.logs, "info", a.channelID, "control: applying config v%d (profile %s, latency %d ms, fec %q, abr %v %d-%d kbps, wan %s)",
		c.Version, c.Profile, c.LatencyMs, c.FEC, c.ABR.Enabled, c.ABR.MinKbps, c.ABR.MaxKbps, c.MultiWAN)
	p := a.tr.Params()
	np := p
	if c.LatencyMs > 0 {
		np.LatencyMs = c.LatencyMs
	}
	np.FEC = c.FEC
	if c.OheadBWPct > 0 {
		np.OheadBWPct = c.OheadBWPct
	}
	if c.MultiWAN != "" && (c.MultiWAN == "single" || len(a.tr.links) >= 2) && c.MultiWAN != "srtla" && p.WANMode != "srtla" {
		np.WANMode = c.MultiWAN
	}
	a.tr.Reconfigure(np)
	if a.ctrl != nil && c.ABR.MaxKbps > 0 {
		if k, changed := a.ctrl.SetConfig(a.abrConfig(c.ABR)); changed {
			a.applyBitrate(ctx, k)
		}
	}
	a.mu.Lock()
	a.applied = c
	a.applied.MultiWAN = np.WANMode
	a.applied = normalizeBroadcastFEC(a.applied)
	a.mu.Unlock()
}

// ---- host metrics ----

type cpuSampler struct {
	prev [2]uint64
}

func (c *cpuSampler) sample() float64 {
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0
	}
	line := strings.SplitN(string(b), "\n", 2)[0]
	f := strings.Fields(line)
	var total, idle uint64
	for i, v := range f[1:] {
		n, _ := strconv.ParseUint(v, 10, 64)
		total += n
		if i == 3 || i == 4 {
			idle += n
		}
	}
	dt, di := total-c.prev[0], idle-c.prev[1]
	first := c.prev[0] == 0
	c.prev = [2]uint64{total, idle}
	if first || dt == 0 {
		return 0
	}
	return float64(int(1000*float64(dt-di)/float64(dt))) / 10
}

func memPct() float64 {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0
	}
	defer f.Close()
	var total, avail float64
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fs := strings.Fields(sc.Text())
		if len(fs) < 2 {
			continue
		}
		v, _ := strconv.ParseFloat(fs[1], 10)
		switch fs[0] {
		case "MemTotal:":
			total = v
		case "MemAvailable:":
			avail = v
		}
	}
	if total == 0 {
		return 0
	}
	return float64(int(1000*(total-avail)/total)) / 10
}

func tempC() *float64 {
	files, _ := filepath.Glob("/sys/class/thermal/thermal_zone*/temp")
	best := -1.0
	for _, p := range files {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(string(b)), 64)
		if err == nil && v/1000 > best {
			best = v / 1000
		}
	}
	if best < 0 {
		return nil
	}
	return &best
}

func tailscale() *control.TailscaleStatus {
	if _, err := exec.LookPath("tailscale"); err != nil {
		return &control.TailscaleStatus{Installed: false}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "tailscale", "status", "--json").Output()
	st := &control.TailscaleStatus{Installed: true}
	if err != nil {
		st.BackendState = "error"
		return st
	}
	var v struct {
		BackendState string
		Self         struct {
			DNSName      string
			TailscaleIPs []string
		}
	}
	if json.Unmarshal(out, &v) == nil {
		st.BackendState, st.DNSName, st.IPs = v.BackendState, v.Self.DNSName, v.Self.TailscaleIPs
	}
	return st
}

// normalizeBroadcastFEC clears config.fec while broadcast multi-WAN is active: the transport disables
// the packet filter on broadcast groups (libsrt 1.5.7), so config.fec then matches srt.fec ("").
func normalizeBroadcastFEC(c control.EdgeConfig) control.EdgeConfig {
	if c.MultiWAN == "broadcast" {
		c.FEC = ""
	}
	return c
}
