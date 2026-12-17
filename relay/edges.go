package main

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/surgepointprod/srt-relay/internal/control"
	"github.com/surgepointprod/srt-relay/internal/optimizer"
)

// OnlineWindow is how long after the last heartbeat an edge counts as online.
const OnlineWindow = 5 * time.Second

type edgeEntry struct {
	hb       control.Heartbeat
	lastSeen time.Time
	remote   string
	desired  control.EdgeConfig
}

// EdgeRegistry tracks edge agents and their desired configuration.
type EdgeRegistry struct {
	mu    sync.RWMutex
	edges map[string]*edgeEntry
	store *Store
}

// NewEdgeRegistry creates a registry.
func NewEdgeRegistry(store *Store) *EdgeRegistry {
	return &EdgeRegistry{edges: map[string]*edgeEntry{}, store: store}
}

// Heartbeat records telemetry and returns the desired config.
func (r *EdgeRegistry) Heartbeat(hb control.Heartbeat, remote string, now time.Time) control.EdgeConfig {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.edges[hb.ID]
	if e == nil {
		e = &edgeEntry{}
		if d, ok := r.store.EdgeConfig(hb.ID); ok {
			e.desired = d
		}
		r.edges[hb.ID] = e
	}
	e.hb, e.lastSeen, e.remote = hb, now, remote
	// First contact (or edge restarted with a newer local config): adopt what the edge runs.
	if e.desired.Version == 0 || hb.Config.Version > e.desired.Version {
		e.desired = hb.Config
		if e.desired.Version == 0 {
			e.desired.Version = 1
		}
		_ = r.store.SaveEdgeConfig(hb.ID, e.desired)
	}
	return e.desired
}

// ConfigPatch is a partial config update from the dashboard.
type ConfigPatch struct {
	Preset     *string      `json:"preset"`
	LatencyMs  *int         `json:"latency_ms"`
	FEC        *string      `json:"fec"`
	OheadBWPct *int         `json:"oheadbw_pct"`
	ABR        *control.ABR `json:"abr"`
	MultiWAN   *string      `json:"multi_wan"`
}

// ValidateFEC checks a packet-filter string.
func ValidateFEC(f string) error {
	if f == "" {
		return nil
	}
	if !strings.HasPrefix(f, "fec,") {
		return fmt.Errorf("FEC must start with 'fec,'")
	}
	cols, rows := optimizer.ParseFEC(f)
	if cols < 1 || cols > 100 || rows < -100 || rows > 100 || rows == 0 {
		return fmt.Errorf("FEC cols 1-100, rows 1-100")
	}
	for _, part := range strings.Split(f, ",")[1:] {
		kv := strings.SplitN(part, ":", 2)
		if len(kv) != 2 {
			return fmt.Errorf("bad FEC parameter %q", part)
		}
		switch kv[0] {
		case "cols", "rows":
		case "layout":
			if kv[1] != "staircase" && kv[1] != "even" {
				return fmt.Errorf("layout must be staircase or even")
			}
		case "arq":
			if kv[1] != "always" && kv[1] != "onreq" && kv[1] != "never" {
				return fmt.Errorf("arq must be always, onreq or never")
			}
		default:
			return fmt.Errorf("unknown FEC parameter %q", kv[0])
		}
	}
	return nil
}

// Apply merges a patch into the desired config of an edge and bumps its version.
func (r *EdgeRegistry) Apply(id string, p ConfigPatch) (control.EdgeConfig, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.edges[id]
	if e == nil {
		return control.EdgeConfig{}, fmt.Errorf("unknown edge %q", id)
	}
	c := e.desired
	if p.Preset != nil {
		pr, ok := optimizer.Preset(*p.Preset)
		if !ok {
			return c, fmt.Errorf("unknown preset %q", *p.Preset)
		}
		c.LatencyMs, c.FEC, c.OheadBWPct, c.Preset, c.Profile = pr.LatencyMs, pr.FEC, pr.OheadBWPct, pr.ID, pr.ID
		c.ABR = control.ABR{Enabled: pr.ABR.Enabled, MinKbps: pr.ABR.MinKbps, MaxKbps: pr.ABR.MaxKbps}
		if e.hb.SRT.WANLinks >= 2 && c.MultiWAN != "srtla" {
			c.MultiWAN = pr.MultiWAN
		}
	} else if p.LatencyMs != nil || p.FEC != nil || p.ABR != nil || p.OheadBWPct != nil {
		c.Preset = optimizer.Custom
	}
	if p.LatencyMs != nil {
		if *p.LatencyMs < 20 || *p.LatencyMs > 20000 {
			return c, fmt.Errorf("latency must be 20-20000 ms")
		}
		c.LatencyMs = *p.LatencyMs
	}
	if p.FEC != nil {
		if err := ValidateFEC(*p.FEC); err != nil {
			return c, err
		}
		c.FEC = *p.FEC
	}
	if p.OheadBWPct != nil {
		if *p.OheadBWPct < 5 || *p.OheadBWPct > 100 {
			return c, fmt.Errorf("overhead bandwidth must be 5-100%%")
		}
		c.OheadBWPct = *p.OheadBWPct
	}
	if p.ABR != nil {
		a := *p.ABR
		// Strict range only while ABR is on; a disabled ABR may carry min/max 0 (unused).
		if a.Enabled && (a.MinKbps < 100 || a.MaxKbps < a.MinKbps || a.MaxKbps > 200000) {
			return c, fmt.Errorf("ABR needs 100 <= min <= max <= 200000 kbps")
		}
		if !a.Enabled && (a.MinKbps < 0 || a.MaxKbps < 0 || a.MaxKbps > 200000) {
			return c, fmt.Errorf("ABR min/max must be 0-200000 kbps")
		}
		c.ABR = a
	}
	if p.MultiWAN != nil {
		switch *p.MultiWAN {
		case "single", "broadcast", "backup", "srtla":
		default:
			return c, fmt.Errorf("multi-WAN mode must be single, broadcast, backup or srtla")
		}
		if *p.MultiWAN != "single" && e.hb.SRT.WANLinks < 2 {
			return c, fmt.Errorf("edge reports %d WAN link(s); multi-WAN needs 2+", e.hb.SRT.WANLinks)
		}
		c.MultiWAN = *p.MultiWAN
	}
	if c.MultiWAN == "broadcast" && c.FEC != "" {
		if p.FEC != nil && *p.FEC != "" {
			return c, fmt.Errorf("FEC is not supported on broadcast groups (libsrt 1.5.7); broadcast duplication already recovers loss")
		}
		c.FEC = ""
	}
	c.Version++
	if hv := e.hb.Config.Version; c.Version <= hv {
		c.Version = hv + 1
	}
	e.desired = c
	_ = r.store.SaveEdgeConfig(id, c)
	return c, nil
}

// EdgeView is the JSON view of an edge.
type EdgeView struct {
	control.Heartbeat
	LastSeen int64              `json:"last_seen"`
	AgeS     float64            `json:"age_s"`
	Online   bool               `json:"online"`
	Remote   string             `json:"remote"`
	Desired  control.EdgeConfig `json:"desired"`
	Pending  bool               `json:"pending"`
}

// List returns all edges sorted by id.
func (r *EdgeRegistry) List(now time.Time) []EdgeView {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]EdgeView, 0, len(r.edges))
	for _, e := range r.edges {
		age := now.Sub(e.lastSeen)
		out = append(out, EdgeView{Heartbeat: e.hb, LastSeen: e.lastSeen.UnixMilli(), AgeS: float64(age.Milliseconds()) / 1000,
			Online: age < OnlineWindow, Remote: e.remote, Desired: e.desired, Pending: e.desired.Version > e.hb.Config.Version})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// ForStream returns ids of online edges attached to a stream.
func (r *EdgeRegistry) ForStream(name string) []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ids := []string{}
	for id, e := range r.edges {
		if e.hb.Stream == name && time.Since(e.lastSeen) < OnlineWindow {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// WANLinks returns the max WAN link count reported by online edges of a stream/role.
func (r *EdgeRegistry) WANLinks(stream, role string) int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	n := 0
	for _, e := range r.edges {
		if e.hb.Stream == stream && e.hb.Role == role && time.Since(e.lastSeen) < OnlineWindow && e.hb.SRT.WANLinks > n {
			n = e.hb.SRT.WANLinks
		}
	}
	return n
}
