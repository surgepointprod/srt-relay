package stats

import (
	"math"
	"time"
)

// MemberSample is one socket-group member's latest sample.
type MemberSample struct {
	State  string // running | idle | pending | broken
	Active bool   // carried media in the last interval
	Sample *Sample
}

// Aggregate combines group-member samples into one leg sample.
// broadcast: best-of (each packet only has to make it over one link): min RTT/loss/drops, max bitrate, summed estimated bandwidth.
// backup: the active member.
func Aggregate(group string, ms []MemberSample, sending bool, now time.Time) (Sample, bool) {
	var live []Sample
	for _, m := range ms {
		if m.Sample == nil {
			continue
		}
		if group == "backup" {
			if m.State == "running" || m.Active {
				return *m.Sample, true
			}
			continue
		}
		if m.State == "running" || m.State == "idle" {
			live = append(live, *m.Sample)
		}
	}
	if len(live) == 0 {
		return Sample{}, false
	}
	a := Sample{T: now.UnixMilli(), Sending: sending, RTTMs: math.MaxFloat64, LossPct: math.MaxFloat64, DropPkts: math.MaxInt32}
	for _, x := range live {
		a.RTTMs = math.Min(a.RTTMs, x.RTTMs)
		a.LossPct = math.Min(a.LossPct, x.LossPct)
		if x.DropPkts < a.DropPkts {
			a.DropPkts = x.DropPkts
		}
		a.BitrateMbps = math.Max(a.BitrateMbps, x.BitrateMbps)
		a.EstBandwidthMbps += x.EstBandwidthMbps
		a.LostPkts += x.LostPkts
		a.RetransPkts += x.RetransPkts
		a.NAKs += x.NAKs
		a.FECRecovered += x.FECRecovered
		a.FECUncovered += x.FECUncovered
		a.FECExtra += x.FECExtra
		if x.BufferMs > a.BufferMs {
			a.BufferMs, a.BufferBytes, a.BufferPkts = x.BufferMs, x.BufferBytes, x.BufferPkts
		}
		a.FlightPkts = max(a.FlightPkts, x.FlightPkts)
		a.LatencyMs = max(a.LatencyMs, x.LatencyMs)
		a.Packets = max(a.Packets, x.Packets)
		a.Undecrypt = max(a.Undecrypt, x.Undecrypt)
	}
	return a, true
}
