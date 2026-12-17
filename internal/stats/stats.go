// Package stats turns raw libsrt SRT_TRACEBSTATS into per-leg 1-second samples.
package stats

import (
	"math"
	"sync"
	"time"

	"github.com/surgepointprod/srt-relay/internal/srt"
)

// Sample is one 1-second measurement of one SRT leg, as seen from the local end.
// Sending=true means this end transmits (relay->decoder downlink, or edge->relay uplink at the edge);
// Sending=false means this end receives (edge->relay uplink measured at the relay).
type Sample struct {
	T                int64   `json:"t"`
	Sending          bool    `json:"sending"`
	RTTMs            float64 `json:"rtt_ms"`
	RTTVarMs         float64 `json:"rtt_var_ms"`
	BitrateMbps      float64 `json:"bitrate_mbps"`
	EstBandwidthMbps float64 `json:"est_bw_mbps"`
	LossPct          float64 `json:"loss_pct"`
	LostPkts         int     `json:"lost_pkts"`
	RetransPkts      int     `json:"retrans_pkts"`
	NAKs             int     `json:"naks"`
	DropPkts         int     `json:"drop_pkts"`
	FECRecovered     int     `json:"fec_recovered"`
	FECUncovered     int     `json:"fec_uncovered"`
	FECExtra         int     `json:"fec_extra"`
	BufferMs         int     `json:"buffer_ms"`
	BufferBytes      int     `json:"buffer_bytes"`
	BufferPkts       int     `json:"buffer_pkts"`
	FlightPkts       int     `json:"flight_pkts"`
	LatencyMs        int     `json:"latency_ms"`
	Packets          int64   `json:"packets"`
	Undecrypt        int     `json:"undecrypt"`
}

// Totals are cumulative counters for the life of the connection.
type Totals struct {
	Packets      int64  `json:"packets"`
	Bytes        uint64 `json:"bytes"`
	Lost         int    `json:"lost"`
	Retrans      int    `json:"retrans"`
	NAKs         int    `json:"naks"`
	Dropped      int    `json:"dropped"`
	FECRecovered int    `json:"fec_recovered"`
	FECUncovered int    `json:"fec_uncovered"`
	Undecrypt    int    `json:"undecrypt"`
}

// FromStats converts an interval bstats snapshot to a Sample.
func FromStats(st srt.Stats, sending bool, now time.Time) Sample {
	s := Sample{T: now.UnixMilli(), Sending: sending, RTTMs: st.MsRTT, EstBandwidthMbps: st.MbpsBandwidth, FlightPkts: st.PktFlightSize}
	if sending {
		s.BitrateMbps = st.MbpsSendRate
		s.LostPkts = st.PktSndLoss
		s.RetransPkts = st.PktRetrans
		s.NAKs = st.PktRecvNAK
		s.DropPkts = st.PktSndDrop
		s.FECExtra = st.PktSndFilterExtra
		s.BufferMs, s.BufferBytes, s.BufferPkts = st.MsSndBuf, st.ByteSndBuf, st.PktSndBuf
		s.LatencyMs = st.MsSndTsbPdDelay
		s.Packets = st.PktSentUnique
		if s.Packets > 0 {
			s.LossPct = 100 * float64(st.PktSndLoss) / float64(s.Packets)
		}
	} else {
		s.BitrateMbps = st.MbpsRecvRate
		s.LostPkts = st.PktRcvLoss
		s.RetransPkts = st.PktRcvRetrans
		s.NAKs = st.PktSentNAK
		s.DropPkts = st.PktRcvDrop
		s.FECRecovered = st.PktRcvFilterSupply
		s.FECUncovered = st.PktRcvFilterLoss
		s.FECExtra = st.PktRcvFilterExtra
		s.BufferMs, s.BufferBytes, s.BufferPkts = st.MsRcvBuf, st.ByteRcvBuf, st.PktRcvBuf
		s.LatencyMs = st.MsRcvTsbPdDelay
		s.Packets = st.PktRecvUnique
		s.Undecrypt = st.PktRcvUndecryptTotal
		den := float64(st.PktRecvUnique) + float64(st.PktRcvLoss)
		if den > 0 {
			s.LossPct = 100 * float64(st.PktRcvLoss) / den
		}
	}
	if s.LossPct > 100 {
		s.LossPct = 100
	}
	return s
}

// TotalsFromStats extracts life-time totals.
func TotalsFromStats(st srt.Stats, sending bool) Totals {
	if sending {
		return Totals{Packets: st.PktSentTotal, Bytes: st.ByteSentTotal, Lost: st.PktSndLossTotal, Retrans: st.PktRetransTotal,
			NAKs: st.PktRecvNAKTotal, Dropped: st.PktSndDropTotal}
	}
	return Totals{Packets: st.PktRecvTotal, Bytes: st.ByteRecvTotal, Lost: st.PktRcvLossTotal,
		NAKs: st.PktSentNAKTotal, Dropped: st.PktRcvDropTotal, FECRecovered: st.PktRcvFilterSupplyTotal,
		FECUncovered: st.PktRcvFilterLossTotal, Undecrypt: st.PktRcvUndecryptTotal}
}

// History is a bounded, concurrency-safe ring of samples. It fills in RTT variance.
type History struct {
	mu   sync.RWMutex
	cap  int
	data []Sample
}

// NewHistory creates a history keeping at most n samples.
func NewHistory(n int) *History { return &History{cap: n} }

// JitterWindow is the number of samples used for the RTT variance (standard deviation).
const JitterWindow = 10

// Add appends a sample, computing RTTVarMs over the last JitterWindow samples.
func (h *History) Add(s Sample) Sample {
	h.mu.Lock()
	defer h.mu.Unlock()
	start := len(h.data) - (JitterWindow - 1)
	if start < 0 {
		start = 0
	}
	vals := make([]float64, 0, JitterWindow)
	for _, x := range h.data[start:] {
		vals = append(vals, x.RTTMs)
	}
	vals = append(vals, s.RTTMs)
	s.RTTVarMs = StdDev(vals)
	h.data = append(h.data, s)
	if len(h.data) > h.cap {
		h.data = append([]Sample(nil), h.data[len(h.data)-h.cap:]...)
	}
	return s
}

// Last returns up to n most recent samples (oldest first).
func (h *History) Last(n int) []Sample {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if n <= 0 || n > len(h.data) {
		n = len(h.data)
	}
	return append([]Sample(nil), h.data[len(h.data)-n:]...)
}

// Latest returns the most recent sample.
func (h *History) Latest() (Sample, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if len(h.data) == 0 {
		return Sample{}, false
	}
	return h.data[len(h.data)-1], true
}

// Len returns the number of stored samples.
func (h *History) Len() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.data)
}

// StdDev returns the population standard deviation.
func StdDev(v []float64) float64 {
	if len(v) < 2 {
		return 0
	}
	m := Mean(v)
	var ss float64
	for _, x := range v {
		ss += (x - m) * (x - m)
	}
	return math.Sqrt(ss / float64(len(v)))
}

// Mean returns the arithmetic mean.
func Mean(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	var s float64
	for _, x := range v {
		s += x
	}
	return s / float64(len(v))
}

// Percentile returns the p-th percentile (0..100) using nearest-rank.
func Percentile(v []float64, p float64) float64 {
	if len(v) == 0 {
		return 0
	}
	c := append([]float64(nil), v...)
	for i := 1; i < len(c); i++ {
		for j := i; j > 0 && c[j] < c[j-1]; j-- {
			c[j], c[j-1] = c[j-1], c[j]
		}
	}
	rank := int(math.Ceil(p/100*float64(len(c)))) - 1
	if rank < 0 {
		rank = 0
	}
	if rank >= len(c) {
		rank = len(c) - 1
	}
	return c[rank]
}
