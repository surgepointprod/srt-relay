package optimizer

import (
	"strings"
	"testing"

	"github.com/surgepointprod/srt-relay/internal/stats"
)

func gen(n int, f func(i int) stats.Sample) []stats.Sample {
	out := make([]stats.Sample, n)
	for i := range out {
		out[i] = f(i)
	}
	return out
}

var bal = Context{Profile: Balanced}

func TestIdleUntilEnoughSamples(t *testing.T) {
	a := Analyze("uplink", gen(3, func(int) stats.Sample { return stats.Sample{BitrateMbps: 5, RTTMs: 40} }), Context{})
	if a.Health != "idle" || a.Grade != "" {
		t.Fatalf("%+v", a)
	}
}

func TestDefaultProfileIsUltraLowLatency(t *testing.T) {
	if DefaultProfile != UltraLowLatency {
		t.Fatal(DefaultProfile)
	}
	p, ok := Preset(UltraLowLatency)
	if !ok || p.LatencyMs > 120 || !strings.Contains(p.FEC, "arq:always") || !strings.Contains(p.FEC, "layout:staircase") {
		t.Fatalf("%+v", p)
	}
	for _, id := range []string{Balanced, HighResilience, Emergency} {
		if _, ok := Preset(id); !ok {
			t.Fatalf("missing preset %s", id)
		}
	}
}

func clean(i int) stats.Sample {
	return stats.Sample{RTTMs: 38 + float64(i%3), BitrateMbps: 8, EstBandwidthMbps: 60, LossPct: 0.05, BufferMs: 110, LatencyMs: 120, Packets: 760}
}

func TestULLCleanPathTracksRTT(t *testing.T) {
	a := Analyze("uplink", gen(30, clean), Context{})
	if a.Grade != "A" || a.Health != "good" {
		t.Fatalf("graded %s/%s issues=%+v", a.Grade, a.Health, a.Issues)
	}
	// p95 RTT 40 ms -> 2.5x + jitter ~= 101 -> 110 ms (rounded to 10)
	if a.Rec.LatencyMs < 100 || a.Rec.LatencyMs > 120 || a.Rec.Profile != UltraLowLatency || a.Rec.Preset != UltraLowLatency {
		t.Fatalf("rec %+v", a.Rec)
	}
	if a.Rec.FEC != "" || a.Rec.MultiWAN != "single" {
		t.Fatalf("clean path should be ARQ only, single WAN: %+v", a.Rec)
	}
}

func TestULLFloorAndLowDelayFEC(t *testing.T) {
	s := gen(30, func(i int) stats.Sample {
		x := stats.Sample{RTTMs: 20, BitrateMbps: 8, LossPct: 0.2, RetransPkts: 3, BufferMs: 80, LatencyMs: 80, Packets: 760}
		if i%15 == 12 {
			x.LossPct = 6
		}
		return x
	})
	a := Analyze("uplink", s, Context{Profile: UltraLowLatency})
	if a.Rec.LatencyMs != ULLMinLatencyMs {
		t.Fatalf("latency %d, want floor %d", a.Rec.LatencyMs, ULLMinLatencyMs)
	}
	if a.Rec.FECCols != 8 || a.Rec.FECRows != 4 || !strings.Contains(a.Rec.FEC, "arq:always") {
		t.Fatalf("%+v", a.Rec)
	}
	// 32 packets at 760 pkt/s = ~42 ms worst case column span.
	if a.Rec.FECRecoveryMs <= 0 || a.Rec.FECRecoveryMs > 60 {
		t.Fatalf("recovery %v", a.Rec.FECRecoveryMs)
	}
}

func TestULLMultiWANRecommendsBroadcastWithoutFEC(t *testing.T) {
	s := gen(30, func(i int) stats.Sample {
		x := clean(i)
		if i%15 == 12 {
			x.LossPct, x.RTTMs = 9, 150
		}
		return x
	})
	a := Analyze("uplink", s, Context{WANLinks: 2})
	if a.Rec.MultiWAN != "broadcast" || a.Rec.FEC != "" {
		t.Fatalf("%+v", a.Rec)
	}
	single := Analyze("uplink", s, Context{WANLinks: 1})
	if single.Rec.MultiWAN != "single" || single.Rec.FEC == "" {
		t.Fatalf("%+v", single.Rec)
	}
}

func TestBalancedHandoffBursts(t *testing.T) {
	s := gen(30, func(i int) stats.Sample {
		x := stats.Sample{RTTMs: 45, BitrateMbps: 8, EstBandwidthMbps: 40, LossPct: 0.1, BufferMs: 1000, LatencyMs: 1000, RetransPkts: 2}
		if i%15 == 12 {
			x.RTTMs, x.LossPct, x.RetransPkts = 160, 9, 60
		}
		return x
	})
	a := Analyze("uplink", s, bal)
	if !hasIssue(a, "handoff_bursts") || !hasIssue(a, "high_jitter") {
		t.Fatalf("issues %+v", a.Issues)
	}
	if a.Rec.FECCols != 10 || a.Rec.FECRows != 10 || !strings.Contains(a.Rec.FEC, "arq:onreq") {
		t.Fatalf("fec rec %+v", a.Rec)
	}
	if a.Rec.Preset != HighResilience || a.Rec.LatencyMs < 4*160 {
		t.Fatalf("rec %+v", a.Rec)
	}
}

func TestDropsAndBufferPressureDownlink(t *testing.T) {
	s := gen(20, func(i int) stats.Sample {
		return stats.Sample{Sending: true, RTTMs: 120, BitrateMbps: 9, EstBandwidthMbps: 10, LossPct: 8, DropPkts: 5, BufferMs: 450, LatencyMs: 500}
	})
	a := Analyze("downlink", s, bal)
	for _, c := range []string{"unrecovered_loss", "sustained_loss", "bandwidth_saturation", "buffer_pressure"} {
		if !hasIssue(a, c) {
			t.Fatalf("missing %s in %+v", c, a.Issues)
		}
	}
	if a.Health != "crit" || a.Rec.Preset != Emergency || a.Rec.FECCols != 5 {
		t.Fatalf("health %s rec %+v", a.Health, a.Rec)
	}
	if a.Rec.LatencyMs < 750 || a.Rec.MaxBitrateKbps <= 0 || a.Rec.MaxBitrateKbps > 7000 {
		t.Fatalf("%+v", a.Rec)
	}
}

func TestLatencyBelowRTT(t *testing.T) {
	s := gen(10, func(i int) stats.Sample {
		return stats.Sample{RTTMs: 90, BitrateMbps: 5, BufferMs: 100, LatencyMs: 120}
	})
	if a := Analyze("uplink", s, Context{}); !hasIssue(a, "latency_below_rtt") {
		t.Fatalf("%+v", a.Issues)
	}
}

func TestStalled(t *testing.T) {
	s := gen(10, func(i int) stats.Sample {
		if i > 5 {
			return stats.Sample{RTTMs: 40}
		}
		return stats.Sample{RTTMs: 40, BitrateMbps: 5, BufferMs: 500, LatencyMs: 500}
	})
	if a := Analyze("uplink", s, bal); !hasIssue(a, "no_data") {
		t.Fatalf("%+v", a.Issues)
	}
}

func TestFECHelpers(t *testing.T) {
	if FEC(10, 5, "onreq") != "fec,cols:10,rows:5,layout:staircase,arq:onreq" || FEC(10, 1, "always") != "fec,cols:10,rows:1,arq:always" {
		t.Fatal(FEC(10, 5, "onreq"))
	}
	c, r := ParseFEC("fec,cols:8,rows:6,layout:staircase,arq:onreq")
	if c != 8 || r != 6 {
		t.Fatal(c, r)
	}
	if FECOverhead(10, 5) != 30 || FECOverhead(20, 1) != 5 || FECOverhead(0, 0) != 0 {
		t.Fatal(FECOverhead(10, 5), FECOverhead(20, 1))
	}
	if p, ok := Preset(HighResilience); !ok || p.FECOverPct != 20 {
		t.Fatalf("%+v", p)
	}
}

func hasIssue(a Analysis, code string) bool {
	for _, i := range a.Issues {
		if i.Code == code {
			return true
		}
	}
	return false
}
