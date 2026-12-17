package stats

import (
	"math"
	"testing"
	"time"

	"github.com/surgepointprod/srt-relay/internal/srt"
)

func TestFromStatsReceiving(t *testing.T) {
	st := srt.Stats{MsRTT: 42, MbpsRecvRate: 8.5, MbpsBandwidth: 40, PktRecvUnique: 950, PktRcvLoss: 50,
		PktRcvRetrans: 45, PktSentNAK: 12, PktRcvDrop: 3, PktRcvFilterSupply: 7, MsRcvBuf: 480, ByteRcvBuf: 600000, MsRcvTsbPdDelay: 500}
	s := FromStats(st, false, time.UnixMilli(1000))
	if s.LossPct != 5 {
		t.Fatalf("loss pct = %v, want 5", s.LossPct)
	}
	if s.BitrateMbps != 8.5 || s.RetransPkts != 45 || s.NAKs != 12 || s.DropPkts != 3 || s.FECRecovered != 7 || s.BufferMs != 480 || s.LatencyMs != 500 {
		t.Fatalf("bad mapping: %+v", s)
	}
}

func TestFromStatsSending(t *testing.T) {
	st := srt.Stats{MsRTT: 30, MbpsSendRate: 6, PktSentUnique: 500, PktSndLoss: 10, PktRetrans: 12, PktRecvNAK: 4, PktSndDrop: 1, MsSndBuf: 90, MsSndTsbPdDelay: 800}
	s := FromStats(st, true, time.Now())
	if s.LossPct != 2 || s.RetransPkts != 12 || s.NAKs != 4 || s.DropPkts != 1 || s.BufferMs != 90 || s.LatencyMs != 800 {
		t.Fatalf("bad mapping: %+v", s)
	}
}

func TestHistoryJitterAndCap(t *testing.T) {
	h := NewHistory(5)
	for i, r := range []float64{20, 40, 20, 40, 20, 40, 20} {
		h.Add(Sample{T: int64(i), RTTMs: r})
	}
	if h.Len() != 5 {
		t.Fatalf("len=%d", h.Len())
	}
	l, _ := h.Latest()
	if math.Abs(l.RTTVarMs-10) > 0.6 {
		t.Fatalf("rtt var %v", l.RTTVarMs)
	}
	if got := h.Last(2); len(got) != 2 || got[1].T != 6 {
		t.Fatalf("last: %+v", got)
	}
}

func TestPercentile(t *testing.T) {
	v := []float64{5, 1, 4, 2, 3, 10, 9, 8, 7, 6}
	if Percentile(v, 95) != 10 || Percentile(v, 50) != 5 {
		t.Fatalf("p95=%v p50=%v", Percentile(v, 95), Percentile(v, 50))
	}
}

func TestAggregateBroadcastBestOf(t *testing.T) {
	a := &Sample{RTTMs: 40, LossPct: 8, DropPkts: 3, BitrateMbps: 8, EstBandwidthMbps: 20, RetransPkts: 30, Packets: 700, LatencyMs: 120}
	b := &Sample{RTTMs: 60, LossPct: 0.5, DropPkts: 0, BitrateMbps: 8, EstBandwidthMbps: 30, RetransPkts: 2, Packets: 700, LatencyMs: 120}
	s, ok := Aggregate("broadcast", []MemberSample{{State: "running", Sample: a}, {State: "running", Sample: b}}, true, time.Now())
	if !ok || s.RTTMs != 40 || s.LossPct != 0.5 || s.DropPkts != 0 || s.EstBandwidthMbps != 50 || s.RetransPkts != 32 {
		t.Fatalf("%+v", s)
	}
	s, ok = Aggregate("backup", []MemberSample{{State: "idle", Sample: a}, {State: "idle", Active: true, Sample: b}}, false, time.Now())
	if !ok || s.RTTMs != 60 {
		t.Fatalf("backup %+v", s)
	}
	if _, ok := Aggregate("broadcast", []MemberSample{{State: "broken", Sample: a}}, true, time.Now()); ok {
		t.Fatal("broken member used")
	}
}
