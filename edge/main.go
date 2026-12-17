// Command srt-edge is the Linux edge agent (Raspberry Pi 5 / N100) that sits at
// the camera site (sender) or the production trailer (receiver).
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/surgepointprod/srt-relay/internal/abr"
	"github.com/surgepointprod/srt-relay/internal/control"
	"github.com/surgepointprod/srt-relay/internal/srt"
	"github.com/surgepointprod/srt-relay/internal/zcam"
)

// Version of the edge agent.
const Version = "0.1.0"

// Agent ties the pieces together.
type Agent struct {
	cfg     *Config
	tr      *Transport
	src     Source
	out     Output
	ctrl    *abr.Controller
	cam     *zcam.Client
	start   time.Time
	mu      sync.Mutex
	applied control.EdgeConfig
	zs      *control.ZCamStatus
	ts      *control.TailscaleStatus
	tsAt    time.Time
	cpuPrev [2]uint64
	httpc   *http.Client
}

func main() {
	cfgPath := flag.String("config", "/etc/srt-edge/config.json", "config file")
	wanIfaces := flag.String("wan-ifaces", "", "comma-separated WAN interfaces or source IPs, optional :weight (eth0:10,wwan0:5)")
	wanMode := flag.String("wan-mode", "", "single | broadcast | backup | srtla")
	printArgs := flag.Bool("print-ffmpeg", false, "print the ffmpeg command for the configured input and exit")
	flag.Parse()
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
	cfg.Defaults()
	if *printArgs {
		switch cfg.Input.Mode {
		case "zcam":
			fmt.Println(cfg.FFmpeg, strings.Join(ZCamRemuxArgs(zcam.New(cfg.Input.ZCam.Host).RTSPURL()), " "))
		case "sdi":
			fmt.Println(cfg.FFmpeg, strings.Join(SDIEncodeArgs(cfg, cfg.ABR.MaxKbps), " "))
		}
		return
	}
	if err := cfg.Validate(); err != nil {
		log.Fatal(err)
	}
	links, err := ResolveLinks(cfg.WAN.Links)
	if err != nil {
		log.Fatal(err)
	}
	if (cfg.WAN.Mode == "broadcast" || cfg.WAN.Mode == "backup") && !srt.BondingSupported() {
		log.Fatal("wan.mode " + cfg.WAN.Mode + " needs libsrt built with ENABLE_BONDING (run scripts/build-libsrt.sh)")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	a := &Agent{cfg: cfg, start: time.Now(), httpc: &http.Client{Timeout: 3 * time.Second}}
	a.applied = normalizeBroadcastFEC(cfg.Tunable(0))
	a.tr = NewTransport(cfg, links, LinkParams{LatencyMs: cfg.SRT.LatencyMs, FEC: cfg.SRT.FEC, OheadBWPct: cfg.SRT.OheadBWPct, WANMode: cfg.WAN.Mode})
	if cfg.WAN.Mode == "srtla" {
		s, err := StartSRTLA(ctx, cfg, links)
		if err != nil {
			log.Fatal(err)
		}
		a.tr.srtla = s
	}
	io := cfg.Input.Mode
	if cfg.Role == "receiver" {
		io = "output " + cfg.Output.Mode
	}
	log.Printf("srt-edge %s: %s %s stream %q via %s:%d, profile %s, wan %s (%d link(s)), libsrt %s",
		Version, cfg.Role, io, cfg.Stream, cfg.Relay.Host, cfg.Relay.SRTPort, cfg.SRT.Profile, cfg.WAN.Mode, len(links), srt.Version)
	if cfg.Role == "sender" {
		a.runSender(ctx)
	} else {
		a.runReceiver(ctx)
	}
}

func (a *Agent) abrConfig(t control.ABR) abr.Config {
	c := a.cfg.ABR
	return abr.Config{Enabled: t.Enabled, MinKbps: t.MinKbps, MaxKbps: t.MaxKbps,
		StableFor: time.Duration(c.StableSec * float64(time.Second)), UpInterval: time.Duration(c.UpIntervalS * float64(time.Second)),
		StepDownPct: c.StepDownPct, StepUpPct: c.StepUpPct}
}

func (a *Agent) runSender(ctx context.Context) {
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
		log.Fatalf("unknown input mode %q", cfg.Input.Mode)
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
	go a.heartbeatLoop(ctx)
	t := time.NewTicker(time.Second)
	defer t.Stop()
	camTick := 0
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			s, err := a.tr.Poll(now)
			if err == nil && s != nil {
				d := a.ctrl.Step(abr.Input{LossPct: s.LossPct, RTTMs: s.RTTMs, SndBufMs: s.BufferMs, LatencyMs: s.LatencyMs,
					SendMbps: s.BitrateMbps, BandwidthMbps: s.EstBandwidthMbps, Drops: s.DropPkts}, now)
				if d.Changed {
					log.Printf("abr: %s -> %d kbps (%s)", d.State, d.Kbps, d.Reason)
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
		log.Printf("encoder bitrate: %v", err)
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
		log.Printf("zcam: set bitrate %d kbps: %v", kbps, err)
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

func (a *Agent) runReceiver(ctx context.Context) {
	out, err := NewOutput(a.cfg)
	if err != nil {
		log.Fatal(err)
	}
	if err := out.Start(ctx); err != nil {
		log.Fatal(err)
	}
	a.out = out
	go a.heartbeatLoop(ctx)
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
			out.Write(buf[:n])
		}
	})
}

// ---- telemetry / control ----

func (a *Agent) heartbeatLoop(ctx context.Context) {
	if a.cfg.Relay.API == "" {
		log.Printf("relay.api not set: telemetry and remote control disabled")
		return
	}
	t := time.NewTicker(time.Duration(a.cfg.Relay.HeartbeatMs) * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := a.heartbeat(ctx); err != nil {
				log.Printf("heartbeat: %v", err)
			}
		}
	}
}

func (a *Agent) heartbeat(ctx context.Context) error {
	hb := a.snapshot()
	body, _ := json.Marshal(hb)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(a.cfg.Relay.API, "/")+"/api/edge/heartbeat", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if a.cfg.Relay.Token != "" {
		req.Header.Set("Authorization", "Bearer "+a.cfg.Relay.Token)
	}
	resp, err := a.httpc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("relay answered HTTP %d", resp.StatusCode)
	}
	var hr control.HeartbeatResponse
	if err := json.NewDecoder(resp.Body).Decode(&hr); err != nil {
		return err
	}
	a.mu.Lock()
	cur := a.applied
	a.mu.Unlock()
	if hr.Config.Version > cur.Version {
		a.apply(ctx, hr.Config)
	}
	return nil
}

// apply installs a remote config pushed from the dashboard.
func (a *Agent) apply(ctx context.Context, c control.EdgeConfig) {
	log.Printf("control: applying config v%d (profile %s, latency %d ms, fec %q, abr %v %d-%d kbps, wan %s)",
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

func (a *Agent) snapshot() control.Heartbeat {
	host, _ := os.Hostname()
	hb := control.Heartbeat{ID: a.cfg.ID, Name: a.cfg.Name, Role: a.cfg.Role, Stream: a.cfg.Stream, Version: Version, Hostname: host,
		UptimeS: time.Since(a.start).Round(time.Second).Seconds(), SRT: a.tr.Status()}
	if a.cfg.Role == "sender" {
		hb.InputMode = a.cfg.Input.Mode
		if a.src != nil {
			hb.Encoder = a.src.Status()
		}
		if a.ctrl != nil {
			s := a.ctrl.Status()
			hb.ABR = &s
		}
	} else {
		hb.OutputMode = a.cfg.Output.Mode
		if a.out != nil {
			hb.Encoder = a.out.Status()
		}
	}
	hb.CPUPct = a.cpu()
	hb.MemPct = memPct()
	hb.TempC = tempC()
	a.mu.Lock()
	hb.Config = a.applied
	if a.zs != nil {
		z := *a.zs
		hb.ZCam = &z
	}
	if time.Since(a.tsAt) > 10*time.Second {
		a.tsAt = time.Now()
		go func() {
			t := tailscale()
			a.mu.Lock()
			a.ts = t
			a.mu.Unlock()
		}()
	}
	hb.Tailscale = a.ts
	a.mu.Unlock()
	return hb
}

func (a *Agent) cpu() float64 {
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
	dt, di := total-a.cpuPrev[0], idle-a.cpuPrev[1]
	first := a.cpuPrev[0] == 0
	a.cpuPrev = [2]uint64{total, idle}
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
		v, _ := strconv.ParseFloat(fs[1], 64)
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
