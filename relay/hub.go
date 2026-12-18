package main

import (
	"errors"
	"fmt"
	"log"
	"math"
	"regexp"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/surgepointprod/srt-relay/internal/control"
	"github.com/surgepointprod/srt-relay/internal/optimizer"
	"github.com/surgepointprod/srt-relay/internal/srt"
	"github.com/surgepointprod/srt-relay/internal/stats"
)

const maxPayload = 1500

// HistoryLen is how many 1 s samples each connection keeps (5 minutes).
const HistoryLen = 300

// FixedPortMin and FixedPortMax bound publish_port/play_port in CreateStream (the shared SRT port itself is excluded).
const FixedPortMin = 1024
const FixedPortMax = 65535

var nameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$`)

// StreamDef is the persisted definition of a stream.
type StreamDef struct {
	Name        string    `json:"name"`
	Passphrase  string    `json:"passphrase,omitempty"`
	LatencyMs   int       `json:"latency_ms"`
	Profile     string    `json:"profile"`
	PublishPort int       `json:"publish_port,omitempty"`
	PlayPort    int       `json:"play_port,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

// Stream is a live stream with one publisher and many subscribers.
type Stream struct {
	Def          StreamDef
	mu           sync.Mutex
	pub          *Conn
	subs         map[int]*Conn
	publishCount int
	listeners    []*srt.Socket
	transitNs    atomic.Int64 // EWMA of recv->all-sends forwarding time
	forwarded    atomic.Int64
}

// MemberView is one socket-group member (one WAN link) as seen by the relay.
type MemberView struct {
	srt.Member
	Active bool          `json:"active"` // carried media in the last second
	Sample *stats.Sample `json:"sample,omitempty"`
}

// Conn is one accepted SRT connection (single socket or socket group).
type Conn struct {
	rcvRetransAcc int // libsrt has no cumulative received-retransmission counter; summed from 1 s samples
	ID            int
	Role          string // publisher | subscriber
	Stream        string
	Peer          string
	User          string
	Sock          *srt.Socket
	Group         string // "" | broadcast | backup
	Start         time.Time
	Hist          *stats.History
	FEC           string
	LatencyMs     int
	Encrypted     bool
	PeerVersion   string

	mu       sync.Mutex
	totals   stats.Totals
	analysis optimizer.Analysis
	members  []MemberView
	qdrops   atomic.Int64
	done     chan struct{}
	once     sync.Once
}

func (c *Conn) close() {
	c.once.Do(func() {
		close(c.done)
		c.Sock.Close()
	})
}

// Hub owns all streams and SRT listeners.
type Hub struct {
	cfg      Config
	mu       sync.RWMutex
	streams  map[string]*Stream
	listener *srt.Socket
	nextID   atomic.Int64
	store    *Store
	edges    *EdgeRegistry
	bonding  bool
}

// NewHub creates a hub.
func NewHub(cfg Config, store *Store) *Hub {
	h := &Hub{cfg: cfg, streams: map[string]*Stream{}, store: store}
	h.edges = NewEdgeRegistry(store)
	return h
}

// Start opens the main SRT listener and fixed-port listeners for persisted streams.
func (h *Hub) Start() error {
	srt.Startup()
	h.bonding = srt.BondingSupported()
	for _, d := range h.store.Streams() {
		s := &Stream{Def: d, subs: map[int]*Conn{}}
		h.streams[d.Name] = s
		if err := h.openFixedPorts(s); err != nil {
			log.Printf("stream %s: %v", d.Name, err)
		}
	}
	l, err := h.listen(h.cfg.SRTPort, "", "")
	if err != nil {
		return err
	}
	h.listener = l
	log.Printf("SRT listener on udp/%d (libsrt %s, socket groups %v)", h.cfg.SRTPort, srt.Version, h.bonding)
	return nil
}

// Close shuts all sockets.
func (h *Hub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.listener != nil {
		h.listener.Close()
	}
	for _, s := range h.streams {
		s.mu.Lock()
		for _, l := range s.listeners {
			l.Close()
		}
		if s.pub != nil {
			s.pub.close()
		}
		for _, c := range s.subs {
			c.close()
		}
		s.mu.Unlock()
	}
}

func (h *Hub) baseOptions() srt.Options {
	on := true
	return srt.Options{
		LatencyMs:      h.cfg.LatencyMs,
		PeerIdleMs:     h.cfg.PeerIdleMs,
		RcvBuf:         h.cfg.RcvBuf,
		SndBuf:         h.cfg.SndBuf,
		FC:             h.cfg.FC,
		OheadBWPct:     h.cfg.OheadBWPct,
		TSBPDMode:      &on, // deliver on the sender's timeline
		TooLatePktDrop: &on, // drop late packets instead of stalling
		GroupConnect:   h.bonding,
	}
}

func (h *Hub) listen(port int, fixedStream, fixedMode string) (*srt.Socket, error) {
	l, err := srt.NewSocket()
	if err != nil {
		return nil, err
	}
	if err := l.Apply(h.baseOptions()); err != nil {
		l.Close()
		return nil, err
	}
	if err := l.SetListenCallback(func(ns *srt.Socket, peer, sid string) bool {
		return h.admit(ns, peer, sid, fixedStream, fixedMode)
	}); err != nil {
		l.Close()
		return nil, err
	}
	if err := l.Bind(h.cfg.SRTBind, port); err != nil {
		l.Close()
		return nil, err
	}
	if err := l.Listen(64); err != nil {
		l.Close()
		return nil, err
	}
	go h.acceptLoop(l, fixedStream, fixedMode)
	return l, nil
}

func (h *Hub) resolve(sid, fixedStream, fixedMode string) (name, mode, user string) {
	if fixedStream != "" {
		_, _, user = control.ParseStreamID(sid)
		return fixedStream, fixedMode, user
	}
	return control.ParseStreamID(sid)
}

// admit runs inside the libsrt listen callback (once per member for grouped callers).
func (h *Hub) admit(ns *srt.Socket, peer, sid, fixedStream, fixedMode string) bool {
	name, mode, _ := h.resolve(sid, fixedStream, fixedMode)
	if mode != "publish" && mode != "request" {
		log.Printf("reject %s: bad mode %q (stream id %q)", peer, mode, sid)
		ns.SetRejectReason(srt.RejectBadRequest)
		return false
	}
	h.mu.RLock()
	s := h.streams[name]
	h.mu.RUnlock()
	if s == nil {
		if !h.cfg.AutoCreate || !nameRe.MatchString(name) {
			log.Printf("reject %s: unknown stream %q", peer, name)
			ns.SetRejectReason(srt.RejectNotFound)
			return false
		}
		if _, err := h.CreateStream(StreamDef{Name: name}); err != nil && !errors.Is(err, errExists) {
			ns.SetRejectReason(srt.RejectNotFound)
			return false
		}
		h.mu.RLock()
		s = h.streams[name]
		h.mu.RUnlock()
	}
	if s.Def.Passphrase != "" {
		if err := ns.SetPassphrase(s.Def.Passphrase); err != nil {
			ns.SetRejectReason(srt.RejectUnauthorized)
			return false
		}
	}
	if s.Def.LatencyMs > 0 {
		_ = ns.SetLatency(s.Def.LatencyMs)
	}
	return true
}

func (h *Hub) acceptLoop(l *srt.Socket, fixedStream, fixedMode string) {
	for {
		ns, peer, err := l.Accept()
		if err != nil {
			switch l.State() {
			case "closed", "nonexist", "closing", "broken":
				return
			}
			log.Printf("accept: %v", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		go h.handle(ns, peer, fixedStream, fixedMode)
	}
}

// infoSock returns the socket to read per-connection properties from (first member for groups).
func infoSock(ns *srt.Socket) *srt.Socket {
	if !ns.IsGroup() {
		return ns
	}
	for i := 0; i < 20; i++ {
		if ms, err := ns.GroupMembers(); err == nil && len(ms) > 0 {
			return srt.MemberSocket(ms[0].ID)
		}
		time.Sleep(10 * time.Millisecond)
	}
	return ns
}

func (h *Hub) handle(ns *srt.Socket, peer, fixedStream, fixedMode string) {
	is := infoSock(ns)
	sid := is.StreamID()
	name, mode, user := h.resolve(sid, fixedStream, fixedMode)
	h.mu.RLock()
	s := h.streams[name]
	h.mu.RUnlock()
	if s == nil {
		ns.Close()
		return
	}
	c := &Conn{ID: int(h.nextID.Add(1)), Stream: name, Peer: peer, User: user, Sock: ns, Start: time.Now(),
		Hist: stats.NewHistory(HistoryLen), FEC: is.PacketFilter(), LatencyMs: is.RcvLatency(), Encrypted: is.Encrypted(),
		PeerVersion: is.PeerVersion(), done: make(chan struct{})}
	if ns.IsGroup() {
		c.Group = ns.GroupType()
	}
	if mode == "publish" {
		c.Role = "publisher"
		s.mu.Lock()
		old := s.pub
		s.pub = c
		s.publishCount++
		s.mu.Unlock()
		if old != nil {
			log.Printf("stream %s: new publisher %s replaces %s", name, peer, old.Peer)
			old.close()
		}
		log.Printf("stream %s: publisher %s connected (group %q, latency %d ms, fec %q, encrypted %v)", name, peer, c.Group, c.LatencyMs, c.FEC, c.Encrypted)
		go h.statsLoop(c, false)
		h.publishLoop(s, c)
		s.mu.Lock()
		if s.pub == c {
			s.pub = nil
		}
		s.mu.Unlock()
		log.Printf("stream %s: publisher %s gone", name, peer)
		return
	}
	c.Role = "subscriber"
	c.LatencyMs = is.PeerLatency()
	// Non-blocking sends: the publisher loop forwards each packet immediately and a
	// slow subscriber can never stall the others (no relay-side queue).
	_ = ns.SetSndSyn(false)
	s.mu.Lock()
	s.subs[c.ID] = c
	s.mu.Unlock()
	log.Printf("stream %s: subscriber %s (%s) connected (group %q, latency %d ms, fec %q)", name, peer, user, c.Group, c.LatencyMs, c.FEC)
	go h.statsLoop(c, true)
	// Block until the subscriber goes away (decoders never send media).
	buf := make([]byte, maxPayload)
	for {
		if _, err := ns.Recv(buf); err != nil {
			break
		}
	}
	c.close()
	s.mu.Lock()
	delete(s.subs, c.ID)
	s.mu.Unlock()
	log.Printf("stream %s: subscriber %s gone", name, peer)
}

// publishLoop forwards every packet to every subscriber as soon as the uplink's
// TSBPD releases it: zero relay-side buffering beyond each leg's SRT latency.
func (h *Hub) publishLoop(s *Stream, c *Conn) {
	defer c.close()
	buf := make([]byte, maxPayload)
	for {
		n, err := c.Sock.Recv(buf)
		if err != nil {
			return
		}
		if n == 0 {
			continue
		}
		t0 := time.Now()
		s.mu.Lock()
		if s.pub != c {
			s.mu.Unlock()
			return
		}
		for _, sub := range s.subs {
			if _, err := sub.Sock.Send(buf[:n]); err != nil {
				if errors.Is(err, srt.ErrWouldBlock) {
					sub.qdrops.Add(1)
				} else {
					go sub.close()
				}
			}
		}
		s.mu.Unlock()
		d := time.Since(t0).Nanoseconds()
		old := s.transitNs.Load()
		if old == 0 {
			s.transitNs.Store(d)
		} else {
			s.transitNs.Store(old + (d-old)/64)
		}
		s.forwarded.Add(1)
	}
}

func memberSamples(ms []MemberView) []stats.MemberSample {
	out := make([]stats.MemberSample, len(ms))
	for i, m := range ms {
		out[i] = stats.MemberSample{State: m.MemberState, Active: m.Active, Sample: m.Sample}
	}
	return out
}

func (h *Hub) statsLoop(c *Conn, sending bool) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	leg := "uplink"
	role := "sender"
	if sending {
		leg, role = "downlink", "receiver"
	}
	if c.Group == "" {
		_, _ = c.Sock.Bstats(true)
	}
	var tot stats.Totals
	for {
		select {
		case <-c.done:
			return
		case now := <-t.C:
			var sample stats.Sample
			links := 1
			if c.Group == "" {
				st, err := c.Sock.Bstats(true)
				if err != nil {
					return
				}
				sample = stats.FromStats(st, sending, now)
				tot = stats.TotalsFromStats(st, sending)
			} else {
				// srt_bstats on a group handle returns zeroed counters in libsrt 1.5.7: read every member.
				ms, err := c.Sock.GroupMembers()
				if err != nil {
					return
				}
				views := make([]MemberView, 0, len(ms))
				tot = stats.Totals{}
				for _, m := range ms {
					mv := MemberView{Member: m}
					if st, err := srt.MemberSocket(m.ID).Bstats(true); err == nil {
						x := stats.FromStats(st, sending, now)
						mv.Sample = &x
						mv.Active = x.Packets > 0
						mt := stats.TotalsFromStats(st, sending)
						tot.Packets = max(tot.Packets, mt.Packets)
						tot.Bytes = max(tot.Bytes, mt.Bytes)
						tot.Lost += mt.Lost
						tot.Retrans += mt.Retrans
						tot.NAKs += mt.NAKs
						tot.Dropped += mt.Dropped
						tot.FECRecovered += mt.FECRecovered
						tot.FECUncovered += mt.FECUncovered
					}
					views = append(views, mv)
				}
				links = len(views)
				c.mu.Lock()
				c.members = views
				c.mu.Unlock()
				var ok bool
				if sample, ok = stats.Aggregate(c.Group, memberSamples(views), sending, now); !ok {
					continue
				}
			}
			sample = c.Hist.Add(sample)
			if !sending {
				c.rcvRetransAcc += sample.RetransPkts
				tot.Retrans = c.rcvRetransAcc
			}
			if wl := h.edges.WANLinks(c.Stream, role); wl > links {
				links = wl
			}
			ctx := optimizer.Context{Profile: h.profileOf(c.Stream), CurrentFEC: c.FEC, WANLinks: links, GroupMode: c.Group}
			a := optimizer.Analyze(leg, c.Hist.Last(optimizer.Window), ctx)
			c.mu.Lock()
			c.totals = tot
			c.analysis = a
			c.mu.Unlock()
		}
	}
}

func (h *Hub) profileOf(name string) string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if s := h.streams[name]; s != nil && s.Def.Profile != "" {
		return s.Def.Profile
	}
	return optimizer.DefaultProfile
}

var errExists = errors.New("stream already exists")

// CreateStream adds a stream definition and opens its fixed ports.
func (h *Hub) CreateStream(d StreamDef) (StreamDef, error) {
	if !nameRe.MatchString(d.Name) {
		return d, fmt.Errorf("invalid stream name (letters, digits, . _ -; max 63)")
	}
	if d.Passphrase != "" && (len(d.Passphrase) < 10 || len(d.Passphrase) > 79) {
		return d, fmt.Errorf("SRT passphrase must be 10-79 characters")
	}
	if d.LatencyMs < 0 || d.LatencyMs > 20000 {
		return d, fmt.Errorf("latency out of range")
	}
	if d.Profile == "" {
		d.Profile = optimizer.DefaultProfile
	}
	if _, ok := optimizer.Preset(d.Profile); !ok && d.Profile != optimizer.Custom {
		return d, fmt.Errorf("unknown profile %q", d.Profile)
	}
	h.mu.Lock()
	if _, ok := h.streams[d.Name]; ok {
		h.mu.Unlock()
		return d, errExists
	}
	for _, p := range []int{d.PublishPort, d.PlayPort} {
		if p == 0 {
			continue
		}
		if p == h.cfg.SRTPort || p < FixedPortMin || p > FixedPortMax {
			h.mu.Unlock()
			return d, fmt.Errorf("port %d not allowed", p)
		}
		for _, o := range h.streams {
			if o.Def.PublishPort == p || o.Def.PlayPort == p {
				h.mu.Unlock()
				return d, fmt.Errorf("port %d already used by %s", p, o.Def.Name)
			}
		}
	}
	if d.PublishPort != 0 && d.PublishPort == d.PlayPort {
		h.mu.Unlock()
		return d, fmt.Errorf("publish and play ports must differ")
	}
	d.CreatedAt = time.Now().UTC()
	s := &Stream{Def: d, subs: map[int]*Conn{}}
	h.streams[d.Name] = s
	h.mu.Unlock()
	if err := h.openFixedPorts(s); err != nil {
		h.mu.Lock()
		delete(h.streams, d.Name)
		h.mu.Unlock()
		return d, err
	}
	h.persist()
	return d, nil
}

// SetProfile changes a stream's optimizer profile.
func (h *Hub) SetProfile(name, profile string) error {
	if _, ok := optimizer.Preset(profile); !ok && profile != optimizer.Custom {
		return fmt.Errorf("unknown profile %q", profile)
	}
	h.mu.Lock()
	s := h.streams[name]
	if s == nil {
		h.mu.Unlock()
		return fmt.Errorf("no such stream")
	}
	s.Def.Profile = profile
	h.mu.Unlock()
	h.persist()
	return nil
}

func (h *Hub) openFixedPorts(s *Stream) error {
	var ls []*srt.Socket
	if s.Def.PublishPort > 0 {
		l, err := h.listen(s.Def.PublishPort, s.Def.Name, "publish")
		if err != nil {
			return fmt.Errorf("publish port %d: %w", s.Def.PublishPort, err)
		}
		ls = append(ls, l)
	}
	if s.Def.PlayPort > 0 {
		l, err := h.listen(s.Def.PlayPort, s.Def.Name, "request")
		if err != nil {
			for _, x := range ls {
				x.Close()
			}
			return fmt.Errorf("play port %d: %w", s.Def.PlayPort, err)
		}
		ls = append(ls, l)
	}
	s.mu.Lock()
	s.listeners = ls
	s.mu.Unlock()
	return nil
}

// DeleteStream disconnects everyone and removes the stream.
func (h *Hub) DeleteStream(name string) bool {
	h.mu.Lock()
	s, ok := h.streams[name]
	if ok {
		delete(h.streams, name)
	}
	h.mu.Unlock()
	if !ok {
		return false
	}
	s.mu.Lock()
	for _, l := range s.listeners {
		l.Close()
	}
	if s.pub != nil {
		s.pub.close()
	}
	for _, c := range s.subs {
		c.close()
	}
	s.mu.Unlock()
	h.persist()
	return true
}

func (h *Hub) persist() {
	h.mu.RLock()
	defs := make([]StreamDef, 0, len(h.streams))
	for _, s := range h.streams {
		defs = append(defs, s.Def)
	}
	h.mu.RUnlock()
	if err := h.store.SaveStreams(defs); err != nil {
		log.Printf("persist: %v", err)
	}
}

// ---- views ----

// ConnView is the JSON view of one leg connection.
type ConnView struct {
	ID          int                `json:"id"`
	Role        string             `json:"role"`
	Leg         string             `json:"leg"`
	Peer        string             `json:"peer"`
	User        string             `json:"user,omitempty"`
	Group       string             `json:"group"`
	Members     []MemberView       `json:"members"`
	ConnectedAt int64              `json:"connected_at"`
	UptimeS     float64            `json:"uptime_s"`
	LatencyMs   int                `json:"latency_ms"`
	FEC         string             `json:"fec"`
	Encrypted   bool               `json:"encrypted"`
	PeerVersion string             `json:"peer_version"`
	Sample      *stats.Sample      `json:"sample"`
	Totals      stats.Totals       `json:"totals"`
	QueueDrops  int64              `json:"queue_drops"`
	Analysis    optimizer.Analysis `json:"analysis"`
	History     []stats.Sample     `json:"history,omitempty"`
}

// LatencyPath is the measured transport delay from the uplink sender to one downlink receiver.
// One-way network delay per leg is estimated as RTT/2.
type LatencyPath struct {
	SubscriberID      int     `json:"subscriber_id"`
	Subscriber        string  `json:"subscriber"`
	UplinkLatencyMs   int     `json:"uplink_latency_ms"`
	UplinkRTTMs       float64 `json:"uplink_rtt_ms"`
	RelayTransitMs    float64 `json:"relay_transit_ms"`
	DownlinkLatencyMs int     `json:"downlink_latency_ms"`
	DownlinkRTTMs     float64 `json:"downlink_rtt_ms"`
	TotalMs           float64 `json:"total_ms"`
}

// StreamView is the JSON view of a stream.
type StreamView struct {
	Name         string        `json:"name"`
	Encrypted    bool          `json:"encrypted"`
	LatencyMs    int           `json:"latency_ms"`
	Profile      string        `json:"profile"`
	PublishPort  int           `json:"publish_port,omitempty"`
	PlayPort     int           `json:"play_port,omitempty"`
	CreatedAt    time.Time     `json:"created_at"`
	PublishCount int           `json:"publish_count"`
	Reconnects   int           `json:"reconnects"`
	Forwarded    int64         `json:"forwarded_pkts"`
	TransitUs    float64       `json:"relay_transit_us"`
	Uplink       *ConnView     `json:"uplink"`
	Downlinks    []ConnView    `json:"downlinks"`
	Paths        []LatencyPath `json:"latency_paths"`
	Health       string        `json:"health"`
	Edges        []string      `json:"edges"`
}

func (c *Conn) view(history int) ConnView {
	c.mu.Lock()
	tot, an := c.totals, c.analysis
	members := append([]MemberView(nil), c.members...)
	c.mu.Unlock()
	if members == nil {
		members = []MemberView{}
	}
	v := ConnView{ID: c.ID, Role: c.Role, Peer: c.Peer, User: c.User, Group: c.Group, Members: members, ConnectedAt: c.Start.UnixMilli(),
		UptimeS: time.Since(c.Start).Round(time.Second).Seconds(), LatencyMs: c.LatencyMs, FEC: c.FEC, Encrypted: c.Encrypted,
		PeerVersion: c.PeerVersion, Totals: tot, QueueDrops: c.qdrops.Load(), Analysis: an}
	v.Leg = "uplink"
	if c.Role == "subscriber" {
		v.Leg = "downlink"
	}
	if s, ok := c.Hist.Latest(); ok {
		v.Sample = &s
	}
	if history > 0 {
		v.History = c.Hist.Last(history)
	}
	if v.Analysis.Issues == nil {
		v.Analysis.Issues = []optimizer.Issue{}
	}
	return v
}

var healthRank = map[string]int{"": 0, "idle": 1, "good": 2, "warn": 3, "crit": 4}

func round1(v float64) float64 { return math.Round(v*10) / 10 }

func (h *Hub) streamView(s *Stream, history int) StreamView {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := StreamView{Name: s.Def.Name, Encrypted: s.Def.Passphrase != "", LatencyMs: s.Def.LatencyMs, Profile: s.Def.Profile,
		PublishPort: s.Def.PublishPort, PlayPort: s.Def.PlayPort, CreatedAt: s.Def.CreatedAt, PublishCount: s.publishCount,
		Forwarded: s.forwarded.Load(), TransitUs: round1(float64(s.transitNs.Load()) / 1000),
		Downlinks: []ConnView{}, Paths: []LatencyPath{}, Health: "idle"}
	if v.Profile == "" {
		v.Profile = optimizer.DefaultProfile
	}
	if s.publishCount > 1 {
		v.Reconnects = s.publishCount - 1
	}
	worst := func(hl string) {
		if healthRank[hl] > healthRank[v.Health] {
			v.Health = hl
		}
	}
	if s.pub != nil {
		cv := s.pub.view(history)
		v.Uplink = &cv
		worst(cv.Analysis.Health)
	}
	ids := make([]int, 0, len(s.subs))
	for id := range s.subs {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	for _, id := range ids {
		cv := s.subs[id].view(history)
		v.Downlinks = append(v.Downlinks, cv)
		worst(cv.Analysis.Health)
		if v.Uplink != nil && v.Uplink.Sample != nil && cv.Sample != nil {
			up, dn := v.Uplink, cv
			upLat, dnLat := up.Sample.LatencyMs, dn.Sample.LatencyMs
			if upLat == 0 {
				upLat = up.LatencyMs
			}
			if dnLat == 0 {
				dnLat = dn.LatencyMs
			}
			name := dn.User
			if name == "" {
				name = dn.Peer
			}
			p := LatencyPath{SubscriberID: dn.ID, Subscriber: name, UplinkLatencyMs: upLat, UplinkRTTMs: round1(up.Sample.RTTMs),
				RelayTransitMs: math.Round(v.TransitUs) / 1000, DownlinkLatencyMs: dnLat, DownlinkRTTMs: round1(dn.Sample.RTTMs)}
			p.TotalMs = round1(float64(upLat) + up.Sample.RTTMs/2 + p.RelayTransitMs + float64(dnLat) + dn.Sample.RTTMs/2)
			v.Paths = append(v.Paths, p)
		}
	}
	v.Edges = h.edges.ForStream(s.Def.Name)
	return v
}

// Streams returns views for all streams sorted by name. history>0 includes recent samples.
func (h *Hub) Streams(history int) []StreamView {
	h.mu.RLock()
	list := make([]*Stream, 0, len(h.streams))
	for _, s := range h.streams {
		list = append(list, s)
	}
	h.mu.RUnlock()
	sort.Slice(list, func(i, j int) bool { return list[i].Def.Name < list[j].Def.Name })
	out := make([]StreamView, 0, len(list))
	for _, s := range list {
		out = append(out, h.streamView(s, history))
	}
	return out
}

// Stream returns one stream view with history.
func (h *Hub) Stream(name string, history int) (StreamView, bool) {
	h.mu.RLock()
	s := h.streams[name]
	h.mu.RUnlock()
	if s == nil {
		return StreamView{}, false
	}
	return h.streamView(s, history), true
}

// Def returns a stream definition (including passphrase) for URL building.
func (h *Hub) Def(name string) (StreamDef, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	s := h.streams[name]
	if s == nil {
		return StreamDef{}, false
	}
	return s.Def, true
}
