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

// Config is the edge agent configuration file (JSON).
type Config struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Role       string `json:"role"` // sender | receiver
	Stream     string `json:"stream"`
	Passphrase string `json:"passphrase"`
	Relay      struct {
		Host        string `json:"host"`
		SRTPort     int    `json:"srt_port"`
		SRTLAPort   int    `json:"srtla_port"`
		API         string `json:"api"`
		Token       string `json:"token"`
		HeartbeatMs int    `json:"heartbeat_ms"`
	} `json:"relay"`
	SRT struct {
		Profile    string `json:"profile"`
		LatencyMs  int    `json:"latency_ms"`
		FEC        string `json:"fec"`
		OheadBWPct int    `json:"oheadbw_pct"`
		SndBuf     int    `json:"sndbuf"`
		RcvBuf     int    `json:"rcvbuf"`
		FC         int    `json:"fc"`
		PeerIdleMs int    `json:"peer_idle_ms"`
	} `json:"srt"`
	Input struct {
		Mode string `json:"mode"` // zcam | sdi | lan
		ZCam struct {
			Host    string `json:"host"`
			RTSPURL string `json:"rtsp_url"` // override (default rtsp://<host>/live_stream)
			Control *bool  `json:"control"`  // drive bitrate over HTTP (default true)
		} `json:"zcam"`
		SDI struct {
			Device     string  `json:"device"` // decklink | v4l2 | test
			DeckLink   string  `json:"decklink"`
			V4L2       string  `json:"v4l2"`
			ALSA       string  `json:"alsa"`
			Codec      string  `json:"codec"`   // h264 | hevc
			HWAccel    string  `json:"hwaccel"` // none | vaapi | nvenc | qsv
			GOPSeconds float64 `json:"gop_seconds"`
			FPS        float64 `json:"fps"`
		} `json:"sdi"`
		LAN struct {
			Listen string `json:"listen"` // udp://0.0.0.0:5000 or srt://0.0.0.0:5001
		} `json:"lan"`
	} `json:"input"`
	Output struct {
		Mode      string `json:"mode"` // udp | srt | decklink
		UDP       string `json:"udp"`
		SRTListen string `json:"srt_listen"`
		DeckLink  string `json:"decklink"`
	} `json:"output"`
	ABR struct {
		Enabled     bool    `json:"enabled"`
		MinKbps     int     `json:"min_kbps"`
		MaxKbps     int     `json:"max_kbps"`
		StartKbps   int     `json:"start_kbps"`
		StableSec   float64 `json:"stable_s"`
		UpIntervalS float64 `json:"up_interval_s"`
		StepDownPct float64 `json:"step_down_pct"`
		StepUpPct   float64 `json:"step_up_pct"`
	} `json:"abr"`
	WAN struct {
		Mode        string    `json:"mode"` // single | broadcast | backup | srtla
		Links       []WANLink `json:"links"`
		MinStableMs int       `json:"min_stable_ms"`
		SRTLA       struct {
			Binary    string `json:"binary"`
			LocalPort int    `json:"local_port"`
			IPsFile   string `json:"ips_file"`
		} `json:"srtla"`
	} `json:"wan"`
	FFmpeg string `json:"ffmpeg"`
}

// WANLink is one uplink interface (Starlink, 5G, second Starlink...).
type WANLink struct {
	Iface    string `json:"iface"`
	SourceIP string `json:"source_ip"`
	Weight   int    `json:"weight"`
	Target   string `json:"target,omitempty"` // optional host:port override (e.g. a second relay Elastic IP)
}

// LoadConfig reads a JSON config and applies defaults.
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

// Defaults fills unset values (Ultra-Low Latency profile by default).
func (c *Config) Defaults() {
	if c.Role == "" {
		c.Role = "sender"
	}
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

// Validate checks required fields.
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
