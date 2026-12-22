package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/surgepointprod/srt-relay/internal/control"
	"github.com/surgepointprod/srt-relay/internal/srt"
)

// Supervisor owns the saved config, the in-memory log ring buffer, the device-level
// relay heartbeat loop, and one independent SRT worker per enabled channel.
// Saving a config update reconciles only channels whose effective config changed,
// leaving unchanged streams connected without interruption.
type Supervisor struct {
	cfgPath   string
	wanIfaces string
	wanMode   string
	started   time.Time
	base      context.Context
	logs      *LogBuffer
	httpc     *http.Client

	mu                  sync.Mutex // protects the fields below
	cfg                 *Config    // last loaded config as stored on disk (nil if missing/unreadable)
	cfgExists           bool
	cfgProblem          string // why the config cannot run ("" when runnable)
	unconfig            bool
	workers             map[string]*channelWorker
	channelStarts       map[string]int
	gen                 int
	hbCancel            context.CancelFunc
	hbDone              chan struct{}
	hbSig               string
	hbOK                bool
	hbAt                time.Time
	hbErr               string
	ackLogSeq           uint64
	lastRemoteConfigErr string
	lastAttemptedRemRev int64
	handledCmds         map[string]time.Time
	cpu                 cpuSampler
	ts                  *control.TailscaleStatus
	tsAt                time.Time

	restartMu sync.Mutex // serialises worker/heartbeat start/stop
}

type channelWorker struct {
	id     string
	ch     ChannelConfig
	sig    string
	cancel context.CancelFunc
	done   chan struct{}
	agent  *Agent
	starts int
	runErr string
}

func cloneConfig(c *Config) *Config {
	if c == nil {
		return &Config{}
	}
	b, _ := json.Marshal(c)
	out := &Config{}
	_ = json.Unmarshal(b, &out)
	return out
}

// isPlaceholder reports template text left in an example config.
func isPlaceholder(s string) bool {
	s = strings.TrimSpace(s)
	return strings.ContainsAny(s, "<>") || strings.EqualFold(s, "relay.example.com") ||
		strings.Contains(strings.ToLower(s), "example.com")
}

// configProblem returns "" when cfg can run at least one channel, otherwise why not.
// unconfigured is true when the reason is a missing or not-yet-edited config.
func configProblem(cfg *Config, exists bool, loadErr error) (problem string, unconfigured bool) {
	if !exists {
		return "config file does not exist yet: set up this edge in the web UI", true
	}
	if loadErr != nil {
		return loadErr.Error(), false
	}
	if isPlaceholder(cfg.Relay.API) {
		return "relay.api still has the placeholder value " + cfg.Relay.API, true
	}
	if isPlaceholder(cfg.Relay.Token) {
		return "relay.token still has the placeholder value", true
	}
	chs := cfg.EffectiveChannels()
	if len(chs) == 0 {
		return "no streams configured yet", true
	}
	if cfg.Relay.Host == "" {
		return "relay.host is not set yet", true
	}
	if isPlaceholder(cfg.Relay.Host) {
		return "relay.host still has the placeholder value " + cfg.Relay.Host, true
	}
	enabledCount := 0
	for _, ch := range chs {
		if isPlaceholder(ch.Stream) {
			return "stream still has the placeholder value " + ch.Stream, true
		}
		if isPlaceholder(ch.Passphrase) {
			return "passphrase still has the placeholder value", true
		}
		if ch.IsEnabled() {
			enabledCount++
		}
	}
	if err := validateDeviceAndChannels(cfg, true); err != nil {
		return err.Error(), false
	}
	if enabledCount == 0 {
		return "all configured channels are disabled", true
	}
	return "", false
}

// NewSupervisor loads the config (if any) without starting anything.
func NewSupervisor(cfgPath, wanIfaces, wanMode string) *Supervisor {
	s := &Supervisor{
		cfgPath:       cfgPath,
		wanIfaces:     wanIfaces,
		wanMode:       wanMode,
		started:       time.Now(),
		logs:          NewLogBuffer(DefaultLogCapacity),
		httpc:         &http.Client{Timeout: 3 * time.Second},
		workers:       map[string]*channelWorker{},
		channelStarts: map[string]int{},
		handledCmds:   map[string]time.Time{},
	}
	s.loadLocked()
	return s
}

func (s *Supervisor) loadLocked() {
	s.cfg, s.cfgExists, s.cfgProblem, s.unconfig = nil, false, "", true
	b, err := os.ReadFile(s.cfgPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		s.cfgProblem, s.unconfig = configProblem(nil, false, nil)
		return
	case err != nil:
		s.cfgExists = true
		s.cfgProblem, s.unconfig = fmt.Sprintf("cannot read %s: %v", s.cfgPath, err), false
		return
	}
	s.cfgExists = true
	c := &Config{}
	if err := json.Unmarshal(b, c); err != nil {
		s.cfgProblem, s.unconfig = fmt.Sprintf("%s: %v", s.cfgPath, err), false
		return
	}
	s.cfg = c
	s.cfgProblem, s.unconfig = configProblem(c, true, nil)
}

// prepareChannel returns a runnable single-channel *Config with defaults and CLI overrides applied.
func (s *Supervisor) prepareChannel(deviceCfg *Config, ch ChannelConfig) (*Config, []WANLink, error) {
	rc := deviceCfg.ChannelRuntimeConfig(ch)
	if s.wanIfaces != "" {
		rc.WAN.Links = ParseWANIfaces(s.wanIfaces)
	}
	if s.wanMode != "" {
		rc.WAN.Mode = s.wanMode
	}
	rc.Defaults()
	if err := rc.Validate(); err != nil {
		return nil, nil, err
	}
	links, err := ResolveLinks(rc.WAN.Links)
	if err != nil {
		return nil, nil, err
	}
	if (rc.WAN.Mode == "broadcast" || rc.WAN.Mode == "backup") && !srt.BondingSupported() {
		return nil, nil, errors.New("wan.mode " + rc.WAN.Mode + " needs libsrt built with ENABLE_BONDING (run scripts/build-libsrt.sh)")
	}
	return rc, links, nil
}

func channelSignature(rc *Config) string {
	type sigData struct {
		Role       string
		Stream     string
		Passphrase string
		RelayHost  string
		SRTPort    int
		SRTLAPort  int
		SRT        SRTConfig
		Input      InputConfig
		Output     OutputConfig
		ABR        ABRConfig
		WAN        WANConfig
		FFmpeg     string
	}
	b, _ := json.Marshal(sigData{
		Role:       rc.Role,
		Stream:     rc.Stream,
		Passphrase: rc.Passphrase,
		RelayHost:  rc.Relay.Host,
		SRTPort:    rc.Relay.SRTPort,
		SRTLAPort:  rc.Relay.SRTLAPort,
		SRT:        rc.SRT,
		Input:      rc.Input,
		Output:     rc.Output,
		ABR:        rc.ABR,
		WAN:        rc.WAN,
		FFmpeg:     rc.FFmpeg,
	})
	return string(b)
}

func heartbeatSignature(c *Config) string {
	if c == nil || strings.TrimSpace(c.Relay.API) == "" || isPlaceholder(c.Relay.API) {
		return ""
	}
	dc := cloneConfig(c)
	dc.DeviceDefaults()
	return fmt.Sprintf("%s|%s|%d", dc.Relay.API, dc.Relay.Token, dc.Relay.HeartbeatMs)
}

// start launches the heartbeat loop (if relay.api is set) and all runnable channel workers.
func (s *Supervisor) start() {
	s.reconcile()
}

// reconcile aligns running channel workers and the heartbeat loop with the currently loaded config.
// Unchanged enabled channels stay connected without interruption.
func (s *Supervisor) reconcile() {
	s.restartMu.Lock()
	defer s.restartMu.Unlock()

	s.mu.Lock()
	cfg := cloneConfig(s.cfg)
	problem := s.cfgProblem
	hasCfg := s.cfg != nil
	s.mu.Unlock()

	// 1. Reconcile device-level heartbeat loop (runs even when 0 channels are configured).
	s.reconcileHeartbeat(cfg, hasCfg)

	// 2. Compute desired enabled channels.
	type desiredChan struct {
		ch    ChannelConfig
		rc    *Config
		links []WANLink
		sig   string
		err   error
	}
	desired := map[string]*desiredChan{}
	var order []string
	if hasCfg && problem == "" {
		for _, ch := range cfg.EffectiveChannels() {
			if !ch.IsEnabled() {
				continue
			}
			rc, links, err := s.prepareChannel(cfg, ch)
			dc := &desiredChan{ch: ch, rc: rc, links: links, err: err}
			if err == nil {
				dc.sig = channelSignature(rc)
			}
			desired[ch.ID] = dc
			order = append(order, ch.ID)
		}
	} else if problem != "" {
		emitLog(s.logs, "warn", "", "srt-edge: not connecting (%s); local web UI can configure it", problem)
	}

	// 3. Stop workers that were removed, disabled, or changed.
	var toStop []*channelWorker
	s.mu.Lock()
	for id, w := range s.workers {
		dc, ok := desired[id]
		if !ok || dc.err != nil || dc.sig != w.sig {
			delete(s.workers, id)
			toStop = append(toStop, w)
		}
	}
	s.mu.Unlock()

	for _, w := range toStop {
		s.stopOneWorker(w)
	}

	// 4. Start new or changed channel workers.
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range order {
		if _, running := s.workers[id]; running {
			continue
		}
		dc := desired[id]
		if dc.err != nil {
			emitLog(s.logs, "error", id, "cannot start channel %q: %v", id, dc.err)
			continue
		}
		s.startChannelWorkerLocked(dc.ch, dc.rc, dc.links, dc.sig)
	}
	s.syncGradesLocked(cfg)
}

// syncGradesLocked pushes each channel's grading config to its running receiver stage.
// Grading changes never restart the SRT worker; only the grading subprocess is affected.
func (s *Supervisor) syncGradesLocked(cfg *Config) {
	if cfg == nil {
		return
	}
	for _, ch := range cfg.EffectiveChannels() {
		w := s.workers[ch.ID]
		if w == nil || w.agent == nil {
			continue
		}
		c := colorOf(ch)
		if ch.Role == "sender" {
			c.Enabled = false
		}
		w.agent.setColor(c)
	}
}

func (s *Supervisor) reconcileHeartbeat(cfg *Config, hasCfg bool) {
	wantSig := ""
	if hasCfg {
		wantSig = heartbeatSignature(cfg)
	}
	s.mu.Lock()
	curSig := s.hbSig
	curCancel := s.hbCancel
	curDone := s.hbDone
	s.mu.Unlock()

	if wantSig == curSig {
		return
	}
	if curCancel != nil {
		curCancel()
		select {
		case <-curDone:
		case <-time.After(5 * time.Second):
		}
		s.mu.Lock()
		s.hbCancel, s.hbDone, s.hbSig = nil, nil, ""
		s.hbOK = false
		s.mu.Unlock()
	}
	if wantSig == "" || s.base == nil {
		return
	}
	dc := cloneConfig(cfg)
	dc.DeviceDefaults()
	ctx, cancel := context.WithCancel(s.base)
	done := make(chan struct{})
	s.mu.Lock()
	s.hbCancel, s.hbDone, s.hbSig = cancel, done, wantSig
	s.mu.Unlock()
	go func() {
		defer close(done)
		s.heartbeatLoop(ctx, dc.Relay.API, dc.Relay.Token, dc.Relay.HeartbeatMs)
	}()
}

func (s *Supervisor) startChannelWorkerLocked(ch ChannelConfig, rc *Config, links []WANLink, sig string) {
	if s.base == nil {
		return
	}
	ctx, cancel := context.WithCancel(s.base)
	a := &Agent{
		channelID: ch.ID,
		cfg:       rc,
		start:     time.Now(),
		logs:      s.logs,
		httpc:     s.httpc,
	}
	a.applied = normalizeBroadcastFEC(rc.Tunable(0))
	a.lutDir = s.lutDir()
	pc := colorOf(ch)
	a.pendingColor = &pc
	a.tr = NewTransport(rc, links, LinkParams{
		LatencyMs:  rc.SRT.LatencyMs,
		FEC:        rc.SRT.FEC,
		OheadBWPct: rc.SRT.OheadBWPct,
		WANMode:    rc.WAN.Mode,
	})
	s.channelStarts[ch.ID]++
	s.gen++
	w := &channelWorker{
		id:     ch.ID,
		ch:     ch,
		sig:    sig,
		cancel: cancel,
		done:   make(chan struct{}),
		agent:  a,
		starts: s.channelStarts[ch.ID],
	}
	s.workers[ch.ID] = w
	go func() {
		defer close(w.done)
		if rc.WAN.Mode == "srtla" {
			sl, err := StartSRTLA(ctx, rc, links)
			if err != nil {
				s.setWorkerRunErr(w, err)
				return
			}
			a.tr.srtla = sl
		}
		ioDesc := rc.Input.Mode
		if rc.Role == "receiver" {
			ioDesc = "output " + rc.Output.Mode
		}
		emitLog(s.logs, "info", ch.ID, "srt-edge %s: %s %s stream %q via %s:%d, profile %s, latency %d ms, wan %s (%d link(s)), libsrt %s",
			Version, rc.Role, ioDesc, rc.Stream, rc.Relay.Host, rc.Relay.SRTPort, rc.SRT.Profile, rc.SRT.LatencyMs, rc.WAN.Mode, len(links), srt.Version)
		var err error
		if rc.Role == "sender" {
			err = a.runSender(ctx)
		} else {
			err = a.runReceiver(ctx)
		}
		if err != nil {
			emitLog(s.logs, "error", ch.ID, "worker stopped: %v", err)
			s.setWorkerRunErr(w, err)
		}
	}()
}

func (s *Supervisor) setWorkerRunErr(w *channelWorker, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.workers[w.id]; ok && cur == w {
		w.runErr = err.Error()
	}
}

func (s *Supervisor) stopOneWorker(w *channelWorker) {
	if w == nil {
		return
	}
	w.cancel()
	select {
	case <-w.done:
	case <-time.After(10 * time.Second):
		emitLog(s.logs, "warn", w.id, "previous worker did not stop within 10s")
	}
}

// stop cancels all running workers and the heartbeat loop.
func (s *Supervisor) stop() {
	s.restartMu.Lock()
	defer s.restartMu.Unlock()

	s.mu.Lock()
	hbCancel, hbDone := s.hbCancel, s.hbDone
	s.hbCancel, s.hbDone, s.hbSig = nil, nil, ""
	ws := make([]*channelWorker, 0, len(s.workers))
	for id, w := range s.workers {
		ws = append(ws, w)
		delete(s.workers, id)
	}
	s.mu.Unlock()

	if hbCancel != nil {
		hbCancel()
		select {
		case <-hbDone:
		case <-time.After(5 * time.Second):
		}
	}
	for _, w := range ws {
		s.stopOneWorker(w)
	}
}

// reload re-reads the config file and reconciles only changed channels.
func (s *Supervisor) reload() {
	s.mu.Lock()
	s.loadLocked()
	s.mu.Unlock()
	s.reconcile()
}

// reconnect restarts one channel (if channelID != "") or all enabled channels (if empty).
func (s *Supervisor) reconnect(channelID string) error {
	s.restartMu.Lock()
	defer s.restartMu.Unlock()

	s.mu.Lock()
	s.loadLocked()
	cfg := cloneConfig(s.cfg)
	problem := s.cfgProblem
	hasCfg := s.cfg != nil
	s.mu.Unlock()

	if !hasCfg {
		return errors.New("edge is not configured")
	}
	if channelID != "" {
		var target *ChannelConfig
		for _, ch := range cfg.EffectiveChannels() {
			if ch.ID == channelID {
				cp := ch
				target = &cp
				break
			}
		}
		if target == nil {
			return fmt.Errorf("unknown channel %q", channelID)
		}
		s.mu.Lock()
		w := s.workers[channelID]
		delete(s.workers, channelID)
		s.mu.Unlock()
		s.stopOneWorker(w)
		emitLog(s.logs, "info", channelID, "reconnecting channel %q", channelID)
		if !target.IsEnabled() || problem != "" {
			return nil
		}
		rc, links, err := s.prepareChannel(cfg, *target)
		if err != nil {
			return err
		}
		s.mu.Lock()
		s.startChannelWorkerLocked(*target, rc, links, channelSignature(rc))
		s.mu.Unlock()
		return nil
	}

	// Reconnect all channels.
	s.mu.Lock()
	ws := make([]*channelWorker, 0, len(s.workers))
	for id, w := range s.workers {
		ws = append(ws, w)
		delete(s.workers, id)
	}
	s.mu.Unlock()
	for _, w := range ws {
		s.stopOneWorker(w)
	}
	emitLog(s.logs, "info", "", "reconnecting all channels")
	if problem != "" {
		return nil
	}
	for _, ch := range cfg.EffectiveChannels() {
		if !ch.IsEnabled() {
			continue
		}
		rc, links, err := s.prepareChannel(cfg, ch)
		if err != nil {
			emitLog(s.logs, "error", ch.ID, "cannot start channel %q: %v", ch.ID, err)
			continue
		}
		s.mu.Lock()
		s.startChannelWorkerLocked(ch, rc, links, channelSignature(rc))
		s.mu.Unlock()
	}
	return nil
}

// restart stops and starts all workers with the current config.
func (s *Supervisor) restart() { _ = s.reconnect("") }

// save atomically writes cfg (0600) and reconciles only changed channels.
func (s *Supervisor) save(cfg *Config) error {
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	dir := filepath.Dir(s.cfgPath)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("cannot create %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".config-*.json")
	if err != nil {
		return fmt.Errorf("cannot write %s: %w", dir, err)
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, s.cfgPath); err != nil {
		return fmt.Errorf("cannot replace %s: %w", s.cfgPath, err)
	}
	s.reload()
	return nil
}

// ---- device-level relay heartbeat & remote control ----

func (s *Supervisor) heartbeatLoop(ctx context.Context, apiURL, token string, intervalMs int) {
	if intervalMs <= 0 {
		intervalMs = 1000
	}
	emitLog(s.logs, "info", "", "relay heartbeat started -> %s", apiURL)
	// Send an immediate initial heartbeat so the edge shows up right away.
	s.doHeartbeatTick(ctx, apiURL, token)

	t := time.NewTicker(time.Duration(intervalMs) * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.doHeartbeatTick(ctx, apiURL, token)
		}
	}
}

func (s *Supervisor) doHeartbeatTick(ctx context.Context, apiURL, token string) {
	err := s.sendHeartbeat(ctx, apiURL, token)
	s.mu.Lock()
	prevOK := s.hbOK
	s.hbOK = err == nil
	if err == nil {
		s.hbAt = time.Now()
		s.hbErr = ""
	} else {
		s.hbErr = err.Error()
	}
	s.mu.Unlock()
	if err != nil {
		emitLog(s.logs, "error", "", "heartbeat: %v", err)
	} else if !prevOK {
		emitLog(s.logs, "info", "", "relay heartbeat connected")
	}
}

func (s *Supervisor) sendHeartbeat(ctx context.Context, apiURL, token string) error {
	hb := s.heartbeatSnapshot()
	body, _ := json.Marshal(hb)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(apiURL, "/")+"/api/edge/heartbeat", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := s.httpc.Do(req)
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

	s.mu.Lock()
	if hr.AckLogSeq > s.ackLogSeq {
		s.ackLogSeq = hr.AckLogSeq
	}
	localRev := int64(0)
	if s.cfg != nil {
		localRev = s.cfg.ConfigRev
	}
	lastAttempted := s.lastAttemptedRemRev
	s.mu.Unlock()

	// 1. Apply full remote config asynchronously so reconcileHeartbeat never waits on itself.
	if hr.DesiredConfig != nil && hr.DesiredConfig.ConfigRev > localRev && hr.DesiredConfig.ConfigRev != lastAttempted {
		s.mu.Lock()
		s.lastAttemptedRemRev = hr.DesiredConfig.ConfigRev
		s.mu.Unlock()
		go s.applyRemoteConfig(hr.DesiredConfig)
	} else if hr.DesiredConfig == nil && hr.Config.Version > 0 {
		// Legacy single-stream EdgeConfig tunable patch.
		s.mu.Lock()
		var primary *Agent
		for _, ch := range s.cfg.EffectiveChannels() {
			if w, ok := s.workers[ch.ID]; ok {
				primary = w.agent
				break
			}
		}
		s.mu.Unlock()
		if primary != nil {
			primary.mu.Lock()
			curVer := primary.applied.Version
			primary.mu.Unlock()
			if hr.Config.Version > curVer {
				primary.apply(ctx, hr.Config)
			}
		}
	}

	// 2. Execute any queued remote commands asynchronously.
	for _, cmd := range hr.Commands {
		go s.handleRemoteCommand(cmd)
	}
	return nil
}

func (s *Supervisor) applyRemoteConfig(rc *control.RemoteConfig) {
	s.mu.Lock()
	cur := cloneConfig(s.cfg)
	s.lastAttemptedRemRev = rc.ConfigRev
	s.mu.Unlock()

	// Merge remote config on top of local secrets.
	merged := &Config{
		ConfigRev: rc.ConfigRev,
		ID:        rc.ID,
		Name:      rc.Name,
		Relay:     rc.Relay,
		WAN:       rc.WAN,
		FFmpeg:    rc.FFmpeg,
		Channels:  EnsureChannelIDs(rc.Channels),
	}
	if merged.ID == "" {
		merged.ID = cur.ID
	}
	if merged.Name == "" {
		merged.Name = cur.Name
	}
	if merged.Relay.Host == "" {
		merged.Relay.Host = cur.Relay.Host
	}
	if merged.Relay.SRTPort == 0 {
		merged.Relay.SRTPort = cur.Relay.SRTPort
	}
	if merged.Relay.API == "" {
		merged.Relay.API = cur.Relay.API
	}
	if merged.Relay.HeartbeatMs == 0 {
		merged.Relay.HeartbeatMs = cur.Relay.HeartbeatMs
	}
	if strings.TrimSpace(merged.Relay.Token) == "" {
		merged.Relay.Token = cur.Relay.Token
	}
	merged.Relay.HasToken = false

	// Preserve existing per-channel passphrases when omitted/blank.
	curChs := cur.EffectiveChannels()
	curPassByID := map[string]string{}
	for _, ch := range curChs {
		if ch.Passphrase != "" && !isPlaceholder(ch.Passphrase) {
			curPassByID[ch.ID] = ch.Passphrase
		}
	}
	for i := range merged.Channels {
		merged.Channels[i].HasPassphrase = false
		if strings.TrimSpace(merged.Channels[i].Passphrase) == "" {
			if p, ok := curPassByID[merged.Channels[i].ID]; ok {
				merged.Channels[i].Passphrase = p
			} else if len(merged.Channels) == 1 && len(curChs) == 1 && curChs[0].Passphrase != "" && !isPlaceholder(curChs[0].Passphrase) {
				merged.Channels[i].Passphrase = curChs[0].Passphrase
			}
		}
		if merged.Channels[i].Enabled == nil {
			merged.Channels[i].Enabled = boolPtr(true)
		}
	}

	// The relay dashboard does not manage grading: keep local color settings for channels it omits.
	{
		curByID := map[string]*ColorConfig{}
		for _, ch := range curChs {
			if ch.Color != nil {
				c := *ch.Color
				curByID[ch.ID] = &c
			}
		}
		for i := range merged.Channels {
			if merged.Channels[i].Color == nil {
				merged.Channels[i].Color = curByID[merged.Channels[i].ID]
			}
		}
	}

	if err := validateDeviceAndChannels(merged, false); err != nil {
		s.mu.Lock()
		s.lastRemoteConfigErr = err.Error()
		s.mu.Unlock()
		emitLog(s.logs, "error", "", "remote config rev %d rejected: %v", rc.ConfigRev, err)
		return
	}

	if err := s.save(merged); err != nil {
		s.mu.Lock()
		s.lastRemoteConfigErr = err.Error()
		s.mu.Unlock()
		emitLog(s.logs, "error", "", "remote config rev %d save failed: %v", rc.ConfigRev, err)
		return
	}

	s.mu.Lock()
	s.lastRemoteConfigErr = ""
	s.mu.Unlock()
	emitLog(s.logs, "info", "", "remote config applied (rev %d)", rc.ConfigRev)
}

func (s *Supervisor) handleRemoteCommand(cmd control.EdgeCommand) {
	if cmd.ID == "" {
		return
	}
	s.mu.Lock()
	if _, seen := s.handledCmds[cmd.ID]; seen {
		s.mu.Unlock()
		return
	}
	s.handledCmds[cmd.ID] = time.Now()
	if len(s.handledCmds) > 200 {
		cutoff := time.Now().Add(-10 * time.Minute)
		for k, t := range s.handledCmds {
			if t.Before(cutoff) {
				delete(s.handledCmds, k)
			}
		}
	}
	s.mu.Unlock()

	switch cmd.Type {
	case "reconnect":
		emitLog(s.logs, "info", cmd.ChannelID, "remote command: reconnect (channel=%q)", cmd.ChannelID)
		if err := s.reconnect(cmd.ChannelID); err != nil {
			emitLog(s.logs, "error", cmd.ChannelID, "remote reconnect failed: %v", err)
		}
	default:
		emitLog(s.logs, "warn", "", "unknown remote command type %q", cmd.Type)
	}
}

func (s *Supervisor) heartbeatSnapshot() control.Heartbeat {
	st := s.status()
	host, _ := os.Hostname()

	s.mu.Lock()
	cfg := cloneConfig(s.cfg)
	ackSeq := s.ackLogSeq
	cpuPct := s.cpu.sample()
	if time.Since(s.tsAt) > 10*time.Second {
		s.tsAt = time.Now()
		go func() {
			t := tailscale()
			s.mu.Lock()
			s.ts = t
			s.mu.Unlock()
		}()
	}
	ts := s.ts

	// Build full ChannelTelemetry for each channel.
	chs := cfg.EffectiveChannels()
	chTel := make([]control.ChannelTelemetry, 0, len(chs))
	var primaryApplied control.EdgeConfig
	var primaryZCam *control.ZCamStatus
	var primaryEnc *control.EncoderStatus
	var primaryABR *control.ChannelTelemetry
	var primarySRT control.SRTStatus
	for i, ch := range chs {
		rc := cfg.ChannelRuntimeConfig(ch)
		ct := control.ChannelTelemetry{
			ID:        ch.ID,
			Name:      ch.Name,
			Enabled:   ch.IsEnabled(),
			Role:      rc.Role,
			Stream:    rc.Stream,
			Profile:   rc.SRT.Profile,
			LatencyMs: rc.SRT.LatencyMs,
			State:     "disabled",
			SRT:       control.SRTStatus{State: "disconnected", WANLinks: 1},
		}
		if rc.Role == "sender" {
			ct.InputMode = rc.Input.Mode
		} else {
			ct.OutputMode = rc.Output.Mode
			ct.OutputURL = outputURL(rc)
		}
		if ch.IsEnabled() {
			w := s.workers[ch.ID]
			ct.WorkerStarts = s.channelStarts[ch.ID]
			if w == nil {
				ct.State = "error"
				ct.LastError = s.cfgProblem
				if ct.LastError == "" {
					ct.LastError = "worker is not running"
				}
			} else if w.runErr != "" {
				ct.State = "error"
				ct.LastError = w.runErr
			} else {
				ct.WorkerRunning = true
				a := w.agent
				srtSt := a.tr.Status()
				ct.SRT = srtSt
				if srtSt.LatencyMs > 0 {
					ct.LatencyMs = srtSt.LatencyMs
				}
				if rc.Role == "sender" {
					if a.src != nil {
						ct.Encoder = a.src.Status()
					}
					if a.ctrl != nil {
						as := a.ctrl.Status()
						ct.ABR = &as
					}
					a.mu.Lock()
					if a.zs != nil {
						z := *a.zs
						ct.ZCam = &z
					}
					if i == 0 {
						primaryApplied = a.applied
					}
					a.mu.Unlock()
				} else {
					if a.out != nil {
						ct.Encoder = a.out.Status()
					}
					if i == 0 {
						a.mu.Lock()
						primaryApplied = a.applied
						a.mu.Unlock()
					}
				}
				switch {
				case srtSt.Connected:
					ct.State = "connected"
				case srtSt.LastError != "":
					ct.State = "error"
					ct.LastError = srtSt.LastError
				default:
					ct.State = "connecting"
				}
			}
		}
		if i == 0 {
			primarySRT = ct.SRT
			primaryZCam = ct.ZCam
			primaryEnc = ct.Encoder
			cp := ct
			primaryABR = &cp
		}
		chTel = append(chTel, ct)
	}
	s.mu.Unlock()

	san := cfg.ToSanitizedRemoteConfig()
	logs, _ := s.logs.Query(100, ackSeq, "")

	hb := control.Heartbeat{
		ID:                    st.ID,
		Name:                  st.Name,
		Role:                  st.Role,
		Stream:                st.Stream,
		OutputMode:            st.OutputMode,
		Version:               Version,
		SRTVersion:            srt.Version,
		Hostname:              host,
		UptimeS:               float64(st.UptimeS),
		CPUPct:                cpuPct,
		MemPct:                memPct(),
		TempC:                 tempC(),
		State:                 st.State,
		LastError:             st.LastError,
		ConfigRev:             st.ConfigRev,
		LastRemoteConfigError: st.LastRemoteConfigError,
		SRT:                   primarySRT,
		ZCam:                  primaryZCam,
		Encoder:               primaryEnc,
		Tailscale:             ts,
		Config:                primaryApplied,
		Channels:              chTel,
		DeviceConfig:          &san,
		Logs:                  logs,
	}
	if primaryABR != nil {
		hb.InputMode = primaryABR.InputMode
		hb.ABR = primaryABR.ABR
	}
	return hb
}

// runSupervised is the normal (non -print-ffmpeg) entry point.
func runSupervised(cfgPath, wanIfaces, wanMode, httpAddr, webDir string, serveHTTP bool) {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	s := NewSupervisor(cfgPath, wanIfaces, wanMode)
	s.base = ctx
	attachStdLog(s.logs)

	var srv *http.Server
	if serveHTTP {
		var err error
		srv, err = startWebServer(s, httpAddr, webDir)
		if err != nil {
			log.Fatalf("local web UI on %s: %v", httpAddr, err)
		}
	} else if s.cfgProblem != "" {
		// Without the web UI keep the old behaviour: fail fast on a bad config.
		log.Fatal(s.cfgProblem)
	}
	s.start()
	<-ctx.Done()
	s.stop()
	if srv != nil {
		sctx, c := context.WithTimeout(context.Background(), 3*time.Second)
		_ = srv.Shutdown(sctx)
		c()
	}
}
