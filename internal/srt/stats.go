package srt

/*
#cgo CFLAGS: -I/usr/local/include
#include <srt/srt.h>
*/
import "C"

// Stats is a copy of the libsrt SRT_TRACEBSTATS fields used by the relay and edge.
// Interval fields ("Int") cover the period since the previous Bstats(clear=true) call.
type Stats struct {
	MsTimeStamp int64 `json:"ms_timestamp"`

	PktSentTotal            int64  `json:"pkt_sent_total"`
	PktRecvTotal            int64  `json:"pkt_recv_total"`
	PktSndLossTotal         int    `json:"pkt_snd_loss_total"`
	PktRcvLossTotal         int    `json:"pkt_rcv_loss_total"`
	PktRetransTotal         int    `json:"pkt_retrans_total"`
	PktSentNAKTotal         int    `json:"pkt_sent_nak_total"`
	PktRecvNAKTotal         int    `json:"pkt_recv_nak_total"`
	PktSndDropTotal         int    `json:"pkt_snd_drop_total"`
	PktRcvDropTotal         int    `json:"pkt_rcv_drop_total"`
	PktRcvUndecryptTotal    int    `json:"pkt_rcv_undecrypt_total"`
	ByteSentTotal           uint64 `json:"byte_sent_total"`
	ByteRecvTotal           uint64 `json:"byte_recv_total"`
	PktSndFilterExtraTotal  int    `json:"pkt_snd_filter_extra_total"`
	PktRcvFilterExtraTotal  int    `json:"pkt_rcv_filter_extra_total"`
	PktRcvFilterSupplyTotal int    `json:"pkt_rcv_filter_supply_total"`
	PktRcvFilterLossTotal   int    `json:"pkt_rcv_filter_loss_total"`

	PktSent            int64   `json:"pkt_sent"`
	PktRecv            int64   `json:"pkt_recv"`
	PktSentUnique      int64   `json:"pkt_sent_unique"`
	PktRecvUnique      int64   `json:"pkt_recv_unique"`
	PktSndLoss         int     `json:"pkt_snd_loss"`
	PktRcvLoss         int     `json:"pkt_rcv_loss"`
	PktRetrans         int     `json:"pkt_retrans"`
	PktRcvRetrans      int     `json:"pkt_rcv_retrans"`
	PktSentNAK         int     `json:"pkt_sent_nak"`
	PktRecvNAK         int     `json:"pkt_recv_nak"`
	PktSndDrop         int     `json:"pkt_snd_drop"`
	PktRcvDrop         int     `json:"pkt_rcv_drop"`
	PktRcvBelated      int64   `json:"pkt_rcv_belated"`
	PktSndFilterExtra  int     `json:"pkt_snd_filter_extra"`
	PktRcvFilterExtra  int     `json:"pkt_rcv_filter_extra"`
	PktRcvFilterSupply int     `json:"pkt_rcv_filter_supply"`
	PktRcvFilterLoss   int     `json:"pkt_rcv_filter_loss"`
	MbpsSendRate       float64 `json:"mbps_send_rate"`
	MbpsRecvRate       float64 `json:"mbps_recv_rate"`

	MsRTT               float64 `json:"ms_rtt"`
	MbpsBandwidth       float64 `json:"mbps_bandwidth"`
	MbpsMaxBW           float64 `json:"mbps_max_bw"`
	PktFlightSize       int     `json:"pkt_flight_size"`
	PktFlowWindow       int     `json:"pkt_flow_window"`
	PktCongestionWindow int     `json:"pkt_congestion_window"`
	ByteAvailSndBuf     int     `json:"byte_avail_snd_buf"`
	ByteAvailRcvBuf     int     `json:"byte_avail_rcv_buf"`
	PktSndBuf           int     `json:"pkt_snd_buf"`
	ByteSndBuf          int     `json:"byte_snd_buf"`
	MsSndBuf            int     `json:"ms_snd_buf"`
	MsSndTsbPdDelay     int     `json:"ms_snd_tsbpd_delay"`
	PktRcvBuf           int     `json:"pkt_rcv_buf"`
	ByteRcvBuf          int     `json:"byte_rcv_buf"`
	MsRcvBuf            int     `json:"ms_rcv_buf"`
	MsRcvTsbPdDelay     int     `json:"ms_rcv_tsbpd_delay"`
	PktReorderTolerance int     `json:"pkt_reorder_tolerance"`
}

// Bstats calls srt_bstats. With clear=true the interval counters restart.
func (s *Socket) Bstats(clear bool) (Stats, error) {
	var p C.SRT_TRACEBSTATS
	c := C.int(0)
	if clear {
		c = 1
	}
	if C.srt_bstats(s.s, &p, c) < 0 {
		return Stats{}, lastErr("bstats")
	}
	return Stats{
		MsTimeStamp: int64(p.msTimeStamp),

		PktSentTotal: int64(p.pktSentTotal), PktRecvTotal: int64(p.pktRecvTotal),
		PktSndLossTotal: int(p.pktSndLossTotal), PktRcvLossTotal: int(p.pktRcvLossTotal),
		PktRetransTotal: int(p.pktRetransTotal),
		PktSentNAKTotal: int(p.pktSentNAKTotal), PktRecvNAKTotal: int(p.pktRecvNAKTotal),
		PktSndDropTotal: int(p.pktSndDropTotal), PktRcvDropTotal: int(p.pktRcvDropTotal),
		PktRcvUndecryptTotal: int(p.pktRcvUndecryptTotal),
		ByteSentTotal:        uint64(p.byteSentTotal), ByteRecvTotal: uint64(p.byteRecvTotal),
		PktSndFilterExtraTotal: int(p.pktSndFilterExtraTotal), PktRcvFilterExtraTotal: int(p.pktRcvFilterExtraTotal),
		PktRcvFilterSupplyTotal: int(p.pktRcvFilterSupplyTotal), PktRcvFilterLossTotal: int(p.pktRcvFilterLossTotal),

		PktSent: int64(p.pktSent), PktRecv: int64(p.pktRecv),
		PktSentUnique: int64(p.pktSentUnique), PktRecvUnique: int64(p.pktRecvUnique),
		PktSndLoss: int(p.pktSndLoss), PktRcvLoss: int(p.pktRcvLoss),
		PktRetrans: int(p.pktRetrans), PktRcvRetrans: int(p.pktRcvRetrans),
		PktSentNAK: int(p.pktSentNAK), PktRecvNAK: int(p.pktRecvNAK),
		PktSndDrop: int(p.pktSndDrop), PktRcvDrop: int(p.pktRcvDrop),
		PktRcvBelated:     int64(p.pktRcvBelated),
		PktSndFilterExtra: int(p.pktSndFilterExtra), PktRcvFilterExtra: int(p.pktRcvFilterExtra),
		PktRcvFilterSupply: int(p.pktRcvFilterSupply), PktRcvFilterLoss: int(p.pktRcvFilterLoss),
		MbpsSendRate: float64(p.mbpsSendRate), MbpsRecvRate: float64(p.mbpsRecvRate),

		MsRTT: float64(p.msRTT), MbpsBandwidth: float64(p.mbpsBandwidth), MbpsMaxBW: float64(p.mbpsMaxBW),
		PktFlightSize: int(p.pktFlightSize), PktFlowWindow: int(p.pktFlowWindow), PktCongestionWindow: int(p.pktCongestionWindow),
		ByteAvailSndBuf: int(p.byteAvailSndBuf), ByteAvailRcvBuf: int(p.byteAvailRcvBuf),
		PktSndBuf: int(p.pktSndBuf), ByteSndBuf: int(p.byteSndBuf), MsSndBuf: int(p.msSndBuf), MsSndTsbPdDelay: int(p.msSndTsbPdDelay),
		PktRcvBuf: int(p.pktRcvBuf), ByteRcvBuf: int(p.byteRcvBuf), MsRcvBuf: int(p.msRcvBuf), MsRcvTsbPdDelay: int(p.msRcvTsbPdDelay),
		PktReorderTolerance: int(p.pktReorderTolerance),
	}, nil
}
