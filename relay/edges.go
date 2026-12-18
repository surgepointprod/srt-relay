package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/surgepointprod/srt-relay/internal/control"
	"github.com/surgepointprod/srt-relay/internal/optimizer"
)

// OnlineWindow is how long after the last heartbeat an edge counts as online.
const OnlineWindow = 5 * time.Second

// EdgeLogCapacity is how many log entries the relay keeps per edge in memory.
const EdgeLogCapacity = 500

type edgeEntry struct {
	hb                  control.Heartbeat
	lastSeen            time.Time
	remote              string
	desired             control.EdgeConfig
	desiredConfig       *control.RemoteConfig
	pendingConfigRev    int64
	appliedConfigRev    int64
	lastRemoteConfigErr string
	logs                []control.LogEntry
	ackLogSeq           uint64
	commands            []control.EdgeCommand
}

// EdgeRegistry tracks edge agents, their logs, queued commands, and desired configurations.
type EdgeRegistry struct {
	mu    sync.RWMutex
	edges map[string]*edgeEntry
	store *Store
}

// NewEdgeRegistry creates a registry.
func NewEdgeRegistry(store *Store) *EdgeRegistry {
	return &EdgeRegistry{edges: map[string]*edgeEntry{}, store: store}
}

// Heartbeat records telemetry + incremental logs and returns desired config, log ack, and commands.
func (r *EdgeRegistry) Heartbeat(hb control.Heartbeat, remote string, now time.Time) control.HeartbeatResponse {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.edges[hb.ID]
	if e == nil {
		e = &edgeEntry{}
		if d, ok := r.store.EdgeConfig(hb.ID); ok {
			e.desired = d
		}
		if rc, ok := r.store.EdgeRemoteConfig(hb.ID); ok {
			cp := rc
			e.desiredConfig = &cp
			e.pendingConfigRev = rc.ConfigRev
		}
		r.edges[hb.ID] = e
	}
	e.hb, e.lastSeen, e.remote = hb, now, remote
	e.appliedConfigRev = hb.ConfigRev
	e.lastRemoteConfigErr = hb.LastRemoteConfigError
	if hb.ConfigRev > e.pendingConfigRev {
		e.pendingConfigRev = hb.ConfigRev
	}

	// Legacy EdgeConfig adoption.
	if e.desired.Version == 0 || hb.Config.Version > e.desired.Version {
		e.desired = hb.Config
		if e.desired.Version == 0 {
			e.desired.Version = 1
		}
		_ = r.store.SaveEdgeConfig(hb.ID, e.desired)
	}

	// Ingest incremental logs (deduplicated by seq; if edge restarted and seq reset, accept new stream).
	for _, entry := range hb.Logs {
		if entry.Seq == 0 {
			continue
		}
		if len(e.logs) > 0 && entry.Seq <= e.ackLogSeq {
			// Detect edge restart where seq restarted at 1.
			if entry.Seq == 1 && e.ackLogSeq > 1 {
				e.ackLogSeq = 0
			} else {
				continue
			}
		}
		if len(e.logs) >= EdgeLogCapacity {
			copy(e.logs, e.logs[1:])
			e.logs[len(e.logs)-1] = entry
		} else {
			e.logs = append(e.logs, entry)
		}
		if entry.Seq > e.ackLogSeq {
			e.ackLogSeq = entry.Seq
		}
	}

	resp := control.HeartbeatResponse{
		Config:     e.desired,
		ServerTime: now.UnixMilli(),
		AckLogSeq:  e.ackLogSeq,
	}
	if e.desiredConfig != nil && e.desiredConfig.ConfigRev > hb.ConfigRev {
		cp := *e.desiredConfig
		resp.DesiredConfig = &cp
	}
	if len(e.commands) > 0 {
		resp.Commands = append([]control.EdgeCommand(nil), e.commands...)
		e.commands = nil
	}
	return resp
}

// ConfigPatch is a legacy partial config update from the dashboard.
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

// Apply merges a legacy patch into the desired config of an edge and bumps its version.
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

// ---- full remote config & commands ----

var edgeIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$`)

func validHostPort(s string) bool {
	h, p, err := net.SplitHostPort(s)
	if err != nil || (h == "" && !strings.HasPrefix(s, ":")) {
		return false
	}
	n, err := strconv.Atoi(p)
	return err == nil && n > 0 && n < 65536
}

func sanitizeRemoteConfig(rc control.RemoteConfig) control.RemoteConfig {
	out := rc
	out.Relay.HasToken = out.Relay.HasToken || out.Relay.Token != ""
	out.Relay.Token = ""
	chs := make([]control.ChannelConfig, len(rc.Channels))
	for i, ch := range rc.Channels {
		ch.HasPassphrase = ch.HasPassphrase || ch.Passphrase != ""
		ch.Passphrase = ""
		en := ch.IsEnabled()
		ch.Enabled = &en
		chs[i] = ch
	}
	out.Channels = chs
	return out
}

func validateRemoteConfig(rc *control.RemoteConfig) error {
	if rc.ID != "" && !edgeIDRe.MatchString(rc.ID) {
		return errors.New("id may only contain letters, digits, '.', '_' and '-' (max 63)")
	}
	if rc.Relay.SRTPort != 0 && (rc.Relay.SRTPort < 1 || rc.Relay.SRTPort > 65535) {
		return fmt.Errorf("relay.srt_port %d is out of range (1-65535)", rc.Relay.SRTPort)
	}
	if rc.Relay.API != "" {
		u, err := url.Parse(rc.Relay.API)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("relay.api %q must be an http:// or https:// URL", rc.Relay.API)
		}
	}
	seenIDs := map[string]bool{}
	seenSRTListen := map[string]string{}
	for i := range rc.Channels {
		ch := &rc.Channels[i]
		ch.ID = strings.TrimSpace(ch.ID)
		ch.Stream = strings.TrimSpace(ch.Stream)
		if ch.ID != "" {
			if !edgeIDRe.MatchString(ch.ID) {
				return fmt.Errorf("channel id %q is invalid", ch.ID)
			}
			if seenIDs[ch.ID] {
				return fmt.Errorf("duplicate channel id %q", ch.ID)
			}
			seenIDs[ch.ID] = true
		}
		if ch.Role == "" {
			ch.Role = "receiver"
		}
		if ch.Role != "receiver" && ch.Role != "sender" {
			return fmt.Errorf("channel %q: role must be receiver or sender", ch.ID)
		}
		if ch.Stream == "" {
			return fmt.Errorf("channel %q: stream is required", ch.ID)
		}
		if strings.ContainsAny(ch.Stream, " /\\?#&") || len(ch.Stream) > 64 {
			return fmt.Errorf("channel %q: invalid stream name %q", ch.ID, ch.Stream)
		}
		if ch.Passphrase != "" && (len(ch.Passphrase) < 10 || len(ch.Passphrase) > 79) {
			return fmt.Errorf("channel %q: passphrase must be 10-79 characters", ch.ID)
		}
		if ch.Profile != "" && ch.Profile != optimizer.Custom {
			if _, ok := optimizer.Preset(ch.Profile); !ok {
				return fmt.Errorf("channel %q: unknown profile %q", ch.ID, ch.Profile)
			}
		}
		if ch.LatencyMs != 0 && (ch.LatencyMs < 20 || ch.LatencyMs > 20000) {
			return fmt.Errorf("channel %q: latency_ms must be 20-20000", ch.ID)
		}
		if ch.Role == "receiver" {
			switch ch.Output.Mode {
			case "", "udp":
				if ch.Output.UDP != "" && !validHostPort(ch.Output.UDP) {
					return fmt.Errorf("channel %q: output.udp %q must be host:port", ch.ID, ch.Output.UDP)
				}
			case "srt":
				if ch.Output.SRTListen == "" || !validHostPort(ch.Output.SRTListen) {
					return fmt.Errorf("channel %q: output.srt_listen %q must be host:port", ch.ID, ch.Output.SRTListen)
				}
				if ch.IsEnabled() {
					_, port, _ := net.SplitHostPort(ch.Output.SRTListen)
					if other, dup := seenSRTListen[port]; dup {
						return fmt.Errorf("duplicate output.srt_listen port %s between channels %q and %q", port, other, ch.ID)
					}
					seenSRTListen[port] = ch.ID
				}
			case "decklink":
				if ch.Output.DeckLink == "" {
					return fmt.Errorf("channel %q: output.decklink is required", ch.ID)
				}
			default:
				return fmt.Errorf("channel %q: unknown output.mode %q", ch.ID, ch.Output.Mode)
			}
		} else {
			switch ch.Input.Mode {
			case "", "zcam", "sdi", "lan":
			default:
				return fmt.Errorf("channel %q: unknown input.mode %q", ch.ID, ch.Input.Mode)
			}
		}
	}
	return nil
}

// EdgeConfigView is returned by GET /api/edges/{id}/config.
type EdgeConfigView struct {
	EdgeID                string                `json:"edge_id"`
	Config                *control.RemoteConfig `json:"config"`
	DesiredConfig         *control.RemoteConfig `json:"desired_config,omitempty"`
	AppliedConfigRev      int64                 `json:"applied_config_rev"`
	PendingConfigRev      int64                 `json:"pending_config_rev"`
	LastRemoteConfigError string                `json:"last_remote_config_error"`
}

// GetConfig returns the edge's last reported sanitized config and sync state.
func (r *EdgeRegistry) GetConfig(id string) (EdgeConfigView, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e := r.edges[id]
	if e == nil {
		return EdgeConfigView{}, false
	}
	v := EdgeConfigView{
		EdgeID:                id,
		AppliedConfigRev:      e.appliedConfigRev,
		PendingConfigRev:      e.pendingConfigRev,
		LastRemoteConfigError: e.lastRemoteConfigErr,
	}
	if e.hb.DeviceConfig != nil {
		san := sanitizeRemoteConfig(*e.hb.DeviceConfig)
		v.Config = &san
	}
	if e.desiredConfig != nil && e.desiredConfig.ConfigRev > e.appliedConfigRev {
		san := sanitizeRemoteConfig(*e.desiredConfig)
		v.DesiredConfig = &san
	}
	return v, true
}

// PutConfig validates and queues a desired full remote config for an edge.
func (r *EdgeRegistry) PutConfig(id string, rc control.RemoteConfig) (int64, control.RemoteConfig, error) {
	if err := validateRemoteConfig(&rc); err != nil {
		return 0, control.RemoteConfig{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.edges[id]
	if e == nil {
		return 0, control.RemoteConfig{}, fmt.Errorf("unknown edge %q", id)
	}
	if rc.ID == "" {
		rc.ID = id
	}
	if rc.Relay.Host == "" && e.hb.DeviceConfig != nil {
		rc.Relay.Host = e.hb.DeviceConfig.Relay.Host
	}
	if rc.Relay.SRTPort == 0 && e.hb.DeviceConfig != nil {
		rc.Relay.SRTPort = e.hb.DeviceConfig.Relay.SRTPort
	}
	if rc.Relay.API == "" && e.hb.DeviceConfig != nil {
		rc.Relay.API = e.hb.DeviceConfig.Relay.API
	}
	nextRev := e.pendingConfigRev
	if e.appliedConfigRev > nextRev {
		nextRev = e.appliedConfigRev
	}
	nextRev++
	rc.ConfigRev = nextRev
	cp := rc
	e.desiredConfig = &cp
	e.pendingConfigRev = nextRev
	e.lastRemoteConfigErr = ""
	_ = r.store.SaveEdgeRemoteConfig(id, cp)
	return nextRev, sanitizeRemoteConfig(cp), nil
}

// QueueReconnect queues a reconnect command (for one channel or all) to be delivered on the next heartbeat.
func (r *EdgeRegistry) QueueReconnect(id, channelID string) (control.EdgeCommand, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.edges[id]
	if e == nil {
		return control.EdgeCommand{}, fmt.Errorf("unknown edge %q", id)
	}
	var b [6]byte
	_, _ = rand.Read(b[:])
	cmd := control.EdgeCommand{
		ID:        "cmd-" + hex.EncodeToString(b[:]),
		Type:      "reconnect",
		ChannelID: strings.TrimSpace(channelID),
	}
	if len(e.commands) >= 50 {
		e.commands = e.commands[1:]
	}
	e.commands = append(e.commands, cmd)
	return cmd, nil
}

// Logs returns the in-memory ring buffer of logs received from an edge.
func (r *EdgeRegistry) Logs(id string, limit int, sinceSeq uint64, channel string) ([]control.LogEntry, uint64, bool) {
	if limit <= 0 {
		limit = 100
	}
	if limit > EdgeLogCapacity {
		limit = EdgeLogCapacity
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	e := r.edges[id]
	if e == nil {
		return nil, 0, false
	}
	matched := make([]control.LogEntry, 0, min(limit, len(e.logs)))
	for _, entry := range e.logs {
		if entry.Seq <= sinceSeq {
			continue
		}
		if channel != "" && entry.Channel != channel {
			continue
		}
		matched = append(matched, entry)
	}
	if len(matched) > limit {
		if sinceSeq == 0 {
			matched = matched[len(matched)-limit:]
		} else {
			matched = matched[:limit]
		}
	}
	out := make([]control.LogEntry, len(matched))
	copy(out, matched)
	return out, e.ackLogSeq, true
}

// EdgeView is the JSON view of an edge returned by GET /api/edges, GET /api/edges/{id}, and /api/ws.
type EdgeView struct {
	control.Heartbeat
	LastSeen         int64              `json:"last_seen"`
	LastSeenAt       string             `json:"last_seen_at"`
	AgeS             float64            `json:"age_s"`
	Online           bool               `json:"online"`
	Remote           string             `json:"remote"`
	Desired          control.EdgeConfig `json:"desired"`
	Pending          bool               `json:"pending"`
	PendingConfigRev int64              `json:"pending_config_rev"`
	AppliedConfigRev int64              `json:"applied_config_rev"`
}

func makeEdgeView(e *edgeEntry, now time.Time) EdgeView {
	age := now.Sub(e.lastSeen)
	hb := e.hb
	hb.Logs = nil // never bloat /api/edges or /api/ws with raw log batches
	if hb.Channels == nil {
		hb.Channels = []control.ChannelTelemetry{}
	}
	pending := e.desired.Version > e.hb.Config.Version || e.pendingConfigRev > e.appliedConfigRev
	return EdgeView{
		Heartbeat:        hb,
		LastSeen:         e.lastSeen.UnixMilli(),
		LastSeenAt:       e.lastSeen.UTC().Format(time.RFC3339),
		AgeS:             float64(age.Milliseconds()) / 1000,
		Online:           age < OnlineWindow,
		Remote:           e.remote,
		Desired:          e.desired,
		Pending:          pending,
		PendingConfigRev: e.pendingConfigRev,
		AppliedConfigRev: e.appliedConfigRev,
	}
}

// Get returns one edge view by id.
func (r *EdgeRegistry) Get(id string, now time.Time) (EdgeView, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e := r.edges[id]
	if e == nil {
		return EdgeView{}, false
	}
	return makeEdgeView(e, now), true
}

// List returns all edges sorted by id.
func (r *EdgeRegistry) List(now time.Time) []EdgeView {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]EdgeView, 0, len(r.edges))
	for _, e := range r.edges {
		out = append(out, makeEdgeView(e, now))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// ForStream returns ids of online edges attached to a stream (checking both legacy Stream and multi-stream Channels).
func (r *EdgeRegistry) ForStream(name string) []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ids := []string{}
	for id, e := range r.edges {
		if time.Since(e.lastSeen) >= OnlineWindow {
			continue
		}
		matched := e.hb.Stream == name
		if !matched {
			for _, ch := range e.hb.Channels {
				if ch.Enabled && ch.Stream == name {
					matched = true
					break
				}
			}
		}
		if matched {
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
		if time.Since(e.lastSeen) >= OnlineWindow {
			continue
		}
		if e.hb.Stream == stream && e.hb.Role == role && e.hb.SRT.WANLinks > n {
			n = e.hb.SRT.WANLinks
		}
		for _, ch := range e.hb.Channels {
			if ch.Enabled && ch.Stream == stream && ch.Role == role && ch.SRT.WANLinks > n {
				n = ch.SRT.WANLinks
			}
		}
	}
	return n
}
