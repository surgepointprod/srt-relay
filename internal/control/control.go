// Package control defines the edge agent <-> relay control/telemetry protocol.
package control

import (
	"github.com/surgepointprod/srt-relay/internal/abr"
	"github.com/surgepointprod/srt-relay/internal/stats"
)

// EdgeConfig is the remotely tunable part of an edge agent's configuration.
type EdgeConfig struct {
	Version    int64  `json:"version"`
	LatencyMs  int    `json:"latency_ms"`
	FEC        string `json:"fec"`
	OheadBWPct int    `json:"oheadbw_pct"`
	ABR        ABR    `json:"abr"`
	Preset     string `json:"preset,omitempty"`
	Profile    string `json:"profile"`
	MultiWAN   string `json:"multi_wan"` // single | broadcast | backup | srtla
}

// ABR is the remotely tunable ABR subset.
type ABR struct {
	Enabled bool `json:"enabled"`
	MinKbps int  `json:"min_kbps"`
	MaxKbps int  `json:"max_kbps"`
}

// SRTStatus is the edge's own view of its relay leg.
type SRTStatus struct {
	Group       string        `json:"group,omitempty"` // broadcast | backup | srtla | "" (single)
	Members     []LinkStatus  `json:"members,omitempty"`
	WANLinks    int           `json:"wan_links"`
	Connected   bool          `json:"connected"`
	State       string        `json:"state"`
	Relay       string        `json:"relay"`
	LatencyMs   int           `json:"latency_ms"`
	FEC         string        `json:"fec"`
	Encrypted   bool          `json:"encrypted"`
	Reconnects  int           `json:"reconnects"`
	LastError   string        `json:"last_error,omitempty"`
	Sample      *stats.Sample `json:"sample,omitempty"`
	Totals      stats.Totals  `json:"totals"`
	ConnectedAt int64         `json:"connected_at,omitempty"`
}

// LinkStatus is one WAN link (socket-group member or SRTLA link).
type LinkStatus struct {
	ID     int           `json:"id"`
	Iface  string        `json:"iface,omitempty"`
	Local  string        `json:"local"`
	Peer   string        `json:"peer,omitempty"`
	State  string        `json:"state"` // running | idle (standby) | pending | broken | down
	Weight int           `json:"weight"`
	Sample *stats.Sample `json:"sample,omitempty"`
}

// ZCamStatus is camera state reported by a zcam-mode sender.
type ZCamStatus struct {
	Host        string `json:"host"`
	Reachable   bool   `json:"reachable"`
	Model       string `json:"model,omitempty"`
	Firmware    string `json:"firmware,omitempty"`
	Serial      string `json:"serial,omitempty"`
	BitrateKbps int    `json:"bitrate_kbps"`
	Resolution  string `json:"resolution,omitempty"`
	Codec       string `json:"codec,omitempty"`
	LastSetKbps int    `json:"last_set_kbps"`
	LastSetAt   int64  `json:"last_set_at,omitempty"`
	SetCount    int    `json:"set_count"`
	LastError   string `json:"last_error,omitempty"`
}

// EncoderStatus is the local ffmpeg pipeline state.
type EncoderStatus struct {
	Running     bool    `json:"running"`
	Mode        string  `json:"mode"`
	Codec       string  `json:"codec,omitempty"`
	BitrateKbps int     `json:"bitrate_kbps,omitempty"`
	Restarts    int     `json:"restarts"`
	LastError   string  `json:"last_error,omitempty"`
	InputMbps   float64 `json:"input_mbps"`
}

// TailscaleStatus is read from "tailscale status --json".
type TailscaleStatus struct {
	Installed    bool     `json:"installed"`
	BackendState string   `json:"backend_state,omitempty"`
	IPs          []string `json:"ips,omitempty"`
	DNSName      string   `json:"dns_name,omitempty"`
}

// Heartbeat is POSTed by the edge agent to /api/edge/heartbeat every second.
type Heartbeat struct {
	ID         string           `json:"id"`
	Name       string           `json:"name"`
	Role       string           `json:"role"` // sender | receiver
	Stream     string           `json:"stream"`
	InputMode  string           `json:"input_mode,omitempty"`
	OutputMode string           `json:"output_mode,omitempty"`
	Version    string           `json:"version"`
	Hostname   string           `json:"hostname"`
	UptimeS    float64          `json:"uptime_s"`
	CPUPct     float64          `json:"cpu_pct"`
	TempC      *float64         `json:"temp_c,omitempty"`
	MemPct     float64          `json:"mem_pct"`
	SRT        SRTStatus        `json:"srt"`
	ZCam       *ZCamStatus      `json:"zcam,omitempty"`
	Encoder    *EncoderStatus   `json:"encoder,omitempty"`
	ABR        *abr.Status      `json:"abr,omitempty"`
	Tailscale  *TailscaleStatus `json:"tailscale,omitempty"`
	Config     EdgeConfig       `json:"config"` // currently applied
}

// HeartbeatResponse carries the desired configuration back to the edge.
type HeartbeatResponse struct {
	Config     EdgeConfig `json:"config"`
	ServerTime int64      `json:"server_time"`
}

// ParseStreamID parses an SRT access-control stream id "#!::r=name,m=publish,u=label".
// A bare id ("name") is treated as a request (play).
func ParseStreamID(sid string) (name, mode, user string) {
	mode = "request"
	if len(sid) >= 4 && sid[:4] == "#!::" {
		rest := sid[4:]
		for len(rest) > 0 {
			var kv string
			if i := indexByte(rest, ','); i >= 0 {
				kv, rest = rest[:i], rest[i+1:]
			} else {
				kv, rest = rest, ""
			}
			if j := indexByte(kv, '='); j > 0 {
				k, v := kv[:j], kv[j+1:]
				switch k {
				case "r":
					name = v
				case "m":
					mode = v
				case "u":
					user = v
				}
			}
		}
		return
	}
	return sid, mode, ""
}

func indexByte(s string, c byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == c {
			return i
		}
	}
	return -1
}

// StreamID builds an access-control stream id.
func StreamID(name, mode, user string) string {
	s := "#!::r=" + name + ",m=" + mode
	if user != "" {
		s += ",u=" + user
	}
	return s
}
