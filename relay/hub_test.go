package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/surgepointprod/srt-relay/internal/control"
	"github.com/surgepointprod/srt-relay/internal/srt"
)

var testPort = 19500

func newTestHub(t *testing.T) *Hub {
	t.Helper()
	testPort += 3
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := NewHub(Config{SRTPort: testPort, SRTBind: "127.0.0.1", LatencyMs: 80, PeerIdleMs: 3000, OheadBWPct: 25}, store)
	if err := h.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	return h
}

func caller(t *testing.T, port int, sid, pass string) *srt.Socket {
	t.Helper()
	s, err := srt.NewSocket()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(srt.Options{StreamID: sid, Passphrase: pass, LatencyMs: 80, ConnTimeoMs: 2000}); err != nil {
		t.Fatal(err)
	}
	if err := s.Connect("127.0.0.1", port); err != nil {
		s.Close()
		t.Fatalf("connect %s: %v", sid, err)
	}
	t.Cleanup(s.Close)
	return s
}

func groupCaller(t *testing.T, gt srt.GroupType, port int, sid string) *srt.Socket {
	t.Helper()
	g, err := srt.NewGroup(gt)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(srt.Options{StreamID: sid, LatencyMs: 80}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.ConnectGroup([]srt.Endpoint{{SourceIP: "127.0.0.1", Host: "127.0.0.1", Port: port, Weight: 10}, {SourceIP: "127.0.0.2", Host: "127.0.0.1", Port: port, Weight: 5}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.Close)
	return g
}

func pkt(i int) []byte {
	b := bytes.Repeat([]byte{byte(i % 251)}, 1316)
	b[0], b[1] = byte(i>>8), byte(i)
	return b
}

func collect(t *testing.T, s *srt.Socket, n int, out *[][]byte, wg *sync.WaitGroup) {
	defer wg.Done()
	buf := make([]byte, 1500)
	for len(*out) < n {
		k, err := s.Recv(buf)
		if err != nil {
			return
		}
		*out = append(*out, append([]byte(nil), buf[:k]...))
	}
}

func TestRelayFanOutSingleAndGroupSubscribers(t *testing.T) {
	h := newTestHub(t)
	if _, err := h.CreateStream(StreamDef{Name: "cam-a"}); err != nil {
		t.Fatal(err)
	}
	sub1 := caller(t, h.cfg.SRTPort, control.StreamID("cam-a", "request", "trailer"), "")
	var sub2 *srt.Socket
	if h.bonding {
		sub2 = groupCaller(t, srt.GroupBroadcast, h.cfg.SRTPort, control.StreamID("cam-a", "request", "multiwan"))
	} else {
		sub2 = caller(t, h.cfg.SRTPort, control.StreamID("cam-a", "request", "second"), "")
	}
	time.Sleep(300 * time.Millisecond)
	const N = 2000
	var got1, got2 [][]byte
	var wg sync.WaitGroup
	wg.Add(2)
	go collect(t, sub1, N, &got1, &wg)
	go collect(t, sub2, N, &got2, &wg)
	pub := caller(t, h.cfg.SRTPort, control.StreamID("cam-a", "publish", "edge"), "")
	for i := 0; i < N; i++ {
		if _, err := pub.Send(pkt(i)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("timeout: sub1 %d sub2 %d", len(got1), len(got2))
	}
	for i := 0; i < N; i++ {
		if !bytes.Equal(got1[i], pkt(i)) || !bytes.Equal(got2[i], pkt(i)) {
			t.Fatalf("packet %d differs", i)
		}
	}
	time.Sleep(1500 * time.Millisecond)
	v, ok := h.Stream("cam-a", 10)
	if !ok || v.Uplink == nil || len(v.Downlinks) != 2 {
		t.Fatalf("view %+v", v)
	}
	if v.Uplink.Sample == nil || v.Uplink.Totals.Packets < N || v.Uplink.LatencyMs != 80 {
		t.Fatalf("uplink stats %+v", v.Uplink)
	}
	if v.Profile != "ultra_low_latency" || v.Forwarded < N {
		t.Fatalf("profile %s forwarded %d", v.Profile, v.Forwarded)
	}
	for _, d := range v.Downlinks {
		if d.Sample == nil || d.Totals.Packets < N {
			t.Fatalf("downlink stats %+v", d)
		}
	}
	if h.bonding {
		var g *ConnView
		for i := range v.Downlinks {
			if v.Downlinks[i].Group != "" {
				g = &v.Downlinks[i]
			}
		}
		if g == nil || g.Group != "broadcast" || len(g.Members) != 2 {
			t.Fatalf("group subscriber %+v", g)
		}
		for _, m := range g.Members {
			if m.MemberState != "running" || m.Sample == nil {
				t.Fatalf("member %+v", m)
			}
		}
	}
	if len(v.Paths) != 2 {
		t.Fatalf("latency paths %+v", v.Paths)
	}
	for _, p := range v.Paths {
		if p.UplinkLatencyMs != 80 || p.DownlinkLatencyMs < 80 || p.TotalMs < 160 || p.TotalMs > 200 {
			t.Fatalf("path %+v", p)
		}
	}
	t.Logf("paths: %+v transit %.1f us", v.Paths, v.TransitUs)
}

func TestRelayGroupPublisherBackup(t *testing.T) {
	h := newTestHub(t)
	if !h.bonding {
		t.Skip("libsrt without bonding")
	}
	h.CreateStream(StreamDef{Name: "cam-b"})
	sub := caller(t, h.cfg.SRTPort, control.StreamID("cam-b", "request", ""), "")
	pub := groupCaller(t, srt.GroupBackup, h.cfg.SRTPort, control.StreamID("cam-b", "publish", "edge"))
	var got [][]byte
	var wg sync.WaitGroup
	wg.Add(1)
	go collect(t, sub, 500, &got, &wg)
	for i := 0; i < 500; i++ {
		pub.Send(pkt(i))
		time.Sleep(time.Millisecond)
	}
	wg.Wait()
	time.Sleep(1500 * time.Millisecond)
	v, _ := h.Stream("cam-b", 0)
	if v.Uplink == nil || v.Uplink.Group != "backup" || len(v.Uplink.Members) != 2 {
		t.Fatalf("%+v", v.Uplink)
	}
	// Only send while checking so exactly one link (the active one) carries media.
	go func() {
		for i := 0; i < 1500; i++ {
			pub.Send(pkt(i))
			time.Sleep(time.Millisecond)
		}
	}()
	time.Sleep(2200 * time.Millisecond)
	v, _ = h.Stream("cam-b", 0)
	active := 0
	for _, m := range v.Uplink.Members {
		t.Logf("receiver-side member %d state=%s active=%v", m.ID, m.MemberState, m.Active)
		if m.Active {
			active++
		}
	}
	if active != 1 {
		t.Fatalf("backup: %d active members, want 1", active)
	}
	if v.Uplink.Sample == nil || v.Uplink.Sample.Packets == 0 && v.Uplink.Totals.Packets < 500 {
		t.Fatalf("aggregate sample %+v totals %+v", v.Uplink.Sample, v.Uplink.Totals)
	}
}

func TestRelayRejectsUnknownAndWrongPassphrase(t *testing.T) {
	h := newTestHub(t)
	h.CreateStream(StreamDef{Name: "secure", Passphrase: "launch-day-secret"})
	s, _ := srt.NewSocket()
	defer s.Close()
	s.Apply(srt.Options{StreamID: control.StreamID("missing", "publish", ""), ConnTimeoMs: 1500})
	if err := s.Connect("127.0.0.1", h.cfg.SRTPort); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("unknown stream: %v", err)
	}
	s2, _ := srt.NewSocket()
	defer s2.Close()
	s2.Apply(srt.Options{StreamID: control.StreamID("secure", "publish", ""), Passphrase: "wrong-secret-123", ConnTimeoMs: 1500})
	if err := s2.Connect("127.0.0.1", h.cfg.SRTPort); err == nil {
		t.Fatal("wrong passphrase accepted")
	}
	ok := caller(t, h.cfg.SRTPort, control.StreamID("secure", "publish", ""), "launch-day-secret")
	if !ok.Encrypted() {
		t.Fatal("not encrypted")
	}
}

func TestFixedPortListener(t *testing.T) {
	h := newTestHub(t)
	if _, err := h.CreateStream(StreamDef{Name: "legacy", PublishPort: h.cfg.SRTPort + 1, PlayPort: h.cfg.SRTPort + 2}); err != nil {
		t.Fatal(err)
	}
	sub := caller(t, h.cfg.SRTPort+2, "", "")
	pub := caller(t, h.cfg.SRTPort+1, "", "")
	var got [][]byte
	var wg sync.WaitGroup
	wg.Add(1)
	go collect(t, sub, 100, &got, &wg)
	for i := 0; i < 100; i++ {
		pub.Send(pkt(i))
		time.Sleep(time.Millisecond)
	}
	wg.Wait()
	if len(got) != 100 {
		t.Fatal(len(got))
	}
	h.DeleteStream("legacy")
}

func TestAPI(t *testing.T) {
	h := newTestHub(t)
	api := NewAPI(h, Config{Password: "pw-test-123", EdgeToken: "edge-tok", SRTPort: h.cfg.SRTPort, WebDir: t.TempDir()})
	srv := httptest.NewServer(api.Routes())
	defer srv.Close()
	cl := srv.Client()
	do := func(method, path, body string, hdr map[string]string, cookie *http.Cookie) (*http.Response, map[string]any) {
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		resp, err := cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var m map[string]any
		var raw json.RawMessage
		json.NewDecoder(resp.Body).Decode(&raw)
		json.Unmarshal(raw, &m)
		return resp, m
	}
	if r, _ := do("GET", "/api/streams", "", nil, nil); r.StatusCode != 401 {
		t.Fatalf("unauth list: %d", r.StatusCode)
	}
	if r, _ := do("POST", "/api/login", `{"password":"nope"}`, nil, nil); r.StatusCode != 401 {
		t.Fatal("bad password accepted")
	}
	r, _ := do("POST", "/api/login", `{"password":"pw-test-123"}`, nil, nil)
	var ck *http.Cookie
	for _, c := range r.Cookies() {
		if c.Name == sessionCookie {
			ck = c
		}
	}
	if ck == nil || !ck.HttpOnly {
		t.Fatal("no session cookie")
	}
	if r, m := do("POST", "/api/streams", `{"name":"cam-x","passphrase":"short"}`, nil, ck); r.StatusCode != 400 {
		t.Fatalf("short passphrase: %d %v", r.StatusCode, m)
	}
	if r, m := do("POST", "/api/streams", `{"name":"cam-x","passphrase":"long-enough-pass"}`, nil, ck); r.StatusCode != 201 || m["profile"] != "ultra_low_latency" {
		t.Fatalf("create: %d %v", r.StatusCode, m)
	}
	if r, _ := do("POST", "/api/streams", `{"name":"cam-x"}`, nil, ck); r.StatusCode != 409 {
		t.Fatal("duplicate accepted")
	}
	req, _ := http.NewRequest("GET", srv.URL+"/api/streams/cam-x/urls", nil)
	req.AddCookie(ck)
	resp, _ := cl.Do(req)
	var urls []DeviceURL
	json.NewDecoder(resp.Body).Decode(&urls)
	resp.Body.Close()
	if len(urls) != 4 || !strings.Contains(urls[0].URL, "streamid=%23%21%3A%3Ar%3Dcam-x%2Cm%3Dpublish") || urls[0].Fields["Passphrase"] != "long-enough-pass" {
		t.Fatalf("urls %+v", urls)
	}
	if r, _ := do("POST", "/api/streams/cam-x/profile", `{"profile":"balanced"}`, nil, ck); r.StatusCode != 200 {
		t.Fatal("profile")
	}
	// Edge heartbeat + remote config round trip.
	hb := `{"id":"cam-x-edge","role":"sender","stream":"cam-x","srt":{"wan_links":2},"config":{"version":0,"latency_ms":120,"fec":"","abr":{"enabled":true,"min_kbps":3000,"max_kbps":10000}}}`
	if r, _ := do("POST", "/api/edge/heartbeat", hb, nil, nil); r.StatusCode != 401 {
		t.Fatal("heartbeat without token accepted")
	}
	r, m := do("POST", "/api/edge/heartbeat", hb, map[string]string{"Authorization": "Bearer edge-tok"}, nil)
	cfg := m["config"].(map[string]any)
	if r.StatusCode != 200 || cfg["version"].(float64) != 1 || cfg["latency_ms"].(float64) != 120 {
		t.Fatalf("hb: %d %v", r.StatusCode, m)
	}
	if r, m := do("POST", "/api/edges/cam-x-edge/config", `{"multi_wan":"broadcast","fec":"fec,cols:8,rows:4,layout:staircase,arq:always"}`, nil, ck); r.StatusCode != 400 {
		t.Fatalf("broadcast+fec should be refused: %v", m)
	}
	if r, m := do("POST", "/api/edges/cam-x-edge/config", `{"latency_ms":100,"fec":"fec,cols:8,rows:4,layout:staircase,arq:always","abr":{"enabled":true,"min_kbps":2000,"max_kbps":8000}}`, nil, ck); r.StatusCode != 200 || m["version"].(float64) != 2 || m["preset"] != "custom" {
		t.Fatalf("apply: %d %v", r.StatusCode, m)
	}
	if r, m := do("POST", "/api/edges/cam-x-edge/config", `{"preset":"ultra_low_latency"}`, nil, ck); r.StatusCode != 200 || m["multi_wan"] != "broadcast" || m["fec"] != "" {
		t.Fatalf("ULL preset with 2 WAN links -> broadcast, FEC off: %v", m)
	}
	_, m = do("POST", "/api/edge/heartbeat", hb, map[string]string{"Authorization": "Bearer edge-tok"}, nil)
	if m["config"].(map[string]any)["version"].(float64) != 3 {
		t.Fatalf("edge did not receive v3: %v", m)
	}
	if r, _ := do("POST", "/api/edges/cam-x-edge/config", `{"fec":"rm -rf"}`, nil, ck); r.StatusCode != 400 {
		t.Fatal("invalid FEC accepted")
	}
	if r, _ := do("DELETE", "/api/streams/cam-x", "", nil, ck); r.StatusCode != 200 {
		t.Fatal("delete")
	}
}
