// Package srt is a thin CGo binding to the libsrt C API (v1.5.x).
package srt

/*
#cgo CFLAGS: -I/usr/local/include
#cgo LDFLAGS: -L/usr/local/lib -Wl,-rpath,/usr/local/lib -lsrt
#include <srt/srt.h>
#include <srt/version.h>
#include <stdlib.h>
#include <stdint.h>
#include <stdio.h>
#include <string.h>
#include <arpa/inet.h>
#include <netinet/in.h>

extern int goListenCallback(uintptr_t opaq, SRTSOCKET ns, char* peer, char* streamid);

static void peer_to_str(const struct sockaddr* sa, char* buf, int len) {
	buf[0] = 0;
	if (!sa) return;
	if (sa->sa_family == AF_INET) {
		const struct sockaddr_in* s4 = (const struct sockaddr_in*)sa;
		char ip[64];
		inet_ntop(AF_INET, &s4->sin_addr, ip, sizeof ip);
		snprintf(buf, len, "%s:%d", ip, ntohs(s4->sin_port));
	} else if (sa->sa_family == AF_INET6) {
		const struct sockaddr_in6* s6 = (const struct sockaddr_in6*)sa;
		char ip[64];
		inet_ntop(AF_INET6, &s6->sin6_addr, ip, sizeof ip);
		snprintf(buf, len, "[%s]:%d", ip, ntohs(s6->sin6_port));
	}
}

static int listen_cb_shim(void* opaq, SRTSOCKET ns, int hsversion, const struct sockaddr* peeraddr, const char* streamid) {
	char peer[96];
	peer_to_str(peeraddr, peer, sizeof peer);
	return goListenCallback((uintptr_t)opaq, ns, peer, (char*)streamid);
}

static int set_listen_cb(SRTSOCKET s, uintptr_t id) {
	return srt_listen_callback(s, listen_cb_shim, (void*)id);
}

static int bind_ip4(SRTSOCKET s, const char* ip, int port) {
	struct sockaddr_in sa;
	memset(&sa, 0, sizeof sa);
	sa.sin_family = AF_INET;
	sa.sin_port = htons(port);
	if (inet_pton(AF_INET, ip, &sa.sin_addr) != 1) return -1;
	return srt_bind(s, (struct sockaddr*)&sa, sizeof sa);
}

static int connect_ip4(SRTSOCKET s, const char* ip, int port) {
	struct sockaddr_in sa;
	memset(&sa, 0, sizeof sa);
	sa.sin_family = AF_INET;
	sa.sin_port = htons(port);
	if (inet_pton(AF_INET, ip, &sa.sin_addr) != 1) return -1;
	return srt_connect(s, (struct sockaddr*)&sa, sizeof sa);
}

static SRTSOCKET accept_peer(SRTSOCKET l, char* buf, int len) {
	struct sockaddr_storage ss;
	int sl = sizeof ss;
	SRTSOCKET ns = srt_accept(l, (struct sockaddr*)&ss, &sl);
	if (ns != SRT_INVALID_SOCK) peer_to_str((struct sockaddr*)&ss, buf, len);
	return ns;
}

static int set_int(SRTSOCKET s, SRT_SOCKOPT o, int v) { return srt_setsockflag(s, o, &v, sizeof v); }
static int set_i64(SRTSOCKET s, SRT_SOCKOPT o, int64_t v) { return srt_setsockflag(s, o, &v, sizeof v); }
static int set_bool(SRTSOCKET s, SRT_SOCKOPT o, int v) { int b = v ? 1 : 0; return srt_setsockflag(s, o, &b, sizeof b); }
static int set_str(SRTSOCKET s, SRT_SOCKOPT o, const char* v) { return srt_setsockflag(s, o, v, (int)strlen(v)); }
static int get_str(SRTSOCKET s, SRT_SOCKOPT o, char* buf, int cap) {
	int l = cap;
	int r = srt_getsockflag(s, o, buf, &l);
	if (r < 0) return r;
	if (l >= cap) l = cap - 1;
	buf[l] = 0;
	return l;
}
static int get_int(SRTSOCKET s, SRT_SOCKOPT o, int* out) { int l = sizeof(int); return srt_getsockflag(s, o, out, &l); }
static int last_errno(void) { return srt_getlasterror(NULL); }
static int is_group(SRTSOCKET s) { return (s & SRTGROUP_MASK) != 0; }
*/
import "C"

import (
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"unsafe"
)

// Version is the libsrt version this binary was compiled against.
const Version = C.SRT_VERSION_STRING

// Reject reason codes for the listen callback (user range 2000+ per SRT access control spec).
const (
	RejectBadRequest   = 1400
	RejectUnauthorized = 1401
	RejectForbidden    = 1403
	RejectNotFound     = 1404
	RejectConflict     = 1409
)

var startOnce sync.Once

// Startup initialises libsrt (idempotent).
func Startup() {
	startOnce.Do(func() {
		C.srt_startup()
		C.srt_setloglevel(3) // LOG_ERR
	})
}

// Socket wraps an SRTSOCKET.
type Socket struct {
	s      C.SRTSOCKET
	closed bool
	mu     sync.Mutex
}

func lastErr(op string) error {
	return fmt.Errorf("srt %s: %s", op, C.GoString(C.srt_getlasterror_str()))
}

// NewSocket creates a new SRT socket in live mode.
func NewSocket() (*Socket, error) {
	Startup()
	s := C.srt_create_socket()
	if s == C.SRTSOCKET(-1) {
		return nil, lastErr("create")
	}
	so := &Socket{s: s}
	// Live mode, message API, 1316-byte payloads.
	if err := so.SetInt(C.SRTO_TRANSTYPE, int(C.SRTT_LIVE)); err != nil {
		so.Close()
		return nil, err
	}
	return so, nil
}

// ID returns the numeric SRT socket id.
func (s *Socket) ID() int { return int(s.s) }

// SetInt sets an int socket option.
func (s *Socket) SetInt(opt C.SRT_SOCKOPT, v int) error {
	if C.set_int(s.s, opt, C.int(v)) < 0 {
		return lastErr(fmt.Sprintf("setsockflag(%d)", int(opt)))
	}
	return nil
}

func (s *Socket) setI64(opt C.SRT_SOCKOPT, v int64) error {
	if C.set_i64(s.s, opt, C.int64_t(v)) < 0 {
		return lastErr(fmt.Sprintf("setsockflag(%d)", int(opt)))
	}
	return nil
}

func (s *Socket) setBool(opt C.SRT_SOCKOPT, v bool) error {
	b := 0
	if v {
		b = 1
	}
	if C.set_bool(s.s, opt, C.int(b)) < 0 {
		return lastErr(fmt.Sprintf("setsockflag(%d)", int(opt)))
	}
	return nil
}

func (s *Socket) setStr(opt C.SRT_SOCKOPT, v string) error {
	cs := C.CString(v)
	defer C.free(unsafe.Pointer(cs))
	if C.set_str(s.s, opt, cs) < 0 {
		return lastErr(fmt.Sprintf("setsockflag(%d)", int(opt)))
	}
	return nil
}

// Options are the Starlink-relevant SRT socket options. Zero values mean "libsrt default".
type Options struct {
	LatencyMs        int    // SRTO_LATENCY (sets both send and receive latency)
	PeerIdleMs       int    // SRTO_PEERIDLETIMEO
	ConnTimeoMs      int    // SRTO_CONNTIMEO
	PacketFilter     string // SRTO_PACKETFILTER e.g. "fec,cols:10,rows:5,layout:staircase,arq:onreq"
	Passphrase       string // SRTO_PASSPHRASE
	PBKeyLen         int    // SRTO_PBKEYLEN 16/24/32
	StreamID         string // SRTO_STREAMID
	SndBuf           int    // SRTO_SNDBUF bytes
	RcvBuf           int    // SRTO_RCVBUF bytes
	FC               int    // SRTO_FC packets
	OheadBWPct       int    // SRTO_OHEADBW percent (5..100)
	MaxBW            int64  // SRTO_MAXBW bytes/s (0 = relative to input, -1 infinite)
	InputBW          int64  // SRTO_INPUTBW bytes/s (0 = estimate)
	TooLatePktDrop   *bool  // SRTO_TLPKTDROP
	TSBPDMode        *bool  // SRTO_TSBPDMODE
	GroupConnect     bool   // SRTO_GROUPCONNECT (listener accepts socket-group callers)
	GroupMinStableMs int    // SRTO_GROUPMINSTABLETIMEO (backup groups)
	NAKReport        *bool  // SRTO_NAKREPORT
	RcvSyn           *bool  // SRTO_RCVSYN
	SndSyn           *bool  // SRTO_SNDSYN
	RcvTimeoMs       int    // SRTO_RCVTIMEO
	SndTimeoMs       int    // SRTO_SNDTIMEO
}

// Apply sets every non-zero option. Must be called before connect/listen.
func (s *Socket) Apply(o Options) error {
	if o.LatencyMs > 0 {
		if err := s.SetInt(C.SRTO_LATENCY, o.LatencyMs); err != nil {
			return err
		}
	}
	if o.PeerIdleMs > 0 {
		if err := s.SetInt(C.SRTO_PEERIDLETIMEO, o.PeerIdleMs); err != nil {
			return err
		}
	}
	if o.ConnTimeoMs > 0 {
		if err := s.SetInt(C.SRTO_CONNTIMEO, o.ConnTimeoMs); err != nil {
			return err
		}
	}
	if o.FC > 0 {
		if err := s.SetInt(C.SRTO_FC, o.FC); err != nil {
			return err
		}
	}
	if o.SndBuf > 0 {
		if err := s.SetInt(C.SRTO_SNDBUF, o.SndBuf); err != nil {
			return err
		}
	}
	if o.RcvBuf > 0 {
		if err := s.SetInt(C.SRTO_RCVBUF, o.RcvBuf); err != nil {
			return err
		}
	}
	if o.PacketFilter != "" {
		if err := s.setStr(C.SRTO_PACKETFILTER, o.PacketFilter); err != nil {
			return err
		}
	}
	if o.Passphrase != "" {
		if err := s.setStr(C.SRTO_PASSPHRASE, o.Passphrase); err != nil {
			return err
		}
		if o.PBKeyLen > 0 {
			if err := s.SetInt(C.SRTO_PBKEYLEN, o.PBKeyLen); err != nil {
				return err
			}
		}
	}
	if o.StreamID != "" {
		if err := s.setStr(C.SRTO_STREAMID, o.StreamID); err != nil {
			return err
		}
	}
	if o.MaxBW != 0 {
		if err := s.setI64(C.SRTO_MAXBW, o.MaxBW); err != nil {
			return err
		}
	}
	if o.InputBW > 0 {
		if err := s.setI64(C.SRTO_INPUTBW, o.InputBW); err != nil {
			return err
		}
	}
	if o.OheadBWPct > 0 {
		if err := s.SetInt(C.SRTO_OHEADBW, o.OheadBWPct); err != nil {
			return err
		}
	}
	if o.TooLatePktDrop != nil {
		if err := s.setBool(C.SRTO_TLPKTDROP, *o.TooLatePktDrop); err != nil {
			return err
		}
	}
	if o.TSBPDMode != nil {
		if err := s.setBool(C.SRTO_TSBPDMODE, *o.TSBPDMode); err != nil {
			return err
		}
	}
	if o.GroupConnect {
		if err := s.SetInt(C.SRTO_GROUPCONNECT, 1); err != nil {
			return err
		}
	}
	if o.GroupMinStableMs > 0 {
		if err := s.SetInt(C.SRTO_GROUPMINSTABLETIMEO, o.GroupMinStableMs); err != nil {
			return err
		}
	}
	if o.NAKReport != nil {
		if err := s.setBool(C.SRTO_NAKREPORT, *o.NAKReport); err != nil {
			return err
		}
	}
	if o.RcvSyn != nil {
		if err := s.setBool(C.SRTO_RCVSYN, *o.RcvSyn); err != nil {
			return err
		}
	}
	if o.SndSyn != nil {
		if err := s.setBool(C.SRTO_SNDSYN, *o.SndSyn); err != nil {
			return err
		}
	}
	if o.RcvTimeoMs > 0 {
		if err := s.SetInt(C.SRTO_RCVTIMEO, o.RcvTimeoMs); err != nil {
			return err
		}
	}
	if o.SndTimeoMs > 0 {
		if err := s.SetInt(C.SRTO_SNDTIMEO, o.SndTimeoMs); err != nil {
			return err
		}
	}
	return nil
}

// SetPassphrase sets SRTO_PASSPHRASE (usable inside the listen callback).
func (s *Socket) SetPassphrase(p string) error { return s.setStr(C.SRTO_PASSPHRASE, p) }

// SetPacketFilter sets SRTO_PACKETFILTER (usable inside the listen callback).
func (s *Socket) SetPacketFilter(f string) error { return s.setStr(C.SRTO_PACKETFILTER, f) }

// NormalizePacketFilter rewrites a libsrt packet-filter string into the canonical parameter order
// cols, rows, layout, arq (libsrt reports SRTO_PACKETFILTER in its own order, e.g.
// "fec,arq:always,cols:8,layout:staircase,rows:4"). Unknown parameters keep their relative order at the end.
func NormalizePacketFilter(f string) string {
	f = strings.TrimSpace(f)
	if f == "" {
		return ""
	}
	parts := strings.Split(f, ",")
	if parts[0] != "fec" {
		return f
	}
	known := map[string]string{}
	var rest []string
	for _, p := range parts[1:] {
		k, _, ok := strings.Cut(p, ":")
		if ok && (k == "cols" || k == "rows" || k == "layout" || k == "arq") {
			known[k] = p
		} else {
			rest = append(rest, p)
		}
	}
	out := []string{"fec"}
	for _, k := range []string{"cols", "rows", "layout", "arq"} {
		if v, ok := known[k]; ok {
			out = append(out, v)
		}
	}
	return strings.Join(append(out, rest...), ",")
}

// SetLatency sets SRTO_LATENCY.
func (s *Socket) SetLatency(ms int) error { return s.SetInt(C.SRTO_LATENCY, ms) }

// SetRejectReason sets the reject reason reported to the caller when the callback refuses.
func (s *Socket) SetRejectReason(code int) { C.srt_setrejectreason(s.s, C.int(code)) }

// StreamID returns SRTO_STREAMID.
func (s *Socket) StreamID() string {
	buf := make([]byte, 600)
	n := C.get_str(s.s, C.SRTO_STREAMID, (*C.char)(unsafe.Pointer(&buf[0])), C.int(len(buf)))
	if n < 0 {
		return ""
	}
	return string(buf[:int(n)])
}

// PacketFilter returns the negotiated SRTO_PACKETFILTER.
func (s *Socket) PacketFilter() string {
	buf := make([]byte, 600)
	n := C.get_str(s.s, C.SRTO_PACKETFILTER, (*C.char)(unsafe.Pointer(&buf[0])), C.int(len(buf)))
	if n < 0 {
		return ""
	}
	return NormalizePacketFilter(string(buf[:int(n)]))
}

func (s *Socket) getInt(opt C.SRT_SOCKOPT) int {
	var v C.int
	if C.get_int(s.s, opt, &v) < 0 {
		return -1
	}
	return int(v)
}

// RcvLatency returns the negotiated receiver latency in ms.
func (s *Socket) RcvLatency() int { return s.getInt(C.SRTO_RCVLATENCY) }

// PeerLatency returns the negotiated peer (sender) latency in ms.
func (s *Socket) PeerLatency() int { return s.getInt(C.SRTO_PEERLATENCY) }

// Encrypted reports whether KM state is secured.
func (s *Socket) Encrypted() bool { return s.getInt(C.SRTO_KMSTATE) == int(C.SRT_KM_S_SECURED) }

// PeerVersion returns the peer's SRT version as a string (e.g. 1.5.4).
func (s *Socket) PeerVersion() string {
	v := s.getInt(C.SRTO_PEERVERSION)
	if v <= 0 {
		return ""
	}
	return fmt.Sprintf("%d.%d.%d", (v>>16)&0xff, (v>>8)&0xff, v&0xff)
}

func resolve4(host string) (string, error) {
	if ip := net.ParseIP(host); ip != nil && ip.To4() != nil {
		return ip.String(), nil
	}
	ips, err := net.LookupIP(host)
	if err != nil {
		return "", err
	}
	for _, ip := range ips {
		if v4 := ip.To4(); v4 != nil {
			return v4.String(), nil
		}
	}
	return "", fmt.Errorf("no IPv4 address for %s", host)
}

// Bind binds to ip:port (IPv4).
func (s *Socket) Bind(ip string, port int) error {
	if ip == "" {
		ip = "0.0.0.0"
	}
	cip := C.CString(ip)
	defer C.free(unsafe.Pointer(cip))
	if C.bind_ip4(s.s, cip, C.int(port)) < 0 {
		return lastErr("bind")
	}
	return nil
}

// Listen starts listening with the given backlog.
func (s *Socket) Listen(backlog int) error {
	if C.srt_listen(s.s, C.int(backlog)) < 0 {
		return lastErr("listen")
	}
	return nil
}

// Accept blocks until a caller connects.
func (s *Socket) Accept() (*Socket, string, error) {
	buf := make([]byte, 96)
	ns := C.accept_peer(s.s, (*C.char)(unsafe.Pointer(&buf[0])), C.int(len(buf)))
	if ns == C.SRTSOCKET(-1) {
		return nil, "", lastErr("accept")
	}
	return &Socket{s: ns}, C.GoString((*C.char)(unsafe.Pointer(&buf[0]))), nil
}

// ErrWouldBlock is returned by Send on a non-blocking (SndSyn=false) socket whose send buffer is full.
var ErrWouldBlock = errors.New("srt send buffer full")

// IsGroup reports whether this handle is a socket group (accepted grouped caller or NewGroup).
func (s *Socket) IsGroup() bool { return C.is_group(s.s) != 0 }

// SetSndSyn toggles blocking send (SRTO_SNDSYN) on a connected socket.
func (s *Socket) SetSndSyn(on bool) error { return s.setBool(C.SRTO_SNDSYN, on) }

// ErrRejected is returned by Connect when the listener rejected the handshake.
var ErrRejected = errors.New("srt connection rejected")

// Connect connects (caller mode) to host:port.
func (s *Socket) Connect(host string, port int) error {
	ip, err := resolve4(host)
	if err != nil {
		return err
	}
	cip := C.CString(ip)
	defer C.free(unsafe.Pointer(cip))
	if C.connect_ip4(s.s, cip, C.int(port)) < 0 {
		reason := int(C.srt_getrejectreason(s.s))
		e := lastErr("connect")
		if reason != 0 && reason != int(C.SRT_REJ_UNKNOWN) {
			return fmt.Errorf("%w: %v (reject reason %d: %s)", ErrRejected, e, reason, RejectReasonString(reason))
		}
		return e
	}
	return nil
}

// RejectReasonString returns a description for a reject code.
func RejectReasonString(code int) string {
	if code >= 1000 {
		switch code {
		case RejectBadRequest:
			return "bad request"
		case RejectUnauthorized:
			return "unauthorized"
		case RejectForbidden:
			return "forbidden"
		case RejectNotFound:
			return "stream not found"
		case RejectConflict:
			return "conflict"
		}
		return fmt.Sprintf("application code %d", code)
	}
	return C.GoString(C.srt_rejectreason_str(C.int(code)))
}

// Recv receives one message (up to len(buf) bytes).
func (s *Socket) Recv(buf []byte) (int, error) {
	n := C.srt_recvmsg(s.s, (*C.char)(unsafe.Pointer(&buf[0])), C.int(len(buf)))
	if n < 0 {
		return 0, lastErr("recv")
	}
	return int(n), nil
}

// Send sends one message.
func (s *Socket) Send(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	n := C.srt_sendmsg2(s.s, (*C.char)(unsafe.Pointer(&b[0])), C.int(len(b)), nil)
	if n < 0 {
		if C.last_errno() == C.SRT_EASYNCSND {
			return 0, ErrWouldBlock
		}
		return 0, lastErr("send")
	}
	return int(n), nil
}

// Close closes the socket (safe to call more than once).
func (s *Socket) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	C.srt_close(s.s)
}

// State returns the socket status string.
func (s *Socket) State() string {
	switch C.srt_getsockstate(s.s) {
	case C.SRTS_INIT:
		return "init"
	case C.SRTS_OPENED:
		return "opened"
	case C.SRTS_LISTENING:
		return "listening"
	case C.SRTS_CONNECTING:
		return "connecting"
	case C.SRTS_CONNECTED:
		return "connected"
	case C.SRTS_BROKEN:
		return "broken"
	case C.SRTS_CLOSING:
		return "closing"
	case C.SRTS_CLOSED:
		return "closed"
	case C.SRTS_NONEXIST:
		return "nonexist"
	}
	return "unknown"
}

// ---- listen callback plumbing ----

// ListenCallback decides whether to accept an incoming connection. It may set
// options (passphrase, latency) on ns. Return false (after SetRejectReason) to reject.
type ListenCallback func(ns *Socket, peer, streamID string) bool

var (
	cbMu   sync.RWMutex
	cbMap          = map[uintptr]ListenCallback{}
	cbNext uintptr = 1
)

//export goListenCallback
func goListenCallback(opaq C.uintptr_t, ns C.SRTSOCKET, peer *C.char, streamid *C.char) C.int {
	cbMu.RLock()
	cb := cbMap[uintptr(opaq)]
	cbMu.RUnlock()
	if cb == nil {
		return 0
	}
	sid := ""
	if streamid != nil {
		sid = C.GoString(streamid)
	}
	if cb(&Socket{s: ns}, C.GoString(peer), sid) {
		return 0
	}
	return -1
}

// SetListenCallback installs cb on a listener socket. Call before Listen.
func (s *Socket) SetListenCallback(cb ListenCallback) error {
	cbMu.Lock()
	id := cbNext
	cbNext++
	cbMap[id] = cb
	cbMu.Unlock()
	if C.set_listen_cb(s.s, C.uintptr_t(id)) < 0 {
		return lastErr("listen_callback")
	}
	return nil
}
