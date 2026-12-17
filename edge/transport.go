package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/surgepointprod/srt-relay/internal/control"
	"github.com/surgepointprod/srt-relay/internal/srt"
	"github.com/surgepointprod/srt-relay/internal/stats"
)

// LinkParams are the settings a connection is made with (changing any forces a reconnect).
type LinkParams struct {
	LatencyMs  int
	FEC        string
	OheadBWPct int
	WANMode    string
}

// Transport owns the edge's SRT connection to the relay with automatic reconnect.
type Transport struct {
	cfg   *Config
	links []WANLink // resolved
	mode  string    // publish | request
	srtla *SRTLA

	mu          sync.Mutex
	params      LinkParams
	sock        *srt.Socket
	group       string
	connectedAt time.Time
	reconnects  int
	connects    int
	lastErr     string
	members     []control.LinkStatus
	hist        *stats.History
	totals      stats.Totals
	gen         atomic.Int64
	sendDrops   atomic.Int64
	kick        chan struct{}
}

// NewTransport creates the transport; links must already be resolved.
func NewTransport(cfg *Config, links []WANLink, p LinkParams) *Transport {
	mode := "publish"
	if cfg.Role == "receiver" {
		mode = "request"
	}
	t := &Transport{cfg: cfg, links: links, mode: mode, params: p, hist: stats.NewHistory(120), kick: make(chan struct{}, 1)}
	return t
}

// Params returns the current link parameters.
func (t *Transport) Params() LinkParams {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.params
}

// Reconfigure applies new parameters; the connection is re-established if they changed.
func (t *Transport) Reconfigure(p LinkParams) bool {
	t.mu.Lock()
	changed := p != t.params
	t.params = p
	s := t.sock
	t.mu.Unlock()
	if changed && s != nil {
		log.Printf("srt: reconnecting with latency %d ms, fec %q, oheadbw %d%%, wan %s", p.LatencyMs, p.FEC, p.OheadBWPct, p.WANMode)
		s.Close()
	}
	return changed
}

func (t *Transport) options(p LinkParams, group bool) srt.Options {
	on := true
	user := t.cfg.ID
	o := srt.Options{
		LatencyMs:      p.LatencyMs,
		PeerIdleMs:     t.cfg.SRT.PeerIdleMs,
		ConnTimeoMs:    3000,
		PacketFilter:   p.FEC,
		Passphrase:     t.cfg.Passphrase,
		StreamID:       control.StreamID(t.cfg.Stream, t.mode, user),
		SndBuf:         t.cfg.SRT.SndBuf,
		RcvBuf:         t.cfg.SRT.RcvBuf,
		FC:             t.cfg.SRT.FC,
		OheadBWPct:     p.OheadBWPct,
		TSBPDMode:      &on,
		TooLatePktDrop: &on,
	}
	if group {
		// libsrt rejects SRTO_TSBPDMODE / SRTO_TLPKTDROP on groups ("removes live mode");
		// groups are always live mode with TSBPD and too-late drop on.
		o.TSBPDMode, o.TooLatePktDrop = nil, nil
		if p.WANMode == "broadcast" {
			o.PacketFilter = "" // libsrt 1.5.7: packet filter is not group-safe in broadcast groups
		}
		if p.WANMode == "backup" {
			o.GroupMinStableMs = t.cfg.WAN.MinStableMs
		}
	}
	return o
}

func (t *Transport) connect(p LinkParams) (*srt.Socket, string, error) {
	host, port := t.cfg.Relay.Host, t.cfg.Relay.SRTPort
	switch p.WANMode {
	case "broadcast", "backup":
		gt, _ := srt.ParseGroupType(p.WANMode)
		g, err := srt.NewGroup(gt)
		if err != nil {
			return nil, "", err
		}
		if err := g.Apply(t.options(p, true)); err != nil {
			g.Close()
			return nil, "", err
		}
		eps := make([]srt.Endpoint, len(t.links))
		for i, l := range t.links {
			w := l.Weight
			if w == 0 {
				w = len(t.links) - i // first link preferred in backup mode
			}
			eh, ep := host, port
			if l.Target != "" {
				if th, tp, err := net.SplitHostPort(l.Target); err == nil {
					eh = th
					ep, _ = strconv.Atoi(tp)
				}
			}
			eps[i] = srt.Endpoint{SourceIP: l.SourceIP, Host: eh, Port: ep, Weight: w}
		}
		if res, err := g.ConnectGroup(eps); err != nil {
			g.Close()
			return nil, "", fmt.Errorf("%v (members %+v)", err, res)
		}
		return g, p.WANMode, nil
	case "srtla":
		if t.srtla == nil {
			return nil, "", errors.New("srtla not started")
		}
		host, port = "127.0.0.1", t.cfg.WAN.SRTLA.LocalPort
	}
	s, err := srt.NewSocket()
	if err != nil {
		return nil, "", err
	}
	if err := s.Apply(t.options(p, false)); err != nil {
		s.Close()
		return nil, "", err
	}
	if p.WANMode == "single" && len(t.links) == 1 && t.links[0].SourceIP != "" {
		if err := s.Bind(t.links[0].SourceIP, 0); err != nil {
			s.Close()
			return nil, "", err
		}
	}
	if err := s.Connect(host, port); err != nil {
		s.Close()
		return nil, "", err
	}
	g := ""
	if p.WANMode == "srtla" {
		g = "srtla"
	}
	return s, g, nil
}

// Run keeps the connection up until ctx is cancelled. onConnect runs for each new connection
// (receivers use it to start their read loop) and must return when the socket breaks.
func (t *Transport) Run(ctx context.Context, onConnect func(s *srt.Socket)) {
	backoff := 250 * time.Millisecond
	for ctx.Err() == nil {
		p := t.Params()
		s, group, err := t.connect(p)
		if err != nil {
			t.mu.Lock()
			t.lastErr = err.Error()
			t.mu.Unlock()
			log.Printf("srt: connect %s:%d failed: %v", t.cfg.Relay.Host, t.cfg.Relay.SRTPort, err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			case <-t.kick:
			}
			if backoff < 2*time.Second {
				backoff *= 2
			}
			continue
		}
		backoff = 250 * time.Millisecond
		t.mu.Lock()
		t.sock, t.group, t.connectedAt, t.lastErr = s, group, time.Now(), ""
		if t.connects > 0 {
			t.reconnects++
		}
		t.connects++
		t.mu.Unlock()
		t.gen.Add(1)
		log.Printf("srt: connected to relay (%s, group %q, latency %d ms, fec %q)", t.mode, group, p.LatencyMs, s.PacketFilter())
		if onConnect != nil {
			go onConnect(s)
		}
		// Watch the socket state.
		for ctx.Err() == nil && alive(s) {
			time.Sleep(100 * time.Millisecond)
		}
		s.Close()
		t.mu.Lock()
		if t.sock == s {
			t.sock = nil
		}
		t.mu.Unlock()
		log.Printf("srt: connection lost")
	}
}

// Send sends one TS chunk (dropped if not connected).
func (t *Transport) Send(b []byte) {
	t.mu.Lock()
	s := t.sock
	t.mu.Unlock()
	if s == nil {
		t.sendDrops.Add(1)
		return
	}
	if _, err := s.Send(b); err != nil {
		t.sendDrops.Add(1)
		if !errors.Is(err, srt.ErrWouldBlock) {
			s.Close()
		}
	}
}

// Poll collects 1 s stats; returns the leg sample (sending side for senders).
func (t *Transport) Poll(now time.Time) (*stats.Sample, error) {
	t.mu.Lock()
	s, group := t.sock, t.group
	t.mu.Unlock()
	sending := t.mode == "publish"
	if s == nil {
		t.mu.Lock()
		t.members = nil
		t.mu.Unlock()
		return nil, errors.New("not connected")
	}
	var sample stats.Sample
	if group == "broadcast" || group == "backup" {
		ms, err := s.GroupMembers()
		if err != nil {
			return nil, err
		}
		var mss []stats.MemberSample
		var links []control.LinkStatus
		var tot stats.Totals
		for _, m := range ms {
			ls := control.LinkStatus{ID: m.ID, Local: m.Local, Peer: m.Peer, State: m.MemberState, Weight: m.Weight}
			ls.Iface = t.ifaceFor(m.Local)
			var smp *stats.Sample
			if st, err := srt.MemberSocket(m.ID).Bstats(true); err == nil {
				x := stats.FromStats(st, sending, now)
				smp = &x
				ls.Sample = smp
				mt := stats.TotalsFromStats(st, sending)
				tot.Packets = max(tot.Packets, mt.Packets)
				tot.Bytes = max(tot.Bytes, mt.Bytes)
				tot.Lost += mt.Lost
				tot.Retrans += mt.Retrans
				tot.NAKs += mt.NAKs
				tot.Dropped += mt.Dropped
			}
			mss = append(mss, stats.MemberSample{State: m.MemberState, Active: smp != nil && smp.Packets > 0, Sample: smp})
			links = append(links, ls)
		}
		// Links that are configured but not (yet) members.
		for _, l := range t.links {
			found := false
			for _, x := range links {
				if strings.HasPrefix(x.Local, l.SourceIP+":") {
					found = true
				}
			}
			if !found {
				links = append(links, control.LinkStatus{Iface: l.Iface, Local: l.SourceIP, State: "down", Weight: l.Weight})
			}
		}
		agg, ok := stats.Aggregate(group, mss, sending, now)
		t.mu.Lock()
		t.members, t.totals = links, tot
		t.mu.Unlock()
		if !ok {
			return nil, errors.New("no live member")
		}
		sample = agg
	} else {
		st, err := s.Bstats(true)
		if err != nil {
			return nil, err
		}
		sample = stats.FromStats(st, sending, now)
		var links []control.LinkStatus
		if group == "srtla" {
			for _, l := range t.links {
				links = append(links, control.LinkStatus{Iface: l.Iface, Local: l.SourceIP, State: "srtla", Weight: l.Weight})
			}
		}
		t.mu.Lock()
		t.totals = stats.TotalsFromStats(st, sending)
		t.members = links
		t.mu.Unlock()
	}
	sample = t.hist.Add(sample)
	return &sample, nil
}

func (t *Transport) ifaceFor(local string) string {
	for _, l := range t.links {
		if strings.HasPrefix(local, l.SourceIP+":") {
			return l.Iface
		}
	}
	return ""
}

// Status returns telemetry.
func (t *Transport) Status() control.SRTStatus {
	t.mu.Lock()
	defer t.mu.Unlock()
	st := control.SRTStatus{Relay: fmt.Sprintf("%s:%d", t.cfg.Relay.Host, t.cfg.Relay.SRTPort), LatencyMs: t.params.LatencyMs,
		Reconnects: t.reconnects, LastError: t.lastErr, Totals: t.totals, Group: t.group, Members: t.members, WANLinks: max(1, len(t.links))}
	if t.sock != nil {
		st.Connected = true
		st.State = t.sock.State()
		st.FEC = t.sock.PacketFilter()
		st.Encrypted = t.cfg.Passphrase != ""
		st.ConnectedAt = t.connectedAt.UnixMilli()
		if t.group == "broadcast" || t.group == "backup" {
			st.FEC = ""
			if t.group == "backup" {
				st.FEC = t.params.FEC
			}
		}
	} else {
		st.State = "disconnected"
	}
	if s, ok := t.hist.Latest(); ok && st.Connected {
		st.Sample = &s
	}
	return st
}

// ---- SRTLA ----

// SRTLA wraps a BELABOX srtla_send process bonding several WAN links.
type SRTLA struct {
	cfg   *Config
	links []WANLink
	cmd   *exec.Cmd
	mu    sync.Mutex
}

// WriteIPsFile writes one source IP per line (srtla_send reloads it on SIGHUP).
func WriteIPsFile(path string, links []WANLink) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	var b strings.Builder
	for _, l := range links {
		b.WriteString(l.SourceIP + "\n")
	}
	return os.WriteFile(path, []byte(b.String()), 0o644)
}

// SRTLAArgs returns the srtla_send command line.
func SRTLAArgs(cfg *Config) []string {
	return []string{fmt.Sprint(cfg.WAN.SRTLA.LocalPort), cfg.Relay.Host, fmt.Sprint(cfg.Relay.SRTLAPort), cfg.WAN.SRTLA.IPsFile}
}

// StartSRTLA launches and supervises srtla_send.
func StartSRTLA(ctx context.Context, cfg *Config, links []WANLink) (*SRTLA, error) {
	if err := WriteIPsFile(cfg.WAN.SRTLA.IPsFile, links); err != nil {
		return nil, err
	}
	if _, err := exec.LookPath(cfg.WAN.SRTLA.Binary); err != nil {
		return nil, fmt.Errorf("srtla mode needs %s (BELABOX srtla) installed: %w", cfg.WAN.SRTLA.Binary, err)
	}
	s := &SRTLA{cfg: cfg, links: links}
	go func() {
		for ctx.Err() == nil {
			cmd := exec.CommandContext(ctx, cfg.WAN.SRTLA.Binary, SRTLAArgs(cfg)...)
			cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
			s.mu.Lock()
			s.cmd = cmd
			s.mu.Unlock()
			log.Printf("srtla: %s %s", cfg.WAN.SRTLA.Binary, strings.Join(SRTLAArgs(cfg), " "))
			if err := cmd.Run(); err != nil && ctx.Err() == nil {
				log.Printf("srtla_send exited: %v", err)
			}
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		}
	}()
	time.Sleep(300 * time.Millisecond)
	return s, nil
}

// alive reports whether a socket (or any member of a group) is still connected.
func alive(s *srt.Socket) bool {
	if !s.IsGroup() {
		return s.State() == "connected"
	}
	ms, err := s.GroupMembers()
	if err != nil {
		return false
	}
	for _, m := range ms {
		if m.SockState == "connected" {
			return true
		}
	}
	return false
}
