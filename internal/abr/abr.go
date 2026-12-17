// Package abr is the closed-loop adaptive bitrate controller used by the edge
// agent. It watches the live SRT uplink and steps the encoder bitrate down fast on
// Starlink degradation and back up slowly (with hysteresis) once the link is stable.
package abr

import (
	"fmt"
	"math"
	"sync"
	"time"
)

// Config tunes the controller. Zero values are replaced by defaults.
type Config struct {
	Enabled       bool          `json:"enabled"`
	MinKbps       int           `json:"min_kbps"`
	MaxKbps       int           `json:"max_kbps"`
	StepDownPct   float64       `json:"step_down_pct"`   // normal reduction (default 25%)
	SevereDownPct float64       `json:"severe_down_pct"` // reduction on drops / heavy loss (default 50%)
	StepUpPct     float64       `json:"step_up_pct"`     // increase per step (default 10%)
	StableFor     time.Duration `json:"stable_for"`      // clean time before ramping up (default 10 s)
	UpInterval    time.Duration `json:"up_interval"`     // min time between up steps (default 4 s)
	DownCooldown  time.Duration `json:"down_cooldown"`   // min time between down steps (default 2 s)
	LossPct       float64       `json:"loss_pct"`        // degraded at or above (default 2%)
	SevereLossPct float64       `json:"severe_loss_pct"` // severe at or above (default 8%)
	RTTSpikeMs    float64       `json:"rtt_spike_ms"`    // degraded when RTT exceeds baseline by this (default 80 ms)
	BufferFrac    float64       `json:"buffer_frac"`     // degraded when send buffer > frac x latency (default 0.5)
	HeadroomFrac  float64       `json:"headroom_frac"`   // degraded when send rate > frac x estimated bandwidth (default 0.9)
}

// WithDefaults fills zero fields.
func (c Config) WithDefaults() Config {
	def := func(v *float64, d float64) {
		if *v <= 0 {
			*v = d
		}
	}
	defd := func(v *time.Duration, d time.Duration) {
		if *v <= 0 {
			*v = d
		}
	}
	def(&c.StepDownPct, 25)
	def(&c.SevereDownPct, 50)
	def(&c.StepUpPct, 10)
	def(&c.LossPct, 2)
	def(&c.SevereLossPct, 8)
	def(&c.RTTSpikeMs, 80)
	def(&c.BufferFrac, 0.5)
	def(&c.HeadroomFrac, 0.9)
	defd(&c.StableFor, 10*time.Second)
	defd(&c.UpInterval, 4*time.Second)
	defd(&c.DownCooldown, 2*time.Second)
	if c.MinKbps <= 0 {
		c.MinKbps = 1500
	}
	if c.MaxKbps < c.MinKbps {
		c.MaxKbps = c.MinKbps
	}
	return c
}

// Input is one second of uplink measurements, as seen by the sender.
type Input struct {
	LossPct       float64
	RTTMs         float64
	SndBufMs      int
	LatencyMs     int
	SendMbps      float64
	BandwidthMbps float64
	Drops         int
}

// Decision is the controller output for one step.
type Decision struct {
	Kbps    int    `json:"kbps"`
	Changed bool   `json:"changed"`
	State   string `json:"state"`
	Reason  string `json:"reason"`
}

// Status is a snapshot for telemetry.
type Status struct {
	Enabled     bool    `json:"enabled"`
	CurrentKbps int     `json:"current_kbps"`
	MinKbps     int     `json:"min_kbps"`
	MaxKbps     int     `json:"max_kbps"`
	State       string  `json:"state"`
	LastReason  string  `json:"last_reason"`
	BaselineRTT float64 `json:"baseline_rtt_ms"`
	StepsDown   int     `json:"steps_down"`
	StepsUp     int     `json:"steps_up"`
}

// Controller is safe for concurrent use.
type Controller struct {
	mu          sync.Mutex
	cfg         Config
	cur         int
	baseline    float64
	lastDown    time.Time
	lastChange  time.Time
	stableSince time.Time
	state       string
	reason      string
	down, up    int
}

// New creates a controller starting at startKbps (clamped to min/max; 0 = max).
func New(cfg Config, startKbps int) *Controller {
	cfg = cfg.WithDefaults()
	c := &Controller{cfg: cfg, state: "holding"}
	if startKbps <= 0 {
		startKbps = cfg.MaxKbps
	}
	c.cur = clamp(startKbps, cfg.MinKbps, cfg.MaxKbps)
	return c
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// SetConfig updates limits live; the current bitrate is clamped into the new range.
func (c *Controller) SetConfig(cfg Config) (int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cfg = cfg.WithDefaults()
	n := clamp(c.cur, c.cfg.MinKbps, c.cfg.MaxKbps)
	changed := n != c.cur
	c.cur = n
	return n, changed
}

// Current returns the current target bitrate.
func (c *Controller) Current() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cur
}

// Status returns a telemetry snapshot.
func (c *Controller) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	return Status{Enabled: c.cfg.Enabled, CurrentKbps: c.cur, MinKbps: c.cfg.MinKbps, MaxKbps: c.cfg.MaxKbps,
		State: c.state, LastReason: c.reason, BaselineRTT: math.Round(c.baseline*10) / 10, StepsDown: c.down, StepsUp: c.up}
}

// Step feeds one second of stats and returns the decision.
func (c *Controller) Step(in Input, now time.Time) Decision {
	c.mu.Lock()
	defer c.mu.Unlock()
	cfg := c.cfg
	if in.RTTMs > 0 {
		if c.baseline == 0 || in.RTTMs < c.baseline {
			c.baseline = in.RTTMs
		} else {
			c.baseline += (in.RTTMs - c.baseline) * 0.01 // slow upward drift
		}
	}
	severe, degraded := "", ""
	switch {
	case in.Drops > 0:
		severe = fmt.Sprintf("%d packets dropped", in.Drops)
	case in.LossPct >= cfg.SevereLossPct:
		severe = fmt.Sprintf("loss %.1f%%", in.LossPct)
	case in.LatencyMs > 0 && float64(in.SndBufMs) > 0.8*float64(in.LatencyMs):
		severe = fmt.Sprintf("send buffer %d ms of %d ms", in.SndBufMs, in.LatencyMs)
	}
	switch {
	case severe != "":
	case in.LossPct >= cfg.LossPct:
		degraded = fmt.Sprintf("loss %.1f%%", in.LossPct)
	case c.baseline > 0 && in.RTTMs > c.baseline+cfg.RTTSpikeMs:
		degraded = fmt.Sprintf("RTT %.0f ms vs %.0f ms baseline", in.RTTMs, c.baseline)
	case in.LatencyMs > 0 && float64(in.SndBufMs) > cfg.BufferFrac*float64(in.LatencyMs):
		degraded = fmt.Sprintf("send buffer %d ms", in.SndBufMs)
	case in.BandwidthMbps > 0 && in.SendMbps > cfg.HeadroomFrac*in.BandwidthMbps:
		degraded = fmt.Sprintf("send %.1f Mbps near %.1f Mbps estimate", in.SendMbps, in.BandwidthMbps)
	}

	d := Decision{Kbps: c.cur}
	if !cfg.Enabled {
		c.state = "disabled"
		d.State = c.state
		return d
	}
	if severe != "" || degraded != "" {
		c.stableSince = time.Time{}
		pct, why := cfg.StepDownPct, degraded
		if severe != "" {
			pct, why = cfg.SevereDownPct, severe
		}
		if c.cur > cfg.MinKbps && now.Sub(c.lastDown) >= cfg.DownCooldown {
			n := clamp(int(float64(c.cur)*(1-pct/100)), cfg.MinKbps, cfg.MaxKbps)
			if n != c.cur {
				c.cur, c.lastDown, c.lastChange = n, now, now
				c.down++
				c.state, c.reason = "stepping_down", why
				d.Changed = true
			}
		} else if c.cur <= cfg.MinKbps {
			c.state, c.reason = "at_min", why
		}
		d.Kbps, d.State, d.Reason = c.cur, c.state, c.reason
		return d
	}
	if c.stableSince.IsZero() {
		c.stableSince = now
	}
	switch {
	case c.cur >= cfg.MaxKbps:
		c.state = "at_max"
	case now.Sub(c.stableSince) < cfg.StableFor:
		c.state = "holding"
	case now.Sub(c.lastChange) >= cfg.UpInterval:
		step := int(math.Max(float64(c.cur)*cfg.StepUpPct/100, 100))
		c.cur = clamp(c.cur+step, cfg.MinKbps, cfg.MaxKbps)
		c.lastChange = now
		c.up++
		c.state, c.reason = "recovering", fmt.Sprintf("stable %.0f s", now.Sub(c.stableSince).Seconds())
		d.Changed = true
	default:
		c.state = "recovering"
	}
	d.Kbps, d.State, d.Reason = c.cur, c.state, c.reason
	return d
}
