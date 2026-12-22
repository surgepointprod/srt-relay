// Package control defines the edge agent <-> relay control/telemetry protocol.
package control

import (
	"github.com/surgepointprod/srt-relay/internal/abr"
	"github.com/surgepointprod/srt-relay/internal/stats"
)

// EdgeConfig is the remotely tunable part of an edge agent's configuration (legacy single-stream patch).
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

// LogEntry is one structured log line from an edge agent.
type LogEntry struct {
	Seq     uint64 `json:"seq"`
	TS      string `json:"ts"`                // RFC3339 (UTC)
	Level   string `json:"level"`             // info | warn | error
	Channel string `json:"channel,omitempty"` // empty for device-level, or channel ID
	Msg     string `json:"msg"`
}

// RelayConfig is the relay connection section of an edge config.
type RelayConfig struct {
	Host        string `json:"host"`
	SRTPort     int    `json:"srt_port"`
	SRTLAPort   int    `json:"srtla_port,omitempty"`
	API         string `json:"api,omitempty"`
	Token       string `json:"token"`
	HasToken    bool   `json:"has_token,omitempty"`
	HeartbeatMs int    `json:"heartbeat_ms,omitempty"`
}

// WANLink is one uplink interface (Starlink, 5G, second Starlink...).
type WANLink struct {
	Iface    string `json:"iface,omitempty"`
	SourceIP string `json:"source_ip,omitempty"`
	Weight   int    `json:"weight,omitempty"`
	Target   string `json:"target,omitempty"` // optional host:port override (e.g. a second relay Elastic IP)
}

// SRTLAConfig holds srtla_send settings.
type SRTLAConfig struct {
	Binary    string `json:"binary,omitempty"`
	LocalPort int    `json:"local_port,omitempty"`
	IPsFile   string `json:"ips_file,omitempty"`
}

// WANConfig holds multi-WAN settings.
type WANConfig struct {
	Mode        string      `json:"mode,omitempty"` // single | broadcast | backup | srtla
	Links       []WANLink   `json:"links,omitempty"`
	MinStableMs int         `json:"min_stable_ms,omitempty"`
	SRTLA       SRTLAConfig `json:"srtla,omitempty"`
}

// ZCamInputConfig holds Z CAM sender input settings.
type ZCamInputConfig struct {
	Host    string `json:"host,omitempty"`
	RTSPURL string `json:"rtsp_url,omitempty"` // override (default rtsp://<host>/live_stream)
	Control *bool  `json:"control,omitempty"`  // drive bitrate over HTTP (default true)
}

// SDIInputConfig holds SDI/capture sender input settings.
type SDIInputConfig struct {
	Device     string  `json:"device,omitempty"` // decklink | v4l2 | test
	DeckLink   string  `json:"decklink,omitempty"`
	V4L2       string  `json:"v4l2,omitempty"`
	ALSA       string  `json:"alsa,omitempty"`
	Codec      string  `json:"codec,omitempty"`   // h264 | hevc
	HWAccel    string  `json:"hwaccel,omitempty"` // none | vaapi | nvenc | qsv
	GOPSeconds float64 `json:"gop_seconds,omitempty"`
	FPS        float64 `json:"fps,omitempty"`
}

// LANInputConfig holds LAN ingest sender settings.
type LANInputConfig struct {
	Listen string `json:"listen,omitempty"` // udp://0.0.0.0:5000 or srt://0.0.0.0:5001
}

// InputConfig holds sender input configuration.
type InputConfig struct {
	Mode string          `json:"mode,omitempty"` // zcam | sdi | lan
	ZCam ZCamInputConfig `json:"zcam,omitempty"`
	SDI  SDIInputConfig  `json:"sdi,omitempty"`
	LAN  LANInputConfig  `json:"lan,omitempty"`
}

// OutputConfig holds receiver local output configuration.
type OutputConfig struct {
	Mode      string `json:"mode,omitempty"` // udp | srt | decklink
	UDP       string `json:"udp,omitempty"`
	SRTListen string `json:"srt_listen,omitempty"`
	DeckLink  string `json:"decklink,omitempty"`
}

// ABRConfig holds ABR controller settings.
type ABRConfig struct {
	Enabled     bool    `json:"enabled"`
	MinKbps     int     `json:"min_kbps,omitempty"`
	MaxKbps     int     `json:"max_kbps,omitempty"`
	StartKbps   int     `json:"start_kbps,omitempty"`
	StableSec   float64 `json:"stable_s,omitempty"`
	UpIntervalS float64 `json:"up_interval_s,omitempty"`
	StepDownPct float64 `json:"step_down_pct,omitempty"`
	StepUpPct   float64 `json:"step_up_pct,omitempty"`
}

// ChannelConfig defines one independent stream/channel on an edge device.
type ChannelConfig struct {
	ID            string       `json:"id"`
	Name          string       `json:"name,omitempty"`
	Enabled       *bool        `json:"enabled,omitempty"` // nil defaults to true
	Role          string       `json:"role"`              // receiver | sender
	Stream        string       `json:"stream"`
	Passphrase    string       `json:"passphrase,omitempty"`
	HasPassphrase bool         `json:"has_passphrase,omitempty"`
	Profile       string       `json:"profile,omitempty"`
	LatencyMs     int          `json:"latency_ms,omitempty"`
	FEC           string       `json:"fec,omitempty"`
	OheadBWPct    int          `json:"oheadbw_pct,omitempty"`
	Input         InputConfig  `json:"input,omitempty"`
	Output        OutputConfig `json:"output,omitempty"`
	ABR           ABRConfig    `json:"abr,omitempty"`
	WAN           *WANConfig   `json:"wan,omitempty"`
	Color         *ColorConfig `json:"color,omitempty"` // receiver only: optional decode/grade/re-encode stage (nil or enabled=false = passthrough)
}

// ColorConfig is the per-channel live color grading configuration (receiver channels).
// Values are stored normalized (defaults filled in) by the edge.
type ColorConfig struct {
	Enabled     bool    `json:"enabled"`
	Bypass      bool    `json:"bypass"`
	LUT         string  `json:"lut,omitempty"`     // .cube file name in the luts/ directory
	Encoder     string  `json:"encoder,omitempty"` // auto | vaapi | nvenc | videotoolbox | x264
	BitrateKbps int     `json:"bitrate_kbps,omitempty"`
	Brightness  float64 `json:"brightness"`  // exposure, -1..1
	Contrast    float64 `json:"contrast"`    // 0..3
	Saturation  float64 `json:"saturation"`  // 0..3
	Gamma       float64 `json:"gamma"`       // 0.1..10
	Temperature float64 `json:"temperature"` // -1 (cool) .. 1 (warm)
	Tint        float64 `json:"tint"`        // -1 (green) .. 1 (magenta)
	LiftR       float64 `json:"lift_r"`
	LiftG       float64 `json:"lift_g"`
	LiftB       float64 `json:"lift_b"`
	GammaR      float64 `json:"gamma_r"`
	GammaG      float64 `json:"gamma_g"`
	GammaB      float64 `json:"gamma_b"`
	GainR       float64 `json:"gain_r"`
	GainG       float64 `json:"gain_g"`
	GainB       float64 `json:"gain_b"`
}

// IsEnabled reports whether the channel is enabled (default true when nil).
func (c ChannelConfig) IsEnabled() bool {
	return c.Enabled == nil || *c.Enabled
}

// RemoteConfig is the full device + channels configuration synced between srt-edge and the relay.
// Secrets are omitted when reported by the edge; when pushed by the relay, blank secrets preserve
// the edge's existing local secrets.
type RemoteConfig struct {
	ConfigRev int64           `json:"config_rev,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Relay     RelayConfig     `json:"relay"`
	WAN       WANConfig       `json:"wan,omitempty"`
	FFmpeg    string          `json:"ffmpeg,omitempty"`
	Channels  []ChannelConfig `json:"channels"`
}

// EdgeCommand is an asynchronous action queued on the relay for an edge to execute.
type EdgeCommand struct {
	ID        string `json:"id"`
	Type      string `json:"type"`                 // "reconnect"
	ChannelID string `json:"channel_id,omitempty"` // empty = all channels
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

// ChannelTelemetry is the per-channel live state reported in an edge heartbeat.
type ChannelTelemetry struct {
	ID            string         `json:"id"`
	Name          string         `json:"name,omitempty"`
	Enabled       bool           `json:"enabled"`
	Role          string         `json:"role"`
	Stream        string         `json:"stream"`
	Profile       string         `json:"profile"`
	LatencyMs     int            `json:"latency_ms"`
	State         string         `json:"state"` // disabled | connecting | connected | error
	LastError     string         `json:"last_error,omitempty"`
	InputMode     string         `json:"input_mode,omitempty"`
	OutputMode    string         `json:"output_mode,omitempty"`
	OutputURL     string         `json:"output_url,omitempty"`
	WorkerRunning bool           `json:"worker_running"`
	WorkerStarts  int            `json:"worker_starts"`
	SRT           SRTStatus      `json:"srt"`
	ZCam          *ZCamStatus    `json:"zcam,omitempty"`
	Encoder       *EncoderStatus `json:"encoder,omitempty"`
	ABR           *abr.Status    `json:"abr,omitempty"`
}

// Heartbeat is POSTed by the edge agent to /api/edge/heartbeat every second.
type Heartbeat struct {
	ID                    string             `json:"id"`
	Name                  string             `json:"name"`
	Role                  string             `json:"role"` // sender | receiver (primary channel for legacy compatibility)
	Stream                string             `json:"stream"`
	InputMode             string             `json:"input_mode,omitempty"`
	OutputMode            string             `json:"output_mode,omitempty"`
	Version               string             `json:"version"`
	SRTVersion            string             `json:"srt_version,omitempty"`
	Hostname              string             `json:"hostname"`
	UptimeS               float64            `json:"uptime_s"`
	CPUPct                float64            `json:"cpu_pct"`
	TempC                 *float64           `json:"temp_c,omitempty"`
	MemPct                float64            `json:"mem_pct"`
	State                 string             `json:"state,omitempty"` // unconfigured | connecting | connected | degraded | error
	LastError             string             `json:"last_error,omitempty"`
	ConfigRev             int64              `json:"config_rev,omitempty"`
	LastRemoteConfigError string             `json:"last_remote_config_error,omitempty"`
	SRT                   SRTStatus          `json:"srt"`
	ZCam                  *ZCamStatus        `json:"zcam,omitempty"`
	Encoder               *EncoderStatus     `json:"encoder,omitempty"`
	ABR                   *abr.Status        `json:"abr,omitempty"`
	Tailscale             *TailscaleStatus   `json:"tailscale,omitempty"`
	Config                EdgeConfig         `json:"config"` // currently applied (legacy tunable)
	Channels              []ChannelTelemetry `json:"channels,omitempty"`
	DeviceConfig          *RemoteConfig      `json:"device_config,omitempty"`
	Logs                  []LogEntry         `json:"logs,omitempty"`
}

// HeartbeatResponse carries desired configuration, log ack, and commands back to the edge.
type HeartbeatResponse struct {
	Config        EdgeConfig    `json:"config"`
	ServerTime    int64         `json:"server_time"`
	AckLogSeq     uint64        `json:"ack_log_seq,omitempty"`
	DesiredConfig *RemoteConfig `json:"desired_config,omitempty"`
	Commands      []EdgeCommand `json:"commands,omitempty"`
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
