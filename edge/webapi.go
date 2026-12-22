package main

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/surgepointprod/srt-relay/internal/control"
	"github.com/surgepointprod/srt-relay/internal/optimizer"
	"github.com/surgepointprod/srt-relay/internal/srt"
)

//go:embed web
var builtinWeb embed.FS

// ---- views ----

// ConfigView is the config as returned to the browser: secrets are blanked and
// replaced by has_passphrase / has_token (both top-level and per-channel).
type ConfigView struct {
	*Config
	HasPassphrase bool `json:"has_passphrase"`
	HasToken      bool `json:"has_token"`
	Exists        bool `json:"exists"`
}

func secretSet(v string) bool { return v != "" && !isPlaceholder(v) }

func (s *Supervisor) configView() ConfigView {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := cloneConfig(s.cfg)
	hasTok := secretSet(c.Relay.Token)
	chs := c.EffectiveChannels()
	sanChs := make([]ChannelConfig, 0, len(chs))
	for _, ch := range chs {
		ch.HasPassphrase = secretSet(ch.Passphrase)
		ch.Passphrase = ""
		ch.Enabled = boolPtr(ch.IsEnabled())
		sanChs = append(sanChs, ch)
	}
	hasPass := secretSet(c.Passphrase)
	if len(sanChs) == 1 {
		hasPass = sanChs[0].HasPassphrase
		c.Role = sanChs[0].Role
		c.Stream = sanChs[0].Stream
		c.SRT.Profile = sanChs[0].Profile
		c.SRT.LatencyMs = sanChs[0].LatencyMs
		c.Input = sanChs[0].Input
		c.Output = sanChs[0].Output
		c.ABR = sanChs[0].ABR
	}
	c.Passphrase = ""
	c.Relay.Token = ""
	c.Relay.HasToken = hasTok
	c.Channels = sanChs
	return ConfigView{
		Config:        c,
		HasPassphrase: hasPass,
		HasToken:      hasTok,
		Exists:        s.cfgExists && s.cfg != nil,
	}
}

// SRTLive is the latest live SRT stats of a running channel worker.
type SRTLive struct {
	Connected     bool    `json:"connected"`
	State         string  `json:"state"`
	RTTMs         float64 `json:"rtt_ms"`
	BitrateKbps   float64 `json:"bitrate_kbps"`
	LossPct       float64 `json:"loss_pct"`
	RetransPkts   int     `json:"retrans_pkts"`
	LostPkts      int     `json:"lost_pkts"`
	DropPkts      int     `json:"drop_pkts"`
	BufferMs      int     `json:"buffer_ms"`
	LatencyMs     int     `json:"latency_ms"`
	ActiveMembers int     `json:"active_members"`
	WANLinks      int     `json:"wan_links"`
	Reconnects    int     `json:"reconnects"`
	LastError     string  `json:"last_error"`
}

// ChannelStatus is the per-channel live status in GET /api/status.
type ChannelStatus struct {
	ID            string       `json:"id"`
	Name          string       `json:"name,omitempty"`
	Enabled       bool         `json:"enabled"`
	Role          string       `json:"role"`
	Stream        string       `json:"stream"`
	Profile       string       `json:"profile"`
	LatencyMs     int          `json:"latency_ms"`
	State         string       `json:"state"` // disabled | connecting | connected | error
	LastError     string       `json:"last_error"`
	InputMode     string       `json:"input_mode,omitempty"`
	OutputMode    string       `json:"output_mode,omitempty"`
	OutputURL     string       `json:"output_url"`
	WorkerRunning bool         `json:"worker_running"`
	WorkerStarts  int          `json:"worker_starts"`
	SRT           SRTLive      `json:"srt"`
	Color         *ColorStatus `json:"color,omitempty"`
}

// StatusView is GET /api/status.
type StatusView struct {
	State                 string          `json:"state"` // unconfigured | connecting | connected | degraded | error
	LastError             string          `json:"last_error"`
	UptimeS               int             `json:"uptime_s"`
	ConfigPath            string          `json:"config_path"`
	ID                    string          `json:"id"`
	Name                  string          `json:"name"`
	Role                  string          `json:"role"`
	Stream                string          `json:"stream"`
	RelayHost             string          `json:"relay_host"`
	RelayPort             int             `json:"relay_port"`
	RelayAPI              string          `json:"relay_api"`
	OutputMode            string          `json:"output_mode,omitempty"`
	OutputURL             string          `json:"output_url"`
	SRT                   SRTLive         `json:"srt"`
	RelayHeartbeatOK      bool            `json:"relay_heartbeat_ok"`
	LastHeartbeatAt       string          `json:"last_heartbeat_at"`
	ConfigRev             int64           `json:"config_rev"`
	LastRemoteConfigError string          `json:"last_remote_config_error"`
	WorkerRunning         bool            `json:"worker_running"`
	WorkerStarts          int             `json:"worker_starts"`
	Version               string          `json:"version"`
	SRTVersion            string          `json:"srt_version"`
	Channels              []ChannelStatus `json:"channels"`
	Color                 ColorCaps       `json:"color"`
}

func localIP() string {
	c, err := net.Dial("udp", "192.0.2.1:9") // no packet is sent
	if err == nil {
		defer c.Close()
		if a, ok := c.LocalAddr().(*net.UDPAddr); ok && !a.IP.IsUnspecified() {
			return a.IP.String()
		}
	}
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() && n.IP.To4() != nil {
				return n.IP.String()
			}
		}
	}
	return "127.0.0.1"
}

func hostPortURL(scheme, addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return scheme + "://" + addr
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = localIP()
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}

// outputURL describes where a receiver's local output can be picked up.
func outputURL(c *Config) string {
	if c.Role != "receiver" {
		return ""
	}
	switch c.Output.Mode {
	case "srt":
		if c.Output.SRTListen == "" {
			return ""
		}
		return hostPortURL("srt", c.Output.SRTListen)
	case "decklink":
		return "decklink: " + c.Output.DeckLink
	default:
		if c.Output.UDP == "" {
			return ""
		}
		return "udp://" + c.Output.UDP
	}
}

func (s *Supervisor) status() StatusView {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := StatusView{
		ConfigPath:            s.cfgPath,
		UptimeS:               int(time.Since(s.started).Seconds()),
		Version:               Version,
		SRTVersion:            srt.Version,
		WorkerStarts:          s.gen,
		RelayHeartbeatOK:      s.hbOK,
		LastRemoteConfigError: s.lastRemoteConfigErr,
		Channels:              []ChannelStatus{},
	}
	if !s.hbAt.IsZero() {
		st.LastHeartbeatAt = s.hbAt.UTC().Format(time.RFC3339)
	}
	c := cloneConfig(s.cfg)
	c.DeviceDefaults()
	host, _ := os.Hostname()
	st.ID, st.Name = c.ID, c.Name
	if s.cfg == nil {
		st.ID, st.Name = host, host
	}
	if isPlaceholder(st.ID) {
		st.ID = host
	}
	st.ConfigRev = c.ConfigRev
	st.RelayHost, st.RelayPort, st.RelayAPI = c.Relay.Host, c.Relay.SRTPort, c.Relay.API
	st.SRT = SRTLive{State: "disconnected", WANLinks: 1}

	chs := c.EffectiveChannels()
	connectedN, connectingN, errorN, enabledN := 0, 0, 0, 0
	firstErr := ""

	for _, ch := range chs {
		rc := c.ChannelRuntimeConfig(ch)
		if s.wanIfaces != "" {
			rc.WAN.Links = ParseWANIfaces(s.wanIfaces)
		}
		if s.wanMode != "" {
			rc.WAN.Mode = s.wanMode
		}
		cs := ChannelStatus{
			ID:           ch.ID,
			Name:         ch.Name,
			Enabled:      ch.IsEnabled(),
			Role:         rc.Role,
			Stream:       rc.Stream,
			Profile:      rc.SRT.Profile,
			LatencyMs:    rc.SRT.LatencyMs,
			WorkerStarts: s.channelStarts[ch.ID],
			SRT:          SRTLive{State: "disconnected", WANLinks: 1},
		}
		if rc.Role == "sender" {
			cs.InputMode = rc.Input.Mode
		} else {
			cs.OutputMode = rc.Output.Mode
			cs.OutputURL = outputURL(rc)
		}
		if !ch.IsEnabled() {
			cs.State = "disabled"
			st.Channels = append(st.Channels, cs)
			continue
		}
		enabledN++
		if s.cfgProblem != "" {
			cs.State = "error"
			if s.unconfig {
				cs.State = "unconfigured"
			}
			cs.LastError = s.cfgProblem
			errorN++
			if firstErr == "" {
				firstErr = cs.LastError
			}
			st.Channels = append(st.Channels, cs)
			continue
		}
		w := s.workers[ch.ID]
		if w == nil || w.runErr != "" {
			cs.State = "error"
			if w != nil && w.runErr != "" {
				cs.LastError = w.runErr
			} else {
				cs.LastError = "worker is not running"
			}
			errorN++
			if firstErr == "" {
				firstErr = cs.LastError
			}
			st.Channels = append(st.Channels, cs)
			continue
		}
		cs.WorkerRunning = true
		ts := w.agent.tr.Status()
		cs.SRT = liveStats(ts)
		if cs.SRT.LatencyMs > 0 {
			cs.LatencyMs = cs.SRT.LatencyMs
		}
		switch {
		case ts.Connected:
			cs.State = "connected"
			connectedN++
		case ts.LastError != "":
			cs.State = "error"
			cs.LastError = ts.LastError
			errorN++
			if firstErr == "" {
				firstErr = ts.LastError
			}
		default:
			cs.State = "connecting"
			connectingN++
		}
		if rc.Role == "receiver" {
			cc := colorOf(ch)
			cst := ColorStatus{Encoder: cc.Encoder, BitrateKbps: cc.BitrateKbps, Enabled: cc.Enabled, Bypass: cc.Bypass, LUT: cc.LUT}
			if w := s.workers[ch.ID]; w != nil && w.agent != nil {
				w.agent.colorMu.Lock()
				g := w.agent.grade
				w.agent.colorMu.Unlock()
				if g != nil {
					cst = g.ColorStatus()
				}
			}
			cs.Color = &cst
		}
		st.Channels = append(st.Channels, cs)
	}
	st.Color = colorCaps(c.FFmpeg)

	// Populate legacy top-level fields from primary channel when present.
	if len(st.Channels) > 0 {
		p := st.Channels[0]
		st.Role = p.Role
		st.Stream = p.Stream
		st.OutputMode = p.OutputMode
		st.OutputURL = p.OutputURL
		st.SRT = p.SRT
		st.WorkerRunning = p.WorkerRunning
	} else {
		st.Role = c.Role
		if st.Role == "" {
			st.Role = "receiver"
		}
	}

	// Compute overall device state.
	switch {
	case s.cfgProblem != "":
		st.State = "error"
		if s.unconfig {
			st.State = "unconfigured"
		}
		st.LastError = s.cfgProblem
	case enabledN == 0:
		st.State = "unconfigured"
		st.LastError = "no enabled channels"
	case connectedN == enabledN:
		st.State = "connected"
		if c.Relay.API != "" && !s.hbOK && s.hbErr != "" {
			st.LastError = "relay heartbeat: " + s.hbErr
		}
	case connectedN > 0:
		st.State = "degraded"
		st.LastError = firstErr
	case errorN > 0 && connectingN == 0:
		st.State = "error"
		st.LastError = firstErr
	default:
		st.State = "connecting"
		if firstErr != "" {
			st.LastError = firstErr
		}
	}
	return st
}

func liveStats(ts control.SRTStatus) SRTLive {
	l := SRTLive{Connected: ts.Connected, State: ts.State, LatencyMs: ts.LatencyMs, WANLinks: ts.WANLinks,
		Reconnects: ts.Reconnects, LastError: ts.LastError}
	if ts.Connected {
		l.ActiveMembers = 1
	}
	if len(ts.Members) > 0 {
		l.ActiveMembers = 0
		for _, m := range ts.Members {
			if m.State == "running" || m.State == "idle" {
				l.ActiveMembers++
			}
		}
	}
	if sm := ts.Sample; sm != nil {
		l.RTTMs = sm.RTTMs
		l.BitrateKbps = float64(int(sm.BitrateMbps*10000)) / 10
		l.LossPct = sm.LossPct
		l.RetransPkts = sm.RetransPkts
		l.LostPkts = sm.LostPkts
		l.DropPkts = sm.DropPkts
		l.BufferMs = sm.BufferMs
		if sm.LatencyMs > 0 {
			l.LatencyMs = sm.LatencyMs
		}
	}
	return l
}

// ---- validation & candidate merging ----

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

var idRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$`)

func validHostPort(s string) bool {
	h, p, err := net.SplitHostPort(s)
	if err != nil || h == "" && !strings.HasPrefix(s, ":") {
		return false
	}
	n, err := strconv.Atoi(p)
	return err == nil && n > 0 && n < 65536
}

func validHost(h string) bool {
	if h == "" || len(h) > 253 || strings.ContainsAny(h, " /\\@?#") || strings.Contains(h, "://") {
		return false
	}
	if net.ParseIP(h) != nil {
		return true
	}
	for _, l := range strings.Split(strings.TrimSuffix(h, "."), ".") {
		if l == "" || len(l) > 63 {
			return false
		}
		for _, r := range l {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
				return false
			}
		}
	}
	return true
}

// candidate decodes a submitted config on top of the saved one (omitted fields keep
// their saved values) and keeps saved secrets when the submitted ones are blank.
// Supports both multi-stream ("channels": [...]) and legacy single-stream payloads.
func (s *Supervisor) candidate(body []byte) (*Config, error) {
	s.mu.Lock()
	cur := cloneConfig(s.cfg)
	s.mu.Unlock()
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return cur, nil
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(body, &probe); err != nil {
		return nil, fmt.Errorf("invalid JSON: %v", err)
	}
	if probe == nil {
		return nil, errors.New("body must be a JSON object")
	}

	_, hasChannelsKey := probe["channels"]
	merged := cloneConfig(cur)

	if hasChannelsKey {
		// Multi-stream submit: replace Channels list and clear legacy top-level stream fields.
		merged.Channels = nil
		dec := json.NewDecoder(bytes.NewReader(body))
		if err := dec.Decode(merged); err != nil {
			return nil, fmt.Errorf("invalid config: %v", err)
		}
		merged.Stream = ""
		merged.Passphrase = ""
		merged.Role = ""
		merged.Channels = EnsureChannelIDs(merged.Channels)

		// Preserve per-channel passphrases when blank.
		curChs := cur.EffectiveChannels()
		curPassByID := map[string]string{}
		for _, ch := range curChs {
			if secretSet(ch.Passphrase) {
				curPassByID[ch.ID] = ch.Passphrase
			}
		}
		for i := range merged.Channels {
			merged.Channels[i].HasPassphrase = false
			merged.Channels[i].Stream = strings.TrimSpace(merged.Channels[i].Stream)
			if merged.Channels[i].Role == "" {
				merged.Channels[i].Role = "receiver"
			}
			if merged.Channels[i].Enabled == nil {
				merged.Channels[i].Enabled = boolPtr(true)
			}
			if strings.TrimSpace(merged.Channels[i].Passphrase) == "" {
				if p, ok := curPassByID[merged.Channels[i].ID]; ok {
					merged.Channels[i].Passphrase = p
				} else if len(merged.Channels) == 1 && len(curChs) == 1 && secretSet(curChs[0].Passphrase) {
					merged.Channels[i].Passphrase = curChs[0].Passphrase
				}
			}
		}
	} else {
		// Legacy single-stream submit (or partial device update).
		dec := json.NewDecoder(bytes.NewReader(body))
		if err := dec.Decode(merged); err != nil {
			return nil, fmt.Errorf("invalid config: %v", err)
		}
		// Convenience shorthand: top-level "profile" sets srt.profile.
		if rawProf, ok := probe["profile"]; ok {
			var prof string
			if json.Unmarshal(rawProf, &prof) == nil && prof != "" {
				merged.SRT.Profile = prof
				if len(merged.Channels) == 1 {
					merged.Channels[0].Profile = prof
					merged.Channels[0].LatencyMs = 0
				}
			}
		}
		if strings.TrimSpace(merged.Passphrase) == "" {
			merged.Passphrase = cur.Passphrase
			if isPlaceholder(merged.Passphrase) {
				merged.Passphrase = ""
			}
		}
		// If current config already uses channels (and user sent top-level legacy fields like stream/role/output),
		// reflect them onto channel 0 when there is 1 channel.
		if len(merged.Channels) == 1 && (probe["stream"] != nil || probe["role"] != nil || probe["output"] != nil || probe["input"] != nil || probe["passphrase"] != nil || probe["srt"] != nil) {
			if probe["stream"] != nil {
				merged.Channels[0].Stream = strings.TrimSpace(merged.Stream)
			}
			if probe["role"] != nil {
				merged.Channels[0].Role = merged.Role
			}
			if probe["output"] != nil {
				merged.Channels[0].Output = merged.Output
			}
			if probe["input"] != nil {
				merged.Channels[0].Input = merged.Input
			}
			if probe["passphrase"] != nil && strings.TrimSpace(merged.Passphrase) != "" {
				merged.Channels[0].Passphrase = merged.Passphrase
			}
			if probe["srt"] != nil {
				merged.Channels[0].Profile = merged.SRT.Profile
				merged.Channels[0].LatencyMs = merged.SRT.LatencyMs
			}
			merged.Stream, merged.Passphrase, merged.Role = "", "", ""
		}
	}

	preserveChannelColors(cur, merged, body)
	if strings.TrimSpace(merged.Relay.Token) == "" {
		merged.Relay.Token = cur.Relay.Token
	}
	merged.Relay.HasToken = false
	merged.Relay.Host = strings.TrimSpace(merged.Relay.Host)
	merged.Relay.API = strings.TrimSpace(merged.Relay.API)
	merged.Stream = strings.TrimSpace(merged.Stream)
	return merged, nil
}

func normalizeListenPort(addr string) string {
	_, p, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	return p
}

// validateDeviceAndChannels checks device-level fields and every channel.
// When allowEmptyChannels is true (e.g. remote config clearing channels), 0 channels is permitted.
func validateDeviceAndChannels(c *Config, allowEmptyChannels bool) error {
	if c.ID != "" && !idRe.MatchString(c.ID) {
		return errors.New("id may only contain letters, digits, '.', '_' and '-' (max 63, must start with a letter or digit)")
	}
	if strings.TrimSpace(c.Relay.Host) == "" {
		if !allowEmptyChannels || len(c.EffectiveChannels()) > 0 {
			return errors.New("relay.host is required")
		}
	} else {
		if isPlaceholder(c.Relay.Host) {
			return fmt.Errorf("relay.host still has a placeholder value (%s)", c.Relay.Host)
		}
		if !validHost(strings.TrimSpace(c.Relay.Host)) {
			return fmt.Errorf("relay.host %q is not a valid IP address or hostname (no http://, no port)", c.Relay.Host)
		}
	}
	if c.Relay.SRTPort != 0 && (c.Relay.SRTPort < 1 || c.Relay.SRTPort > 65535) {
		return fmt.Errorf("relay.srt_port %d is out of range (1-65535)", c.Relay.SRTPort)
	}
	if c.Relay.API != "" {
		if isPlaceholder(c.Relay.API) {
			return fmt.Errorf("relay.api still has a placeholder value (%s)", c.Relay.API)
		}
		u, err := url.Parse(c.Relay.API)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("relay.api %q must be an http:// or https:// URL, e.g. http://3.20.52.16", c.Relay.API)
		}
	}
	if isPlaceholder(c.Relay.Token) {
		return errors.New("relay.token still has a placeholder value; enter the relay edge token")
	}

	// Check raw c.Channels for duplicate IDs before EnsureChannelIDs masks them.
	if len(c.Channels) > 0 {
		seenIDs := map[string]bool{}
		for _, ch := range c.Channels {
			if ch.ID != "" {
				if !idRe.MatchString(ch.ID) {
					return fmt.Errorf("channel id %q may only contain letters, digits, '.', '_' and '-' (max 63)", ch.ID)
				}
				if seenIDs[ch.ID] {
					return fmt.Errorf("duplicate channel id %q", ch.ID)
				}
				seenIDs[ch.ID] = true
			}
		}
	}

	chs := c.EffectiveChannels()
	if len(chs) == 0 {
		if allowEmptyChannels {
			return nil
		}
		return errors.New("at least one channel (or stream) is required")
	}

	seenSRTListen := map[string]string{}
	seenLANListen := map[string]string{}
	for _, ch := range chs {
		if err := validateChannel(c, ch); err != nil {
			if len(chs) > 1 {
				return fmt.Errorf("channel %q: %w", ch.ID, err)
			}
			return err
		}
		if ch.IsEnabled() {
			if ch.Role == "receiver" && ch.Output.Mode == "srt" && ch.Output.SRTListen != "" {
				portKey := normalizeListenPort(ch.Output.SRTListen)
				if other, dup := seenSRTListen[portKey]; dup {
					return fmt.Errorf("duplicate output.srt_listen port %s between channels %q and %q", portKey, other, ch.ID)
				}
				seenSRTListen[portKey] = ch.ID
			}
			if ch.Role == "sender" && ch.Input.Mode == "lan" && ch.Input.LAN.Listen != "" {
				if other, dup := seenLANListen[ch.Input.LAN.Listen]; dup {
					return fmt.Errorf("duplicate input.lan.listen %s between channels %q and %q", ch.Input.LAN.Listen, other, ch.ID)
				}
				seenLANListen[ch.Input.LAN.Listen] = ch.ID
			}
		}
	}
	return nil
}

func validateChannel(deviceCfg *Config, ch ChannelConfig) error {
	if ch.Color != nil {
		if err := validateColor(colorOf(ch), ""); err != nil {
			return fmt.Errorf("color: %w", err)
		}
	}
	if ch.ID != "" && !idRe.MatchString(ch.ID) {
		return fmt.Errorf("channel id %q is invalid", ch.ID)
	}
	if ch.Role != "receiver" && ch.Role != "sender" {
		return fmt.Errorf("role must be \"receiver\" or \"sender\" (got %q)", ch.Role)
	}
	if strings.TrimSpace(ch.Stream) == "" {
		return errors.New("stream is required")
	}
	if isPlaceholder(ch.Stream) {
		return fmt.Errorf("stream still has a placeholder value (%s)", ch.Stream)
	}
	if strings.ContainsAny(ch.Stream, " /\\?#&") || len(ch.Stream) > 64 {
		return errors.New("stream may only contain letters, digits, '.', '_' and '-' (max 64)")
	}
	if isPlaceholder(ch.Passphrase) {
		return errors.New("passphrase still has a placeholder value; enter the stream passphrase (or leave empty for an unencrypted stream)")
	}
	if ch.Passphrase != "" && (len(ch.Passphrase) < 10 || len(ch.Passphrase) > 79) {
		return fmt.Errorf("passphrase must be 10-79 characters (got %d)", len(ch.Passphrase))
	}
	if ch.Profile != "" && ch.Profile != optimizer.Custom {
		if _, ok := optimizer.Preset(ch.Profile); !ok {
			return fmt.Errorf("unknown profile %q", ch.Profile)
		}
	}
	if ch.LatencyMs != 0 && (ch.LatencyMs < 20 || ch.LatencyMs > 20000) {
		return fmt.Errorf("latency_ms %d must be 20-20000 ms", ch.LatencyMs)
	}
	if ch.Role == "receiver" {
		switch ch.Output.Mode {
		case "", "udp":
			if ch.Output.UDP != "" && !validHostPort(ch.Output.UDP) {
				return fmt.Errorf("output.udp %q must be host:port, e.g. 127.0.0.1:5000", ch.Output.UDP)
			}
		case "srt":
			if ch.Output.SRTListen == "" || !validHostPort(ch.Output.SRTListen) {
				return fmt.Errorf("output.srt_listen %q must be host:port, e.g. 0.0.0.0:7001", ch.Output.SRTListen)
			}
		case "decklink":
			if ch.Output.DeckLink == "" {
				return errors.New("output.decklink (device name) is required for output.mode decklink")
			}
		default:
			return fmt.Errorf("output.mode %q must be udp, srt or decklink", ch.Output.Mode)
		}
	} else {
		switch ch.Input.Mode {
		case "", "zcam":
			if ch.Input.Mode == "zcam" && ch.Input.ZCam.Host == "" {
				return errors.New("input.zcam.host is required for input.mode zcam")
			}
		case "sdi":
		case "lan":
			if l := ch.Input.LAN.Listen; l != "" && !strings.HasPrefix(l, "udp://") && !strings.HasPrefix(l, "srt://") {
				return fmt.Errorf("input.lan.listen %q must start with udp:// or srt://", l)
			}
		default:
			return fmt.Errorf("input.mode %q must be zcam, sdi or lan", ch.Input.Mode)
		}
	}
	rc := deviceCfg.ChannelRuntimeConfig(ch)
	if err := rc.Validate(); err != nil {
		return err
	}
	if _, err := ResolveLinks(rc.WAN.Links); err != nil {
		return err
	}
	return nil
}

// validateCandidate checks a merged config for the web UI.
func validateCandidate(c *Config) error {
	return validateDeviceAndChannels(c, false)
}

func readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	return io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<18))
}

// ---- connectivity test ----

// Check is one step of POST /api/test.
type Check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

func relayAPIBase(c *Config) string {
	if c.Relay.API != "" {
		return strings.TrimRight(c.Relay.API, "/")
	}
	h := c.Relay.Host
	if strings.Contains(h, ":") {
		h = "[" + h + "]"
	}
	return "http://" + h
}

func runTest(ctx context.Context, c *Config) (bool, []Check) {
	var checks []Check
	all := true
	add := func(name string, ok bool, detail string) {
		checks = append(checks, Check{name, ok, detail})
		all = all && ok
	}
	client := &http.Client{Timeout: 5 * time.Second}
	base := relayAPIBase(c)

	// 1. relay HTTP API reachable
	t0 := time.Now()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/health", nil)
	resp, err := client.Do(req)
	if err != nil {
		add("relay_api", false, fmt.Sprintf("cannot reach %s/api/health: %v", base, unwrapURLErr(err)))
	} else {
		var h struct {
			OK         bool   `json:"ok"`
			SRTVersion string `json:"srt_version"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&h)
		resp.Body.Close()
		ms := float64(time.Since(t0).Microseconds()) / 1000
		if resp.StatusCode == 200 && h.OK {
			add("relay_api", true, fmt.Sprintf("%s reachable, libsrt %s, %.1f ms", base, h.SRTVersion, ms))
		} else {
			add("relay_api", false, fmt.Sprintf("%s/api/health answered HTTP %d", base, resp.StatusCode))
		}
	}

	// 2. edge token
	hb, _ := json.Marshal(map[string]string{})
	req, _ = http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/edge/heartbeat", bytes.NewReader(hb))
	req.Header.Set("Content-Type", "application/json")
	if c.Relay.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Relay.Token)
	}
	resp, err = client.Do(req)
	if err != nil {
		add("edge_token", false, fmt.Sprintf("cannot reach %s: %v", base, unwrapURLErr(err)))
	} else {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		resp.Body.Close()
		switch {
		case resp.StatusCode == 401 || resp.StatusCode == 403:
			if c.Relay.Token == "" {
				add("edge_token", false, "relay requires an edge token but none is set")
			} else {
				add("edge_token", false, "relay rejected the edge token (HTTP 401)")
			}
		case resp.StatusCode == 400 || resp.StatusCode == 200:
			add("edge_token", true, "edge token accepted by the relay")
		case resp.StatusCode == 404:
			add("edge_token", false, "relay has no /api/edge/heartbeat endpoint (HTTP 404); is relay.api the relay?")
		default:
			add("edge_token", false, fmt.Sprintf("unexpected HTTP %d from %s/api/edge/heartbeat", resp.StatusCode, base))
		}
	}

	// 3. relay SRT address resolves
	port := c.Relay.SRTPort
	if port == 0 {
		port = 9000
	}
	target := net.JoinHostPort(c.Relay.Host, strconv.Itoa(port))
	if c.Relay.Host == "" {
		add("relay_srt_address", false, "relay.host is not set")
	} else {
		rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		ips, err := net.DefaultResolver.LookupIPAddr(rctx, c.Relay.Host)
		cancel()
		if err != nil || len(ips) == 0 {
			add("relay_srt_address", false, fmt.Sprintf("cannot resolve %s: %v", c.Relay.Host, err))
		} else {
			var list []string
			for _, ip := range ips {
				list = append(list, ip.IP.String())
			}
			add("relay_srt_address", true, fmt.Sprintf("%s resolves to %s (SRT is UDP; reachability shows in the connection status)", target, strings.Join(list, ", ")))
		}
	}
	return all, checks
}

func unwrapURLErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// ---- server ----

type webServer struct {
	s      *Supervisor
	webDir string
}

func resolveWebDir(dir string) string {
	cands := []string{dir}
	if dir == "" {
		cands = []string{"/opt/srt-relay/edge/web", "edge/web"}
		if exe, err := os.Executable(); err == nil {
			cands = append(cands, path.Join(path.Dir(exe), "edge", "web"))
		}
	}
	for _, d := range cands {
		if d == "" {
			continue
		}
		if fi, err := os.Stat(path.Join(d, "index.html")); err == nil && !fi.IsDir() {
			return d
		}
	}
	return ""
}

func (ws *webServer) routes() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"ok": true, "srt_version": srt.Version, "version": Version})
	})
	m.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, ws.s.status())
	})
	m.HandleFunc("GET /api/config", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, ws.configView())
	})
	m.HandleFunc("PUT /api/config", ws.putConfig)
	m.HandleFunc("POST /api/config", ws.putConfig)
	m.HandleFunc("POST /api/channels", ws.createChannel)
	m.HandleFunc("PUT /api/channels/{id}", ws.updateChannel)
	m.HandleFunc("DELETE /api/channels/{id}", ws.deleteChannel)
	m.HandleFunc("POST /api/channels/{id}/reconnect", ws.reconnectChannel)
	m.HandleFunc("POST /api/test", ws.postTest)
	m.HandleFunc("POST /api/reconnect", ws.postReconnect)
	m.HandleFunc("GET /api/logs", ws.getLogs)
	m.HandleFunc("GET /api/luts", ws.listLUTsHandler)
	m.HandleFunc("POST /api/luts", ws.uploadLUT)
	m.HandleFunc("DELETE /api/luts/{name}", ws.deleteLUT)
	m.HandleFunc("GET /api/color/caps", ws.colorCapsHandler)
	m.HandleFunc("GET /api/channels/{id}/color", ws.channelColor)
	m.HandleFunc("PUT /api/channels/{id}/color", ws.channelColor)
	m.HandleFunc("GET /api/channels/{id}/preview.jpg", ws.channelPreview)
	m.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, 404, "unknown endpoint")
	})
	m.HandleFunc("/", ws.static)
	return m
}

// configView adds defaults for an empty config so the form has sensible values.
func (ws *webServer) configView() ConfigView {
	v := ws.s.configView()
	if v.Role == "" {
		v.Role = "receiver"
	}
	if v.Relay.SRTPort == 0 {
		v.Relay.SRTPort = 9000
	}
	return v
}

func (ws *webServer) putConfig(w http.ResponseWriter, r *http.Request) {
	body, err := readBody(w, r)
	if err != nil {
		writeErr(w, 400, "cannot read body: "+err.Error())
		return
	}
	if len(bytes.TrimSpace(body)) == 0 {
		writeErr(w, 400, "empty body: send the config JSON")
		return
	}
	c, err := ws.s.candidate(body)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if len(c.Channels) == 0 && c.Role == "" {
		c.Role = "receiver"
	}
	if err := validateCandidate(c); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := ws.s.save(c); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	emitLog(ws.s.logs, "info", "", "config saved locally (%d channel(s))", len(c.EffectiveChannels()))
	writeJSON(w, 200, map[string]any{"ok": true, "config": ws.configView(), "status": ws.s.status()})
}

func (ws *webServer) createChannel(w http.ResponseWriter, r *http.Request) {
	body, err := readBody(w, r)
	if err != nil {
		writeErr(w, 400, "cannot read body: "+err.Error())
		return
	}
	var ch ChannelConfig
	if err := json.Unmarshal(body, &ch); err != nil {
		writeErr(w, 400, "invalid JSON: "+err.Error())
		return
	}
	ch.ID = strings.TrimSpace(ch.ID)
	ch.Stream = strings.TrimSpace(ch.Stream)
	if ch.Role == "" {
		ch.Role = "receiver"
	}
	if ch.Enabled == nil {
		ch.Enabled = boolPtr(true)
	}
	ch.HasPassphrase = false

	ws.s.mu.Lock()
	cur := cloneConfig(ws.s.cfg)
	ws.s.mu.Unlock()

	chs := cur.EffectiveChannels()
	if ch.ID != "" {
		for _, existing := range chs {
			if existing.ID == ch.ID {
				writeErr(w, 409, fmt.Sprintf("channel %q already exists", ch.ID))
				return
			}
		}
	}
	chs = EnsureChannelIDs(append(chs, ch))
	added := chs[len(chs)-1]

	next := cloneConfig(cur)
	next.Channels = chs
	next.Stream, next.Passphrase, next.Role = "", "", ""
	if err := validateDeviceAndChannels(next, false); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := ws.s.save(next); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	emitLog(ws.s.logs, "info", added.ID, "channel %q added (stream %q)", added.ID, added.Stream)
	added.HasPassphrase = secretSet(added.Passphrase)
	added.Passphrase = ""
	writeJSON(w, 201, map[string]any{"ok": true, "channel": added, "config": ws.configView(), "status": ws.s.status()})
}

func (ws *webServer) updateChannel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	body, err := readBody(w, r)
	if err != nil {
		writeErr(w, 400, "cannot read body: "+err.Error())
		return
	}
	ws.s.mu.Lock()
	cur := cloneConfig(ws.s.cfg)
	ws.s.mu.Unlock()

	chs := cur.EffectiveChannels()
	idx := -1
	for i, ch := range chs {
		if ch.ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		writeErr(w, 404, fmt.Sprintf("unknown channel %q", id))
		return
	}

	existing := chs[idx]
	updated := existing
	updated.Passphrase = ""
	if err := json.Unmarshal(body, &updated); err != nil {
		writeErr(w, 400, "invalid JSON: "+err.Error())
		return
	}
	updated.ID = id
	updated.Stream = strings.TrimSpace(updated.Stream)
	updated.HasPassphrase = false
	if strings.TrimSpace(updated.Passphrase) == "" {
		updated.Passphrase = existing.Passphrase
	}
	if updated.Enabled == nil {
		updated.Enabled = existing.Enabled
	}
	if !jsonHasKey(body, "color") {
		updated.Color = existing.Color
	}
	chs[idx] = updated

	next := cloneConfig(cur)
	next.Channels = chs
	next.Stream, next.Passphrase, next.Role = "", "", ""
	if err := validateDeviceAndChannels(next, false); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := ws.s.save(next); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	emitLog(ws.s.logs, "info", id, "channel %q updated (stream %q)", id, updated.Stream)
	san := updated
	san.HasPassphrase = secretSet(san.Passphrase)
	san.Passphrase = ""
	writeJSON(w, 200, map[string]any{"ok": true, "channel": san, "config": ws.configView(), "status": ws.s.status()})
}

func (ws *webServer) deleteChannel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ws.s.mu.Lock()
	cur := cloneConfig(ws.s.cfg)
	ws.s.mu.Unlock()

	chs := cur.EffectiveChannels()
	idx := -1
	for i, ch := range chs {
		if ch.ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		writeErr(w, 404, fmt.Sprintf("unknown channel %q", id))
		return
	}
	chs = append(chs[:idx], chs[idx+1:]...)

	next := cloneConfig(cur)
	next.Channels = chs
	next.Stream, next.Passphrase, next.Role = "", "", ""
	if err := ws.s.save(next); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	emitLog(ws.s.logs, "info", id, "channel %q deleted", id)
	writeJSON(w, 200, map[string]any{"ok": true, "config": ws.configView(), "status": ws.s.status()})
}

func (ws *webServer) reconnectChannel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := ws.s.reconnect(id); err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	st := ws.s.status()
	writeJSON(w, 200, map[string]any{"ok": true, "status": st})
}

func (ws *webServer) postReconnect(w http.ResponseWriter, r *http.Request) {
	body, err := readBody(w, r)
	if err != nil {
		writeErr(w, 400, "cannot read body: "+err.Error())
		return
	}
	var req struct {
		ChannelID string `json:"channel_id"`
	}
	if len(bytes.TrimSpace(body)) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			writeErr(w, 400, "invalid JSON: "+err.Error())
			return
		}
	}
	if err := ws.s.reconnect(strings.TrimSpace(req.ChannelID)); err != nil {
		if req.ChannelID != "" {
			writeErr(w, 404, err.Error())
			return
		}
	}
	st := ws.s.status()
	writeJSON(w, 200, map[string]any{"ok": st.State != "error" && st.State != "unconfigured", "status": st})
}

func (ws *webServer) getLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	sinceSeq, _ := strconv.ParseUint(q.Get("since_seq"), 10, 64)
	channel := strings.TrimSpace(q.Get("channel"))
	entries, latest := ws.s.logs.Query(limit, sinceSeq, channel)
	if entries == nil {
		entries = []control.LogEntry{}
	}
	writeJSON(w, 200, map[string]any{
		"entries":    entries,
		"latest_seq": latest,
	})
}

func (ws *webServer) postTest(w http.ResponseWriter, r *http.Request) {
	body, err := readBody(w, r)
	if err != nil {
		writeErr(w, 400, "cannot read body: "+err.Error())
		return
	}
	c, err := ws.s.candidate(body)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if strings.TrimSpace(c.Relay.Host) == "" || isPlaceholder(c.Relay.Host) {
		writeJSON(w, 200, map[string]any{"ok": false, "checks": []Check{{Name: "relay_api", Detail: "relay.host is not set"}}})
		return
	}
	if c.Relay.API != "" && isPlaceholder(c.Relay.API) {
		c.Relay.API = ""
	}
	ok, checks := runTest(r.Context(), c)
	writeJSON(w, 200, map[string]any{"ok": ok, "checks": checks})
}

func (ws *webServer) static(w http.ResponseWriter, r *http.Request) {
	var fsys fs.FS
	if ws.webDir != "" {
		fsys = os.DirFS(ws.webDir)
	} else {
		fsys, _ = fs.Sub(builtinWeb, "web")
	}
	p := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
	if p != "" && p != "." {
		if f, err := fsys.Open(p); err == nil {
			fi, serr := f.Stat()
			f.Close()
			if serr == nil && !fi.IsDir() {
				http.ServeFileFS(w, r, fsys, p)
				return
			}
		}
		if strings.Contains(path.Base(p), ".") {
			http.NotFound(w, r)
			return
		}
	}
	b, err := fs.ReadFile(fsys, "index.html")
	if err != nil {
		http.Error(w, "web UI not found", 500)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(b)
}

// startWebServer listens on addr and serves the API + UI.
func startWebServer(s *Supervisor, addr, webDir string) (*http.Server, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	ws := &webServer{s: s, webDir: resolveWebDir(webDir)}
	if ws.webDir == "" {
		log.Printf("local web UI: using built-in page (no web directory found)")
	} else {
		log.Printf("local web UI: serving %s", ws.webDir)
	}
	srv := &http.Server{Handler: ws.routes(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Printf("local web UI: %v", err)
		}
	}()
	log.Printf("local setup & status UI listening on http://%s/", ln.Addr())
	return srv, nil
}
