// Package optimizer is the Starlink Path Performance Optimizer: it grades one SRT
// leg from its recent 1-second samples, detects Starlink-specific problems and
// recommends concrete SRT/FEC/bitrate/multi-WAN settings for a chosen profile.
package optimizer

import (
	"fmt"
	"math"
	"strings"

	"github.com/surgepointprod/srt-relay/internal/stats"
)

// ABR holds adaptive-bitrate limits pushed to edge agents.
type ABR struct {
	Enabled bool `json:"enabled"`
	MinKbps int  `json:"min_kbps"`
	MaxKbps int  `json:"max_kbps"`
}

// Profile ids.
const (
	UltraLowLatency = "ultra_low_latency"
	Balanced        = "balanced"
	HighResilience  = "high_resilience"
	Emergency       = "starlink_emergency"
	Custom          = "custom"
	DefaultProfile  = UltraLowLatency
)

// Profile is a named set of SRT transport settings.
type Profile struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	LatencyMs  int     `json:"latency_ms"`
	FEC        string  `json:"fec"`
	FECOverPct float64 `json:"fec_overhead_pct"`
	OheadBWPct int     `json:"oheadbw_pct"`
	ABR        ABR     `json:"abr"`
	MultiWAN   string  `json:"multi_wan"` // preferred group mode when 2+ WAN links exist
}

// FEC builds a libsrt packet-filter string. rows<=1 gives row-only FEC.
// arq is always | onreq | never.
func FEC(cols, rows int, arq string) string {
	if cols <= 0 {
		return ""
	}
	if arq == "" {
		arq = "onreq"
	}
	if rows <= 1 {
		return fmt.Sprintf("fec,cols:%d,rows:1,arq:%s", cols, arq)
	}
	return fmt.Sprintf("fec,cols:%d,rows:%d,layout:staircase,arq:%s", cols, rows, arq)
}

// ParseFEC extracts cols/rows from a packet-filter string ("" -> 0,0).
func ParseFEC(f string) (cols, rows int) {
	for _, part := range strings.Split(f, ",") {
		kv := strings.SplitN(part, ":", 2)
		if len(kv) != 2 {
			continue
		}
		var n int
		fmt.Sscanf(kv[1], "%d", &n)
		switch kv[0] {
		case "cols":
			cols = n
		case "rows":
			rows = n
		}
	}
	return
}

// FECOverhead returns the bandwidth overhead in percent of a FEC config.
func FECOverhead(cols, rows int) float64 {
	if cols <= 0 {
		return 0
	}
	o := 1 / float64(cols)
	if rows > 1 {
		o += 1 / float64(rows)
	}
	return math.Round(o*1000) / 10
}

// FECRecoveryPackets is the worst-case number of packets a receiver waits for
// before FEC can rebuild a loss (a full staircase column span, or one row).
func FECRecoveryPackets(cols, rows int) int {
	if cols <= 0 {
		return 0
	}
	if rows <= 1 {
		return cols
	}
	return cols * rows
}

// Presets are the built-in profiles. Ultra-Low Latency is the default.
var Presets = []Profile{
	{ID: UltraLowLatency, Name: "Ultra-Low Latency", LatencyMs: 120, FEC: FEC(8, 4, "always"), OheadBWPct: 25,
		ABR: ABR{Enabled: true, MinKbps: 3000, MaxKbps: 10000}, MultiWAN: "broadcast"},
	{ID: Balanced, Name: "Balanced", LatencyMs: 500, FEC: "", OheadBWPct: 25,
		ABR: ABR{Enabled: true, MinKbps: 4000, MaxKbps: 12000}, MultiWAN: "broadcast"},
	{ID: HighResilience, Name: "High-Resilience", LatencyMs: 1500, FEC: FEC(10, 10, "onreq"), OheadBWPct: 50,
		ABR: ABR{Enabled: true, MinKbps: 2500, MaxKbps: 8000}, MultiWAN: "broadcast"},
	{ID: Emergency, Name: "Starlink Emergency", LatencyMs: 2500, FEC: FEC(5, 5, "onreq"), OheadBWPct: 100,
		ABR: ABR{Enabled: true, MinKbps: 1200, MaxKbps: 4000}, MultiWAN: "broadcast"},
}

func init() {
	for i := range Presets {
		c, r := ParseFEC(Presets[i].FEC)
		Presets[i].FECOverPct = FECOverhead(c, r)
	}
}

// Preset finds a preset by id.
func Preset(id string) (Profile, bool) {
	for _, p := range Presets {
		if p.ID == id {
			return p, true
		}
	}
	return Profile{}, false
}

// Issue is a detected path problem.
type Issue struct {
	Code     string `json:"code"`
	Severity string `json:"severity"` // warn | crit
	Title    string `json:"title"`
	Detail   string `json:"detail"`
}

// Recommendation is the optimizer's suggested configuration for the leg.
type Recommendation struct {
	Profile        string   `json:"profile"`
	LatencyMs      int      `json:"latency_ms"`
	FEC            string   `json:"fec"`
	FECCols        int      `json:"fec_cols"`
	FECRows        int      `json:"fec_rows"`
	FECOverheadPct float64  `json:"fec_overhead_pct"`
	FECRecoveryMs  float64  `json:"fec_recovery_ms"`
	OheadBWPct     int      `json:"oheadbw_pct"`
	MaxBitrateKbps int      `json:"max_bitrate_kbps"`
	MultiWAN       string   `json:"multi_wan"` // single | broadcast | backup
	Preset         string   `json:"preset"`
	Reasons        []string `json:"reasons"`
}

// Metrics summarise the analysis window.
type Metrics struct {
	RTTAvg       float64 `json:"rtt_avg_ms"`
	RTTMin       float64 `json:"rtt_min_ms"`
	RTTP95       float64 `json:"rtt_p95_ms"`
	JitterMs     float64 `json:"jitter_ms"`
	LossAvgPct   float64 `json:"loss_avg_pct"`
	LossPeakPct  float64 `json:"loss_peak_pct"`
	BurstSeconds int     `json:"burst_seconds"`
	RTTSpikes    int     `json:"rtt_spikes"`
	Retrans      int     `json:"retrans"`
	Drops        int     `json:"drops"`
	FECRecovered int     `json:"fec_recovered"`
	BitrateAvg   float64 `json:"bitrate_avg_mbps"`
	BandwidthAvg float64 `json:"bandwidth_avg_mbps"`
	HeadroomPct  float64 `json:"headroom_pct"`
	BufferMinMs  int     `json:"buffer_min_ms"`
	BufferMaxMs  int     `json:"buffer_max_ms"`
	LatencyMs    int     `json:"latency_ms"`
	PktRate      float64 `json:"pkt_rate"`
	Samples      int     `json:"samples"`
}

// Analysis is the result for one leg.
type Analysis struct {
	Leg        string         `json:"leg"`
	Grade      string         `json:"grade"`
	Score      int            `json:"score"`
	Health     string         `json:"health"` // good | warn | crit | idle
	Metrics    Metrics        `json:"metrics"`
	Issues     []Issue        `json:"issues"`
	Rec        Recommendation `json:"recommendation"`
	CurrentFEC string         `json:"current_fec"`
}

// Context describes how the leg is configured.
type Context struct {
	Profile    string // preset id; "" = DefaultProfile
	CurrentFEC string
	WANLinks   int    // WAN links available at the edge for this leg (0/1 = single)
	GroupMode  string // current group mode in use (single|broadcast|backup|srtla)
}

// Thresholds used by Analyze.
const (
	MinSamples       = 5
	Window           = 30
	BurstLossPct     = 3.0
	RTTSpikeMs       = 60.0
	HighRTTMs        = 150.0
	HighJitterMs     = 20.0
	SustainedLossPct = 1.0
	ULLMinLatencyMs  = 80
)

// LatencyMultiplier returns the RTT multiplier for a loss rate (SRT deployment guidance).
func LatencyMultiplier(lossPct float64) float64 {
	switch {
	case lossPct <= 1:
		return 3
	case lossPct <= 3:
		return 4
	case lossPct <= 7:
		return 6
	case lossPct <= 10:
		return 8
	default:
		return 10
	}
}

func roundUp(v, step int) int { return ((v + step - 1) / step) * step }

// Analyze grades a leg. samples should be oldest-first 1 s samples; only the last Window are used.
func Analyze(leg string, samples []stats.Sample, ctx Context) Analysis {
	if ctx.Profile == "" || ctx.Profile == Custom {
		if ctx.Profile == "" {
			ctx.Profile = DefaultProfile
		}
	}
	a := Analysis{Leg: leg, CurrentFEC: ctx.CurrentFEC, Issues: []Issue{}, Rec: Recommendation{Reasons: []string{}}}
	if len(samples) > Window {
		samples = samples[len(samples)-Window:]
	}
	a.Metrics.Samples = len(samples)
	if len(samples) < MinSamples {
		a.Grade, a.Health = "", "idle"
		return a
	}
	var rtts, losses, rates, bws, pkts []float64
	m := &a.Metrics
	m.BufferMinMs = math.MaxInt32
	for _, s := range samples {
		rtts = append(rtts, s.RTTMs)
		losses = append(losses, s.LossPct)
		rates = append(rates, s.BitrateMbps)
		pkts = append(pkts, float64(s.Packets))
		if s.EstBandwidthMbps > 0 {
			bws = append(bws, s.EstBandwidthMbps)
		}
		if s.LossPct >= BurstLossPct {
			m.BurstSeconds++
		}
		m.Retrans += s.RetransPkts
		m.Drops += s.DropPkts
		m.FECRecovered += s.FECRecovered
		if s.BufferMs < m.BufferMinMs {
			m.BufferMinMs = s.BufferMs
		}
		if s.BufferMs > m.BufferMaxMs {
			m.BufferMaxMs = s.BufferMs
		}
		if s.LatencyMs > 0 {
			m.LatencyMs = s.LatencyMs
		}
		if s.LossPct > m.LossPeakPct {
			m.LossPeakPct = s.LossPct
		}
	}
	m.RTTAvg = stats.Mean(rtts)
	m.RTTMin = stats.Percentile(rtts, 0)
	m.RTTP95 = stats.Percentile(rtts, 95)
	m.JitterMs = stats.StdDev(rtts)
	for _, r := range rtts {
		if r > m.RTTMin+RTTSpikeMs {
			m.RTTSpikes++
		}
	}
	m.LossAvgPct = stats.Mean(losses)
	m.BitrateAvg = stats.Mean(rates)
	m.BandwidthAvg = stats.Mean(bws)
	m.PktRate = stats.Mean(pkts)
	if m.BandwidthAvg > 0 && m.BitrateAvg > 0 {
		m.HeadroomPct = 100 * (m.BandwidthAvg - m.BitrateAvg) / m.BandwidthAvg
	}
	for _, p := range []*float64{&m.RTTAvg, &m.RTTMin, &m.RTTP95, &m.JitterMs, &m.LossAvgPct, &m.LossPeakPct, &m.BitrateAvg, &m.BandwidthAvg, &m.HeadroomPct, &m.PktRate} {
		*p = math.Round(*p*100) / 100
	}

	last3 := samples[len(samples)-3:]
	stalled := true
	for _, s := range last3 {
		if s.BitrateMbps > 0.01 {
			stalled = false
		}
	}

	score := 100.0
	add := func(code, sev, title, detail string, penalty float64) {
		a.Issues = append(a.Issues, Issue{Code: code, Severity: sev, Title: title, Detail: detail})
		score -= penalty
	}
	if stalled {
		add("no_data", "crit", "No media flowing", "bitrate 0 for 3 s", 50)
	}
	if m.Drops > 0 {
		add("unrecovered_loss", "crit", "Unrecovered packet drops",
			fmt.Sprintf("%d packets dropped (too late to recover) in %d s", m.Drops, len(samples)), math.Min(40, 10+float64(m.Drops)/5))
	}
	if m.BurstSeconds >= 2 || (m.RTTSpikes >= 2 && m.LossPeakPct >= 1) {
		add("handoff_bursts", "warn", "Handoff loss bursts",
			fmt.Sprintf("%d s with loss >= %.0f%%, %d RTT spikes > %.0f ms over min", m.BurstSeconds, BurstLossPct, m.RTTSpikes, RTTSpikeMs),
			math.Min(20, 4*float64(m.BurstSeconds)+2*float64(m.RTTSpikes)))
	}
	if m.LossAvgPct >= SustainedLossPct {
		sev := "warn"
		if m.LossAvgPct >= 5 {
			sev = "crit"
		}
		add("sustained_loss", sev, "Sustained packet loss", fmt.Sprintf("%.2f%% average, %.2f%% peak", m.LossAvgPct, m.LossPeakPct), math.Min(30, 5*m.LossAvgPct))
	}
	if m.JitterMs >= HighJitterMs || (m.RTTP95-m.RTTMin) >= 3*RTTSpikeMs/2 {
		add("high_jitter", "warn", "High RTT jitter", fmt.Sprintf("σ %.1f ms, p95 %.0f ms vs min %.0f ms", m.JitterMs, m.RTTP95, m.RTTMin), math.Min(20, m.JitterMs/2))
	}
	if m.RTTAvg >= HighRTTMs {
		add("high_rtt", "warn", "High RTT", fmt.Sprintf("%.0f ms average", m.RTTAvg), math.Min(15, (m.RTTAvg-HighRTTMs)/10+5))
	}
	if m.BandwidthAvg > 0 && m.BitrateAvg > 0 && m.BitrateAvg > 0.75*m.BandwidthAvg {
		add("bandwidth_saturation", "warn", "Bandwidth saturation",
			fmt.Sprintf("%.2f Mbps of %.2f Mbps estimated (%.0f%% headroom)", m.BitrateAvg, m.BandwidthAvg, m.HeadroomPct), 15)
	}
	if m.LatencyMs > 0 {
		lastBuf := samples[len(samples)-1].BufferMs
		sending := samples[len(samples)-1].Sending
		if sending && m.BufferMaxMs > m.LatencyMs/2 {
			sev := "warn"
			if lastBuf > m.LatencyMs*8/10 {
				sev = "crit"
			}
			add("buffer_pressure", sev, "Send buffer pressure", fmt.Sprintf("send buffer peaked at %d ms of %d ms latency", m.BufferMaxMs, m.LatencyMs), 15)
		}
		if !sending && !stalled && m.BufferMinMs < m.LatencyMs/4 {
			add("buffer_underrun", "warn", "Receive buffer underrun", fmt.Sprintf("receive buffer fell to %d ms of %d ms latency", m.BufferMinMs, m.LatencyMs), 15)
		}
		if m.LatencyMs < int(2*m.RTTP95) {
			add("latency_below_rtt", "warn", "Latency under 2x RTT", fmt.Sprintf("%d ms latency vs %.0f ms p95 RTT: retransmits arrive too late", m.LatencyMs, m.RTTP95), 10)
		}
	}
	if score < 0 {
		score = 0
	}
	a.Score = int(math.Round(score))
	switch {
	case a.Score >= 90:
		a.Grade = "A"
	case a.Score >= 75:
		a.Grade = "B"
	case a.Score >= 60:
		a.Grade = "C"
	case a.Score >= 40:
		a.Grade = "D"
	default:
		a.Grade = "F"
	}
	a.Health = "good"
	for _, is := range a.Issues {
		if is.Severity == "crit" {
			a.Health = "crit"
			break
		}
		a.Health = "warn"
	}
	a.Rec = recommend(m, ctx, a.Grade)
	return a
}

func recommend(m *Metrics, ctx Context, grade string) Recommendation {
	r := Recommendation{Profile: ctx.Profile, Reasons: []string{}, MultiWAN: "single"}
	lossBasis := math.Max(m.LossAvgPct, m.LossPeakPct/2)
	bursty := m.BurstSeconds >= 2 || m.LossAvgPct >= 1
	arq := "onreq"
	var lat float64

	if ctx.Profile == UltraLowLatency {
		// Track 2.5x-3x RTT; lean on FEC and multi-WAN duplication instead of buffer.
		mult := 2.5
		if lossBasis > 0.5 || m.BurstSeconds > 0 {
			mult = 3
		}
		lat = mult*m.RTTP95 + m.JitterMs
		r.Reasons = append(r.Reasons, fmt.Sprintf("latency = %.1fx p95 RTT (%.0f ms) + 1x jitter (%.1f ms)", mult, m.RTTP95, m.JitterMs))
		lat = math.Max(lat, ULLMinLatencyMs)
		arq = "always"
		switch {
		case m.LossAvgPct >= 5 || m.LossPeakPct >= 20:
			r.FECCols, r.FECRows = 5, 4
			r.Reasons = append(r.Reasons, "heavy loss: 5x4 staircase FEC, ARQ always")
		case bursty || m.Drops > 0:
			r.FECCols, r.FECRows = 8, 4
			r.Reasons = append(r.Reasons, "burst loss: 8x4 staircase FEC, ARQ always")
		case m.LossAvgPct >= 0.1 || m.Retrans > 0:
			r.FECCols, r.FECRows = 10, 1
			r.Reasons = append(r.Reasons, "light loss: 10-column row FEC, ARQ always")
		default:
			r.Reasons = append(r.Reasons, "clean path: FEC off, ARQ only")
		}
		if m.Drops > 0 && ctx.WANLinks < 2 {
			r.Reasons = append(r.Reasons, "drops at low latency: add a second WAN (broadcast) or switch to Balanced")
		}
		lat = math.Min(lat, 8000)
		r.LatencyMs = roundUp(int(math.Ceil(lat)), 10)
	} else {
		mult := LatencyMultiplier(lossBasis)
		if m.BurstSeconds > 0 || m.RTTSpikes > 0 {
			mult = math.Max(mult, 4)
		}
		if ctx.Profile == HighResilience || ctx.Profile == Emergency {
			mult *= 2
		}
		lat = mult*m.RTTP95 + 4*m.JitterMs
		r.Reasons = append(r.Reasons, fmt.Sprintf("latency = %.0fx p95 RTT (%.0f ms) + 4x jitter (%.1f ms)", mult, m.RTTP95, m.JitterMs))
		if m.Drops > 0 && m.LatencyMs > 0 {
			bumped := float64(m.LatencyMs) * 1.5
			if bumped > lat {
				lat = bumped
				r.Reasons = append(r.Reasons, fmt.Sprintf("drops at %d ms latency: raise by 50%%", m.LatencyMs))
			}
		}
		lat = math.Min(math.Max(lat, 120), 8000)
		r.LatencyMs = roundUp(int(math.Ceil(lat)), 50)
		switch {
		case m.LossAvgPct >= 5 || m.LossPeakPct >= 20:
			r.FECCols, r.FECRows = 5, 5
			r.Reasons = append(r.Reasons, "heavy loss: 5x5 staircase FEC")
		case bursty:
			r.FECCols, r.FECRows = 10, 10
			r.Reasons = append(r.Reasons, "burst loss: 10x10 staircase FEC with ARQ on request")
		case m.LossAvgPct >= 0.3:
			r.FECCols, r.FECRows = 20, 1
			r.Reasons = append(r.Reasons, "light random loss: 20-column row FEC")
		default:
			r.Reasons = append(r.Reasons, "clean path: ARQ only, FEC off")
		}
	}

	if ctx.WANLinks >= 2 {
		r.MultiWAN = "broadcast"
		r.Reasons = append(r.Reasons, fmt.Sprintf("%d WAN links: broadcast 1+1 duplicates every packet for hitless handoff", ctx.WANLinks))
		if r.FECCols > 0 {
			r.Reasons = append(r.Reasons, "FEC off in broadcast groups (libsrt 1.5.7 packet filter is not group-safe)")
			r.FECCols, r.FECRows = 0, 0
		}
	}
	r.FEC = FEC(r.FECCols, r.FECRows, arq)
	r.FECOverheadPct = FECOverhead(r.FECCols, r.FECRows)
	if r.FECCols > 0 && m.PktRate > 0 {
		r.FECRecoveryMs = math.Round(1000*float64(FECRecoveryPackets(r.FECCols, r.FECRows))/m.PktRate*10) / 10
	}

	switch {
	case m.LossAvgPct >= 5:
		r.OheadBWPct = 100
	case m.LossAvgPct >= 1 || m.BurstSeconds >= 2:
		r.OheadBWPct = 50
	default:
		r.OheadBWPct = 25
	}

	if m.BandwidthAvg > 0 {
		need := 1 + r.FECOverheadPct/100 + m.LossAvgPct/100
		if r.MultiWAN == "broadcast" {
			need = 1 + m.LossAvgPct/100 // duplicated per link, each link carries one copy
		}
		r.MaxBitrateKbps = int(0.7 * m.BandwidthAvg * 1000 / need)
		if m.BitrateAvg*need > 0.7*m.BandwidthAvg {
			r.Reasons = append(r.Reasons, fmt.Sprintf("cap bitrate at %d kbps for 30%% bandwidth headroom", r.MaxBitrateKbps))
		}
	}

	switch {
	case ctx.Profile == UltraLowLatency && grade != "F":
		r.Preset = UltraLowLatency
	case grade == "F" || m.LossAvgPct >= 5:
		r.Preset = Emergency
	case grade == "C" || grade == "D" || m.BurstSeconds >= 2 || m.Drops > 0:
		r.Preset = HighResilience
	default:
		r.Preset = Balanced
	}
	return r
}
