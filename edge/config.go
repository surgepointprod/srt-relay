package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"

	"github.com/surgepointprod/srt-relay/internal/control"
	"github.com/surgepointprod/srt-relay/internal/optimizer"
)

// Type aliases to internal/control so edge and relay share identical config schemas.
type (
	RelayConfig   = control.RelayConfig
	WANLink       = control.WANLink
	WANConfig     = control.WANConfig
	InputConfig   = control.InputConfig
	OutputConfig  = control.OutputConfig
	ABRConfig     = control.ABRConfig
	ChannelConfig = control.ChannelConfig
)

// Config is the edge agent configuration file (JSON).
// Supports both multi-stream ("channels": [...]) and legacy single-stream top-level fields.
type Config struct {
	ConfigRev  int64           `json:"config_rev,omitempty"`
	ID         string          `json:"id"`
	Name       string          `json:"name"`
	Role       string          `json:"role,omitempty"`   // legacy single-stream: sender | receiver
	Stream     string          `json:"stream,omitempty"` // legacy single-stream
	Passphrase string          `json:"passphrase"`       // legacy single-stream
	Relay      RelayConfig     `json:"relay"`
	SRT        SRTConfig       `json:"srt,omitempty"`
	Input      InputConfig     `json:"input,omitempty"`
	Output     OutputConfig    `json:"output,omitempty"`
	ABR        ABRConfig       `json:"abr,omitempty"`
	WAN        WANConfig       `json:"wan,omitempty"`
	FFmpeg     string          `json:"ffmpeg,omitempty"`
	Channels   []ChannelConfig `json:"channels,omitempty"`
}

// SRTConfig holds SRT transport tuning defaults.
type SRTConfig struct {
	Profile    string `json:"profile,omitempty"`
	LatencyMs  int    `json:"latency_ms,omitempty"`
	FEC        string `json:"fec,omitempty"`
	OheadBWPct int    `json:"oheadbw_pct,omitempty"`
	SndBuf     int    `json:"sndbuf,omitempty"`
	RcvBuf     int    `json:"rcvbuf,omitempty"`
	FC         int    `json:"fc,omitempty"`
	PeerIdleMs int    `json:"peer_idle_ms,omitempty"`
}

func boolPtr(v bool) *bool { return &v }

// LoadConfig reads a JSON config.
func LoadConfig(path string) (*Config, error) {
	c := &Config{}
	if path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(b, c); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	return c, nil
}

// DeviceDefaults fills unset device-level defaults without altering channel definitions.
func (c *Config) DeviceDefaults() {
	if c.ID == "" {
		h, _ := os.Hostname()
		c.ID = h
	}
	if c.Name == "" {
		c.Name = c.ID
	}
	if c.Relay.SRTPort == 0 {
		c.Relay.SRTPort = 9000
	}
	if c.Relay.SRTLAPort == 0 {
		c.Relay.SRTLAPort = 5000
	}
	if c.Relay.HeartbeatMs == 0 {
		c.Relay.HeartbeatMs = 1000
	}
	if c.WAN.Mode == "" {
		c.WAN.Mode = "single"
	}
	if c.WAN.SRTLA.Binary == "" {
		c.WAN.SRTLA.Binary = "srtla_send"
	}
	if c.WAN.SRTLA.LocalPort == 0 {
		c.WAN.SRTLA.LocalPort = 6000
	}
	if c.WAN.SRTLA.IPsFile == "" {
		c.WAN.SRTLA.IPsFile = "/run/srt-edge/srtla_ips"
	}
	if c.WAN.MinStableMs == 0 {
		c.WAN.MinStableMs = 60
	}
	if c.FFmpeg == "" {
		c.FFmpeg = "ffmpeg"
	}
}

// Defaults fills unset values for a single-channel runtime config (Ultra-Low Latency profile by default).
func (c *Config) Defaults() {
	c.DeviceDefaults()
	if c.Role == "" {
		c.Role = "sender"
	}
	if c.SRT.Profile == "" {
		c.SRT.Profile = optimizer.DefaultProfile
	}
	p, ok := optimizer.Preset(c.SRT.Profile)
	if c.SRT.LatencyMs == 0 && ok {
		c.SRT.LatencyMs = p.LatencyMs
		if c.SRT.FEC == "" {
			c.SRT.FEC = p.FEC
		}
	}
	if c.SRT.OheadBWPct == 0 {
		c.SRT.OheadBWPct = 25
	}
	if c.SRT.PeerIdleMs == 0 {
		c.SRT.PeerIdleMs = 3000
	}
	if c.ABR.MinKbps == 0 && c.ABR.MaxKbps == 0 && ok {
		c.ABR.MinKbps, c.ABR.MaxKbps = p.ABR.MinKbps, p.ABR.MaxKbps
	}
	if c.Input.Mode == "" {
		c.Input.Mode = "zcam"
	}
	if c.Input.SDI.Codec == "" {
		c.Input.SDI.Codec = "h264"
	}
	if c.Input.SDI.HWAccel == "" {
		c.Input.SDI.HWAccel = "none"
	}
	if c.Input.SDI.GOPSeconds == 0 {
		c.Input.SDI.GOPSeconds = 0.5
	}
	if c.Input.SDI.FPS == 0 {
		c.Input.SDI.FPS = 59.94
	}
	if c.Input.SDI.Device == "" {
		c.Input.SDI.Device = "decklink"
	}
	if c.Input.LAN.Listen == "" {
		c.Input.LAN.Listen = "udp://0.0.0.0:5000"
	}
	if c.Output.Mode == "" {
		c.Output.Mode = "udp"
	}
}

// Validate checks required fields for a single-channel runtime config.
func (c *Config) Validate() error {
	if c.Stream == "" || c.Relay.Host == "" {
		return fmt.Errorf("stream and relay.host are required")
	}
	if c.Role != "sender" && c.Role != "receiver" {
		return fmt.Errorf("role must be sender or receiver")
	}
	switch c.WAN.Mode {
	case "single", "broadcast", "backup", "srtla":
	default:
		return fmt.Errorf("wan.mode must be single, broadcast, backup or srtla")
	}
	if c.WAN.Mode != "single" && len(c.WAN.Links) < 2 {
		return fmt.Errorf("wan.mode %s needs 2+ wan.links", c.WAN.Mode)
	}
	if c.WAN.Mode == "srtla" && c.Role != "sender" {
		return fmt.Errorf("srtla bonding is uplink-only (sender role)")
	}
	return nil
}

// slugifyChannelID turns an arbitrary stream or name into a clean channel ID slug.
func slugifyChannelID(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	prevDash := false
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevDash = false
		case r == '-' || r == '_' || r == '.':
			if b.Len() > 0 && !prevDash {
				b.WriteRune('-')
				prevDash = true
			}
		default:
			if b.Len() > 0 && !prevDash {
				b.WriteRune('-')
				prevDash = true
			}
		}
		if b.Len() >= 48 {
			break
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "ch"
	}
	return out
}

// EnsureChannelIDs fills in blank channel IDs with unique slugs.
func EnsureChannelIDs(channels []ChannelConfig) []ChannelConfig {
	out := make([]ChannelConfig, len(channels))
	used := map[string]bool{}
	for i, ch := range channels {
		out[i] = ch
		if out[i].ID != "" {
			used[out[i].ID] = true
		}
	}
	for i := range out {
		if out[i].ID != "" {
			continue
		}
		base := slugifyChannelID(out[i].Stream)
		if base == "ch" {
			base = fmt.Sprintf("ch-%d", i+1)
		}
		cand := base
		for n := 2; used[cand]; n++ {
			cand = fmt.Sprintf("%s-%d", base, n)
		}
		out[i].ID = cand
		used[cand] = true
	}
	return out
}

// EffectiveChannels returns the configured channels, synthesizing a single channel
// from legacy top-level fields when c.Channels is empty and c.Stream is set.
func (c *Config) EffectiveChannels() []ChannelConfig {
	if c == nil {
		return nil
	}
	if len(c.Channels) > 0 {
		out := make([]ChannelConfig, len(c.Channels))
		for i, ch := range c.Channels {
			if ch.Enabled == nil {
				ch.Enabled = boolPtr(true)
			}
			if ch.Role == "" {
				ch.Role = "receiver"
			}
			out[i] = ch
		}
		return EnsureChannelIDs(out)
	}
	if c.Stream != "" {
		role := c.Role
		if role == "" {
			role = "sender"
		}
		ch := ChannelConfig{
			ID:         "default",
			Name:       c.Name,
			Enabled:    boolPtr(true),
			Role:       role,
			Stream:     c.Stream,
			Passphrase: c.Passphrase,
			Profile:    c.SRT.Profile,
			LatencyMs:  c.SRT.LatencyMs,
			FEC:        c.SRT.FEC,
			OheadBWPct: c.SRT.OheadBWPct,
			Input:      c.Input,
			Output:     c.Output,
			ABR:        c.ABR,
		}
		return []ChannelConfig{ch}
	}
	return nil
}

// ChannelRuntimeConfig materializes a single-stream runtime *Config for one channel.
func (c *Config) ChannelRuntimeConfig(ch ChannelConfig) *Config {
	rc := &Config{
		ConfigRev:  c.ConfigRev,
		ID:         c.ID,
		Name:       c.Name,
		Role:       ch.Role,
		Stream:     ch.Stream,
		Passphrase: ch.Passphrase,
		Relay:      c.Relay,
		SRT: SRTConfig{
			Profile:    ch.Profile,
			LatencyMs:  ch.LatencyMs,
			FEC:        ch.FEC,
			OheadBWPct: ch.OheadBWPct,
			SndBuf:     c.SRT.SndBuf,
			RcvBuf:     c.SRT.RcvBuf,
			FC:         c.SRT.FC,
			PeerIdleMs: c.SRT.PeerIdleMs,
		},
		Input:  ch.Input,
		Output: ch.Output,
		ABR:    ch.ABR,
		WAN:    c.WAN,
		FFmpeg: c.FFmpeg,
	}
	if ch.WAN != nil {
		if ch.WAN.Mode != "" {
			rc.WAN.Mode = ch.WAN.Mode
		}
		if len(ch.WAN.Links) > 0 {
			rc.WAN.Links = append([]WANLink(nil), ch.WAN.Links...)
		}
		if ch.WAN.MinStableMs > 0 {
			rc.WAN.MinStableMs = ch.WAN.MinStableMs
		}
		if ch.WAN.SRTLA.Binary != "" {
			rc.WAN.SRTLA.Binary = ch.WAN.SRTLA.Binary
		}
		if ch.WAN.SRTLA.LocalPort > 0 {
			rc.WAN.SRTLA.LocalPort = ch.WAN.SRTLA.LocalPort
		}
		if ch.WAN.SRTLA.IPsFile != "" {
			rc.WAN.SRTLA.IPsFile = ch.WAN.SRTLA.IPsFile
		}
	}
	if rc.SRT.Profile == "" {
		rc.SRT.Profile = c.SRT.Profile
	}
	rc.Defaults()
	return rc
}

// ToSanitizedRemoteConfig returns a secret-free control.RemoteConfig view of c.
func (c *Config) ToSanitizedRemoteConfig() control.RemoteConfig {
	dc := cloneConfig(c)
	dc.DeviceDefaults()
	rc := control.RemoteConfig{
		ConfigRev: dc.ConfigRev,
		ID:        dc.ID,
		Name:      dc.Name,
		Relay:     dc.Relay,
		WAN:       dc.WAN,
		FFmpeg:    dc.FFmpeg,
		Channels:  []ChannelConfig{},
	}
	rc.Relay.HasToken = secretSet(dc.Relay.Token)
	rc.Relay.Token = ""
	for _, ch := range dc.EffectiveChannels() {
		ch.HasPassphrase = secretSet(ch.Passphrase)
		ch.Passphrase = ""
		ch.Enabled = boolPtr(ch.IsEnabled())
		if ch.Profile == "" {
			ch.Profile = optimizer.DefaultProfile
		}
		rc.Channels = append(rc.Channels, ch)
	}
	return rc
}

// ParseWANIfaces parses "--wan-ifaces eth0:10,wwan0:5" (weight optional) or IPs.
func ParseWANIfaces(s string) []WANLink {
	var out []WANLink
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		l := WANLink{}
		if i := strings.LastIndex(p, ":"); i > 0 && net.ParseIP(p) == nil {
			if w, err := strconv.Atoi(p[i+1:]); err == nil {
				l.Weight = w
				p = p[:i]
			}
		}
		if net.ParseIP(p) != nil {
			l.SourceIP = p
		} else {
			l.Iface = p
		}
		out = append(out, l)
	}
	return out
}

// ResolveLinks fills SourceIP from interface names (first IPv4 on the interface).
func ResolveLinks(ls []WANLink) ([]WANLink, error) {
	out := make([]WANLink, len(ls))
	for i, l := range ls {
		out[i] = l
		if l.SourceIP != "" {
			continue
		}
		ifc, err := net.InterfaceByName(l.Iface)
		if err != nil {
			return nil, fmt.Errorf("wan link %q: %w", l.Iface, err)
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			return nil, err
		}
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil {
				out[i].SourceIP = ipn.IP.String()
				break
			}
		}
		if out[i].SourceIP == "" {
			return nil, fmt.Errorf("wan link %q has no IPv4 address", l.Iface)
		}
	}
	return out, nil
}

// Tunable returns the remotely tunable part of the config.
func (c *Config) Tunable(version int64) control.EdgeConfig {
	return control.EdgeConfig{Version: version, LatencyMs: c.SRT.LatencyMs, FEC: c.SRT.FEC, OheadBWPct: c.SRT.OheadBWPct,
		ABR: control.ABR{Enabled: c.ABR.Enabled, MinKbps: c.ABR.MinKbps, MaxKbps: c.ABR.MaxKbps}, Profile: c.SRT.Profile, Preset: c.SRT.Profile, MultiWAN: c.WAN.Mode}
}
