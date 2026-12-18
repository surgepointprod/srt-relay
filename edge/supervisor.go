package main

import (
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

	"github.com/surgepointprod/srt-relay/internal/srt"
)

// Supervisor owns the saved config and the running SRT worker (sender or receiver +
// heartbeat). It can stop and restart the worker in-process so the local web UI can
// save a new config without a systemd restart. It keeps running (state
// "unconfigured") when the config file is missing or still holds template placeholders.
type Supervisor struct {
	cfgPath   string
	wanIfaces string
	wanMode   string
	started   time.Time
	base      context.Context

	mu         sync.Mutex // protects the fields below
	cfg        *Config    // last loaded config as stored on disk (nil if missing/unreadable)
	cfgExists  bool
	cfgProblem string // why the config cannot run ("" when runnable)
	unconfig   bool
	runErr     string // worker failed after start
	worker     *worker
	gen        int

	restartMu sync.Mutex // serialises stop/start of the worker
}

type worker struct {
	cancel context.CancelFunc
	done   chan struct{}
	agent  *Agent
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

// configProblem returns "" when cfg can run, otherwise why not. unconfigured is true
// when the reason is a missing or not-yet-edited config (as opposed to a broken one).
func configProblem(cfg *Config, exists bool, loadErr error) (problem string, unconfigured bool) {
	if !exists {
		return "config file does not exist yet: set up this edge in the web UI", true
	}
	if loadErr != nil {
		return loadErr.Error(), false
	}
	switch {
	case cfg.Stream == "":
		return "stream is not set yet", true
	case isPlaceholder(cfg.Stream):
		return "stream still has the placeholder value " + cfg.Stream, true
	case cfg.Relay.Host == "":
		return "relay.host is not set yet", true
	case isPlaceholder(cfg.Relay.Host):
		return "relay.host still has the placeholder value " + cfg.Relay.Host, true
	case isPlaceholder(cfg.Relay.API):
		return "relay.api still has the placeholder value " + cfg.Relay.API, true
	case isPlaceholder(cfg.Relay.Token):
		return "relay.token still has the placeholder value", true
	case isPlaceholder(cfg.Passphrase):
		return "passphrase still has the placeholder value", true
	}
	c := cloneConfig(cfg)
	c.Defaults()
	if err := c.Validate(); err != nil {
		return err.Error(), false
	}
	return "", false
}

// NewSupervisor loads the config (if any) without starting anything.
func NewSupervisor(cfgPath, wanIfaces, wanMode string) *Supervisor {
	s := &Supervisor{cfgPath: cfgPath, wanIfaces: wanIfaces, wanMode: wanMode, started: time.Now()}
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

// prepare returns a runnable copy of cfg with defaults and CLI overrides applied.
func (s *Supervisor) prepare(cfg *Config) (*Config, []WANLink, error) {
	c := cloneConfig(cfg)
	if s.wanIfaces != "" {
		c.WAN.Links = ParseWANIfaces(s.wanIfaces)
	}
	if s.wanMode != "" {
		c.WAN.Mode = s.wanMode
	}
	c.Defaults()
	if err := c.Validate(); err != nil {
		return nil, nil, err
	}
	links, err := ResolveLinks(c.WAN.Links)
	if err != nil {
		return nil, nil, err
	}
	if (c.WAN.Mode == "broadcast" || c.WAN.Mode == "backup") && !srt.BondingSupported() {
		return nil, nil, errors.New("wan.mode " + c.WAN.Mode + " needs libsrt built with ENABLE_BONDING (run scripts/build-libsrt.sh)")
	}
	return c, links, nil
}

// start launches the worker for the current config if it is runnable.
func (s *Supervisor) start() {
	s.restartMu.Lock()
	defer s.restartMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startLocked()
}

func (s *Supervisor) startLocked() {
	s.runErr = ""
	if s.cfgProblem != "" {
		log.Printf("srt-edge: not connecting (%s); local web UI can configure it", s.cfgProblem)
		return
	}
	cfg, links, err := s.prepare(s.cfg)
	if err != nil {
		s.cfgProblem, s.unconfig = err.Error(), false
		log.Printf("srt-edge: not connecting: %v", err)
		return
	}
	ctx, cancel := context.WithCancel(s.base)
	a := &Agent{cfg: cfg, start: time.Now(), httpc: &http.Client{Timeout: 3 * time.Second}}
	a.applied = normalizeBroadcastFEC(cfg.Tunable(0))
	a.tr = NewTransport(cfg, links, LinkParams{LatencyMs: cfg.SRT.LatencyMs, FEC: cfg.SRT.FEC, OheadBWPct: cfg.SRT.OheadBWPct, WANMode: cfg.WAN.Mode})
	w := &worker{cancel: cancel, done: make(chan struct{}), agent: a}
	s.worker = w
	s.gen++
	go func() {
		defer close(w.done)
		if cfg.WAN.Mode == "srtla" {
			sl, err := StartSRTLA(ctx, cfg, links)
			if err != nil {
				s.setRunErr(w, err)
				return
			}
			a.tr.srtla = sl
		}
		io := cfg.Input.Mode
		if cfg.Role == "receiver" {
			io = "output " + cfg.Output.Mode
		}
		log.Printf("srt-edge %s: %s %s stream %q via %s:%d, profile %s, wan %s (%d link(s)), libsrt %s",
			Version, cfg.Role, io, cfg.Stream, cfg.Relay.Host, cfg.Relay.SRTPort, cfg.SRT.Profile, cfg.WAN.Mode, len(links), srt.Version)
		var err error
		if cfg.Role == "sender" {
			err = a.runSender(ctx)
		} else {
			err = a.runReceiver(ctx)
		}
		if err != nil {
			log.Printf("srt-edge: worker stopped: %v", err)
			s.setRunErr(w, err)
		}
	}()
}

func (s *Supervisor) setRunErr(w *worker, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.worker == w {
		s.runErr = err.Error()
	}
}

// stop cancels the running worker and waits for it (SRT sockets and local outputs close).
func (s *Supervisor) stop() {
	s.restartMu.Lock()
	defer s.restartMu.Unlock()
	s.stopWorker()
}

func (s *Supervisor) stopWorker() {
	s.mu.Lock()
	w := s.worker
	s.worker = nil
	s.mu.Unlock()
	if w == nil {
		return
	}
	w.cancel()
	select {
	case <-w.done:
	case <-time.After(10 * time.Second):
		log.Printf("srt-edge: previous worker did not stop within 10s")
	}
}

// reload re-reads the config file and restarts the worker.
func (s *Supervisor) reload() {
	s.restartMu.Lock()
	defer s.restartMu.Unlock()
	s.stopWorker()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	s.startLocked()
}

// restart stops and starts the worker with the current config (re-reading the file).
func (s *Supervisor) restart() { s.reload() }

// save validates and atomically writes cfg (0600), then restarts the worker with it.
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

// runSupervised is the normal (non -print-ffmpeg) entry point.
func runSupervised(cfgPath, wanIfaces, wanMode, httpAddr, webDir string, serveHTTP bool) {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	s := NewSupervisor(cfgPath, wanIfaces, wanMode)
	s.base = ctx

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
