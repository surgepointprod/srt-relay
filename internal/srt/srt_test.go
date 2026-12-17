package srt

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

var portSeq = 19300

func nextPort() int { portSeq++; return portSeq }

type accepted struct {
	s    *Socket
	peer string
	err  error
}

func startListener(t *testing.T, port int, opts Options, cb ListenCallback) (*Socket, chan accepted) {
	t.Helper()
	l, err := NewSocket()
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Apply(opts); err != nil {
		t.Fatal(err)
	}
	if cb != nil {
		if err := l.SetListenCallback(cb); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.Bind("127.0.0.1", port); err != nil {
		t.Fatal(err)
	}
	if err := l.Listen(8); err != nil {
		t.Fatal(err)
	}
	ch := make(chan accepted, 4)
	go func() {
		for {
			s, p, err := l.Accept()
			ch <- accepted{s, p, err}
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(l.Close)
	return l, ch
}

func pump(t *testing.T, tx, rx *Socket, n int) {
	t.Helper()
	var wg sync.WaitGroup
	got := 0
	wg.Add(1)
	go func() {
		defer wg.Done()
		buf := make([]byte, 1500)
		for got < n {
			k, err := rx.Recv(buf)
			if err != nil {
				return
			}
			want := bytes.Repeat([]byte{byte(got % 251)}, 1316)
			if k != 1316 || !bytes.Equal(buf[:k], want) {
				t.Errorf("packet %d corrupted (len %d)", got, k)
				return
			}
			got++
		}
	}()
	for i := 0; i < n; i++ {
		if _, err := tx.Send(bytes.Repeat([]byte{byte(i % 251)}, 1316)); err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
		time.Sleep(500 * time.Microsecond)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("received %d/%d", got, n)
	}
}

func TestSingleCallerStreamIDPassphraseFEC(t *testing.T) {
	port := nextPort()
	var seenSID string
	tru := true
	_, ch := startListener(t, port, Options{LatencyMs: 120, GroupConnect: true, TSBPDMode: &tru, TooLatePktDrop: &tru}, func(ns *Socket, peer, sid string) bool {
		seenSID = sid
		if !strings.Contains(sid, "r=cam") {
			ns.SetRejectReason(RejectNotFound)
			return false
		}
		return ns.SetPassphrase("starlink-test-pass") == nil
	})
	c, _ := NewSocket()
	defer c.Close()
	if err := c.Apply(Options{LatencyMs: 80, StreamID: "#!::r=cam,m=publish", Passphrase: "starlink-test-pass",
		PacketFilter: "fec,cols:8,rows:4,layout:staircase,arq:always"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Connect("127.0.0.1", port); err != nil {
		t.Fatal(err)
	}
	a := <-ch
	if a.err != nil {
		t.Fatal(a.err)
	}
	defer a.s.Close()
	if a.s.IsGroup() {
		t.Fatal("single caller accepted as group")
	}
	if seenSID != "#!::r=cam,m=publish" || a.s.StreamID() != seenSID {
		t.Fatalf("stream id %q / %q", seenSID, a.s.StreamID())
	}
	if !a.s.Encrypted() || !c.Encrypted() {
		t.Fatal("not encrypted")
	}
	if f := a.s.PacketFilter(); !strings.Contains(f, "cols:8") || !strings.Contains(f, "arq:always") {
		t.Fatalf("negotiated filter %q", f)
	}
	if a.s.RcvLatency() != 120 {
		t.Fatalf("latency %d (max of both sides expected 120)", a.s.RcvLatency())
	}
	pump(t, c, a.s, 400)
	st, err := a.s.Bstats(false)
	if err != nil || st.PktRecvTotal < 400 || st.MsRcvTsbPdDelay != 120 {
		t.Fatalf("stats %+v %v", st, err)
	}
	if st.PktRcvFilterExtraTotal == 0 {
		t.Fatalf("FEC control packets not received: %+v", st)
	}
}

func TestRejectUnknownStream(t *testing.T) {
	port := nextPort()
	startListener(t, port, Options{}, func(ns *Socket, peer, sid string) bool {
		ns.SetRejectReason(RejectNotFound)
		return false
	})
	c, _ := NewSocket()
	defer c.Close()
	c.Apply(Options{StreamID: "#!::r=nope,m=request", ConnTimeoMs: 1500})
	err := c.Connect("127.0.0.1", port)
	if err == nil || !strings.Contains(err.Error(), "stream not found") {
		t.Fatalf("expected reject 1404, got %v", err)
	}
}

func TestWrongPassphraseRejected(t *testing.T) {
	port := nextPort()
	startListener(t, port, Options{}, func(ns *Socket, peer, sid string) bool { return ns.SetPassphrase("correct-horse-battery") == nil })
	c, _ := NewSocket()
	defer c.Close()
	c.Apply(Options{Passphrase: "wrong-passphrase-123", ConnTimeoMs: 1500})
	if err := c.Connect("127.0.0.1", port); err == nil {
		t.Fatal("connected with wrong passphrase")
	}
}

func groupTest(t *testing.T, gt GroupType, filter string) {
	if !BondingSupported() {
		t.Skip("libsrt built without ENABLE_BONDING")
	}
	port := nextPort()
	_, ch := startListener(t, port, Options{GroupConnect: true, LatencyMs: 120}, func(ns *Socket, peer, sid string) bool { return true })
	g, err := NewGroup(gt)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	if err := g.Apply(Options{LatencyMs: 120, StreamID: "#!::r=cam,m=publish", PacketFilter: filter, GroupMinStableMs: 0}); err != nil {
		t.Fatal(err)
	}
	res, err := g.ConnectGroup([]Endpoint{{SourceIP: "127.0.0.1", Host: "127.0.0.1", Port: port, Weight: 10}, {SourceIP: "127.0.0.2", Host: "127.0.0.1", Port: port, Weight: 5}})
	if err != nil {
		t.Fatalf("connect_group: %v %+v", err, res)
	}
	a := <-ch
	if a.err != nil {
		t.Fatal(a.err)
	}
	defer a.s.Close()
	if !a.s.IsGroup() {
		t.Fatal("listener did not return a group handle")
	}
	if a.s.GroupType() != gt.String() {
		t.Fatalf("accepted group type %q", a.s.GroupType())
	}
	// Wait for the second member to join.
	var ms []Member
	for i := 0; i < 50; i++ {
		ms, _ = a.s.GroupMembers()
		if len(ms) == 2 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if len(ms) != 2 {
		t.Fatalf("listener side members: %+v", ms)
	}
	pump(t, g, a.s, 300)
	cm, err := g.GroupMembers()
	if err != nil || len(cm) != 2 {
		t.Fatalf("caller members %+v %v", cm, err)
	}
	states := map[string]int{}
	locals := map[string]bool{}
	for _, m := range cm {
		states[m.MemberState]++
		locals[strings.Split(m.Local, ":")[0]] = true
		st, err := MemberSocket(m.ID).Bstats(false)
		if err != nil {
			t.Fatalf("member bstats: %v", err)
		}
		t.Logf("%s member %d local=%s state=%s weight=%d sent=%d", gt, m.ID, m.Local, m.MemberState, m.Weight, st.PktSentTotal)
	}
	if !locals["127.0.0.1"] || !locals["127.0.0.2"] {
		t.Fatalf("source binding not applied: %+v", cm)
	}
	switch gt {
	case GroupBroadcast:
		if states["running"] != 2 {
			t.Fatalf("broadcast members %+v", cm)
		}
	case GroupBackup:
		if states["running"] != 1 || states["idle"] != 1 {
			t.Fatalf("backup members %+v", cm)
		}
	}
	// libsrt 1.5.7 returns zeroed counters for srt_bstats on a group handle;
	// per-member stats (above) are the real source.
	if gs, err := g.Bstats(false); err == nil && gs.PktSentTotal != 0 {
		t.Logf("note: group-handle bstats now populated (sent=%d)", gs.PktSentTotal)
	}
	if f := MemberSocket(ms[0].ID).PacketFilter(); filter != "" && f == "" {
		t.Logf("packet filter not negotiated on group member (requested %q)", filter)
	}
	_ = fmt.Sprint()
}

func TestGroupBroadcast(t *testing.T) { groupTest(t, GroupBroadcast, "") }
func TestGroupBackup(t *testing.T)    { groupTest(t, GroupBackup, "") }

// TestGroupBroadcastFEC documents a libsrt 1.5.7 limitation found while building
// this project: with a packet filter (FEC) on a BROADCAST group, the receiver gets
// mis-ordered/corrupted payloads and a member breaks within a few hundred packets.
// The edge agent therefore never enables FEC on broadcast groups. Run with
// SRT_PROBE_BROADCAST_FEC=1 to re-check on a newer libsrt.
func TestGroupBroadcastFEC(t *testing.T) {
	if os.Getenv("SRT_PROBE_BROADCAST_FEC") == "" {
		t.Skip("known libsrt limitation; set SRT_PROBE_BROADCAST_FEC=1 to probe")
	}
	groupTest(t, GroupBroadcast, "fec,cols:8,rows:4,layout:staircase,arq:always")
}
func TestGroupBackupFEC(t *testing.T) {
	groupTest(t, GroupBackup, "fec,cols:8,rows:4,layout:staircase,arq:always")
}
