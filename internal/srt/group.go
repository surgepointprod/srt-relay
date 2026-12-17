package srt

/*
#cgo CFLAGS: -I/usr/local/include
#include <srt/srt.h>
#include <stdlib.h>
#include <string.h>
#include <stdio.h>
#include <arpa/inet.h>
#include <netinet/in.h>

static int mk4(struct sockaddr_in* sa, const char* ip, int port) {
	memset(sa, 0, sizeof *sa);
	sa->sin_family = AF_INET;
	sa->sin_port = htons(port);
	return inet_pton(AF_INET, ip, &sa->sin_addr) == 1 ? 0 : -1;
}

// Fill cfg[i] for one member: optional source IP (port 0), target ip:port, weight.
static int prep_member(SRT_SOCKGROUPCONFIG* cfg, int i, const char* src, const char* dst, int port, int weight) {
	struct sockaddr_in d, sr;
	if (mk4(&d, dst, port) < 0) return -1;
	if (src && src[0]) {
		if (mk4(&sr, src, 0) < 0) return -1;
		cfg[i] = srt_prepare_endpoint((struct sockaddr*)&sr, (struct sockaddr*)&d, sizeof d);
	} else {
		cfg[i] = srt_prepare_endpoint(NULL, (struct sockaddr*)&d, sizeof d);
	}
	cfg[i].weight = (uint16_t)weight;
	return 0;
}

static SRT_SOCKGROUPCONFIG* alloc_cfg(int n) { return (SRT_SOCKGROUPCONFIG*)calloc(n, sizeof(SRT_SOCKGROUPCONFIG)); }
static int cfg_err(SRT_SOCKGROUPCONFIG* c, int i) { return c[i].errorcode; }
static SRTSOCKET cfg_id(SRT_SOCKGROUPCONFIG* c, int i) { return c[i].id; }

static void member_peer(SRT_SOCKGROUPDATA* d, char* buf, int len) {
	buf[0] = 0;
	struct sockaddr* sa = (struct sockaddr*)&d->peeraddr;
	if (sa->sa_family == AF_INET) {
		struct sockaddr_in* s4 = (struct sockaddr_in*)sa;
		char ip[64];
		inet_ntop(AF_INET, &s4->sin_addr, ip, sizeof ip);
		snprintf(buf, len, "%s:%d", ip, ntohs(s4->sin_port));
	}
}

static void member_local(SRTSOCKET s, char* buf, int len) {
	struct sockaddr_storage ss;
	int sl = sizeof ss;
	buf[0] = 0;
	if (srt_getsockname(s, (struct sockaddr*)&ss, &sl) < 0) return;
	if (((struct sockaddr*)&ss)->sa_family == AF_INET) {
		struct sockaddr_in* s4 = (struct sockaddr_in*)&ss;
		char ip[64];
		inet_ntop(AF_INET, &s4->sin_addr, ip, sizeof ip);
		snprintf(buf, len, "%s:%d", ip, ntohs(s4->sin_port));
	}
}

static int group_type_of(SRTSOCKET g) {
	int t = 0; int l = sizeof t;
	if (srt_getsockflag(g, SRTO_GROUPTYPE, &t, &l) < 0) return -1;
	return t;
}
*/
import "C"

import (
	"fmt"
	"unsafe"
)

// GroupType is a libsrt socket group type.
type GroupType int

// Supported group types.
const (
	GroupBroadcast GroupType = GroupType(C.SRT_GTYPE_BROADCAST)
	GroupBackup    GroupType = GroupType(C.SRT_GTYPE_BACKUP)
)

func (g GroupType) String() string {
	switch g {
	case GroupBroadcast:
		return "broadcast"
	case GroupBackup:
		return "backup"
	}
	return "undefined"
}

// ParseGroupType maps "broadcast" / "backup".
func ParseGroupType(s string) (GroupType, error) {
	switch s {
	case "broadcast":
		return GroupBroadcast, nil
	case "backup":
		return GroupBackup, nil
	}
	return 0, fmt.Errorf("unknown group type %q (broadcast|backup)", s)
}

// BondingSupported reports whether the linked libsrt was built with ENABLE_BONDING.
func BondingSupported() bool {
	Startup()
	g := C.srt_create_group(C.SRT_GTYPE_BROADCAST)
	if g == C.SRTSOCKET(-1) {
		return false
	}
	C.srt_close(g)
	return true
}

// NewGroup creates a socket group. Group-level options (latency, passphrase,
// stream id, packet filter...) are applied with Apply before ConnectGroup.
func NewGroup(t GroupType) (*Socket, error) {
	Startup()
	g := C.srt_create_group(C.SRT_GROUP_TYPE(t))
	if g == C.SRTSOCKET(-1) {
		return nil, fmt.Errorf("srt_create_group(%s): %s (libsrt built without ENABLE_BONDING?)", t, C.GoString(C.srt_getlasterror_str()))
	}
	// Groups are live-mode only; SRTO_TRANSTYPE must not be set on them.
	return &Socket{s: g}, nil
}

// Endpoint is one group member link.
type Endpoint struct {
	SourceIP string // local address to bind (selects the WAN with policy routing); "" = any
	Host     string
	Port     int
	Weight   int // backup groups: higher weight = preferred link
}

// MemberResult is the per-link outcome of ConnectGroup.
type MemberResult struct {
	ID    int
	Error string
}

// ConnectGroup connects all members (blocking until the first member connects
// or all fail). Members that fail are retried by the caller reconnecting.
func (s *Socket) ConnectGroup(eps []Endpoint) ([]MemberResult, error) {
	if len(eps) == 0 {
		return nil, fmt.Errorf("no group members")
	}
	cfg := C.alloc_cfg(C.int(len(eps)))
	defer C.free(unsafe.Pointer(cfg))
	for i, e := range eps {
		ip, err := resolve4(e.Host)
		if err != nil {
			return nil, err
		}
		csrc := C.CString(e.SourceIP)
		cdst := C.CString(ip)
		r := C.prep_member(cfg, C.int(i), csrc, cdst, C.int(e.Port), C.int(e.Weight))
		C.free(unsafe.Pointer(csrc))
		C.free(unsafe.Pointer(cdst))
		if r < 0 {
			return nil, fmt.Errorf("bad member address %q -> %s:%d", e.SourceIP, e.Host, e.Port)
		}
	}
	rc := C.srt_connect_group(s.s, cfg, C.int(len(eps)))
	res := make([]MemberResult, len(eps))
	for i := range eps {
		res[i].ID = int(C.cfg_id(cfg, C.int(i)))
		if ec := int(C.cfg_err(cfg, C.int(i))); ec != 0 {
			res[i].Error = fmt.Sprintf("error %d", ec)
		}
	}
	if rc == C.SRTSOCKET(-1) || rc < 0 {
		return res, lastErr("connect_group")
	}
	return res, nil
}

// Member describes one link of a socket group.
type Member struct {
	ID          int    `json:"id"`
	Peer        string `json:"peer"`
	Local       string `json:"local"`
	SockState   string `json:"sock_state"`
	MemberState string `json:"member_state"` // pending | idle (backup standby) | running | broken
	Weight      int    `json:"weight"`
	Result      int    `json:"result"`
}

var memberStates = map[C.SRT_MEMBERSTATUS]string{C.SRT_GST_PENDING: "pending", C.SRT_GST_IDLE: "idle", C.SRT_GST_RUNNING: "running", C.SRT_GST_BROKEN: "broken"}

// GroupMembers returns srt_group_data for a group handle.
func (s *Socket) GroupMembers() ([]Member, error) {
	n := C.size_t(16)
	buf := make([]C.SRT_SOCKGROUPDATA, int(n))
	if C.srt_group_data(s.s, &buf[0], &n) < 0 {
		return nil, lastErr("group_data")
	}
	out := make([]Member, 0, int(n))
	for i := 0; i < int(n) && i < len(buf); i++ {
		d := &buf[i]
		pb := make([]byte, 96)
		C.member_peer(d, (*C.char)(unsafe.Pointer(&pb[0])), C.int(len(pb)))
		lb := make([]byte, 96)
		C.member_local(d.id, (*C.char)(unsafe.Pointer(&lb[0])), C.int(len(lb)))
		m := Member{ID: int(d.id), Peer: C.GoString((*C.char)(unsafe.Pointer(&pb[0]))), Local: C.GoString((*C.char)(unsafe.Pointer(&lb[0]))),
			MemberState: memberStates[d.memberstate], Weight: int(d.weight), Result: int(d.result)}
		m.SockState = (&Socket{s: d.id}).State()
		out = append(out, m)
	}
	return out, nil
}

// GroupType returns the group type of a group handle (or -1).
func (s *Socket) GroupType() string {
	t := int(C.group_type_of(s.s))
	if t < 0 {
		return ""
	}
	return GroupType(t).String()
}

// MemberSocket wraps a member id (for Bstats / StreamID / PacketFilter). Do not Close it.
func MemberSocket(id int) *Socket { return &Socket{s: C.SRTSOCKET(id)} }
