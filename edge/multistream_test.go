package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/surgepointprod/srt-relay/internal/control"
)

func TestLogBufferRingAndQuery(t *testing.T) {
	b := NewLogBuffer(5)
	for i := 1; i <= 7; i++ {
		ch := "cam-1"
		if i%2 == 0 {
			ch = "cam-2"
		}
		b.Append("info", ch, "msg-"+string(rune('0'+i)))
	}
	if b.LatestSeq() != 7 {
		t.Fatalf("latest seq = %d, want 7", b.LatestSeq())
	}
	all, latest := b.Query(10, 0, "")
	if latest != 7 || len(all) != 5 || all[0].Seq != 3 || all[4].Seq != 7 {
		t.Fatalf("ring wrap failed: latest=%d entries=%+v", latest, all)
	}
	inc, _ := b.Query(2, 4, "")
	if len(inc) != 2 || inc[0].Seq != 5 || inc[1].Seq != 6 {
		t.Fatalf("since_seq incremental failed: %+v", inc)
	}
	ch2, _ := b.Query(10, 0, "cam-2")
	if len(ch2) != 2 || ch2[0].Seq != 4 || ch2[1].Seq != 6 {
		t.Fatalf("channel filter failed: %+v", ch2)
	}

	// Verify logSinkWriter parses timestamps, [ch:...] prefix, and levels.
	b2 := NewLogBuffer(10)
	w := &logSinkWriter{buf: b2}
	_, _ = w.Write([]byte("2026/12/18 00:18:39 [ch:rx-1] srt: connection lost\n2026/12/18 00:18:40 srt-edge: not connecting\n"))
	ents, _ := b2.Query(10, 0, "")
	if len(ents) != 2 {
		t.Fatalf("sink entries = %d, want 2", len(ents))
	}
	if ents[0].Channel != "rx-1" || ents[0].Level != "error" || ents[0].Msg != "srt: connection lost" {
		t.Fatalf("entry 0 = %+v", ents[0])
	}
	if ents[1].Channel != "" || ents[1].Level != "warn" {
		t.Fatalf("entry 1 = %+v", ents[1])
	}
}

func TestBackwardCompatSingleStreamConfig(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.json")
	legacy := `{
		"id": "trailer-pve-rx1",
		"name": "Trailer PVE receiver",
		"role": "receiver",
		"stream": "cam-test",
		"passphrase": "legacy-secret-pass",
		"relay": {"host": "127.0.0.1", "srt_port": 1, "api": "", "token": ""},
		"output": {"mode": "udp", "udp": "127.0.0.1:5000"}
	}`
	if err := os.WriteFile(p, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	_, ts := newTestServer(t, p)

	code, cfg := call(t, "GET", ts.URL+"/api/config", nil)
	if code != 200 || cfg["stream"] != "cam-test" || cfg["has_passphrase"] != true || cfg["passphrase"] != "" {
		t.Fatalf("legacy GET /api/config: %d %+v", code, cfg)
	}
	chs := cfg["channels"].([]any)
	if len(chs) != 1 {
		t.Fatalf("expected 1 synthesized channel, got %d", len(chs))
	}
	ch0 := chs[0].(map[string]any)
	if ch0["id"] != "default" || ch0["stream"] != "cam-test" || ch0["has_passphrase"] != true {
		t.Fatalf("synthesized channel: %+v", ch0)
	}

	// Top-level profile shorthand update (like Andrew's curl command) still works and preserves passphrase.
	code, resp := call(t, "PUT", ts.URL+"/api/config", map[string]any{"profile": "high_resilience"})
	if code != 200 {
		t.Fatalf("profile shorthand PUT failed: %d %+v", code, resp)
	}
	b, _ := os.ReadFile(p)
	if !bytes.Contains(b, []byte("legacy-secret-pass")) || !bytes.Contains(b, []byte("high_resilience")) {
		t.Fatalf("saved file missing passphrase or profile: %s", b)
	}
}

func TestMultiStreamCRUDAndIndependentReload(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.json")
	s, ts := newTestServer(t, p)

	// 1. Save initial 2-channel config.
	code, r := call(t, "PUT", ts.URL+"/api/config", map[string]any{
		"id":   "trailer-multi",
		"name": "Trailer Multi",
		"relay": map[string]any{
			"host":     "127.0.0.1",
			"srt_port": 1,
			"token":    "super-secret-edge-token",
		},
		"channels": []map[string]any{
			{
				"id":         "cam-1",
				"name":       "Camera 1",
				"role":       "receiver",
				"stream":     "stream-1",
				"passphrase": "pass-one-12345",
				"profile":    "balanced",
				"output":     map[string]any{"mode": "udp", "udp": "127.0.0.1:5001"},
			},
			{
				"id":         "cam-2",
				"name":       "Camera 2",
				"role":       "receiver",
				"stream":     "stream-2",
				"passphrase": "pass-two-12345",
				"profile":    "balanced",
				"output":     map[string]any{"mode": "udp", "udp": "127.0.0.1:5002"},
			},
		},
	})
	if code != 200 {
		t.Fatalf("PUT 2-channel config failed: %d %+v", code, r)
	}
	if len(s.workers) != 2 || s.channelStarts["cam-1"] != 1 || s.channelStarts["cam-2"] != 1 {
		t.Fatalf("expected 2 running workers with 1 start each, got workers=%d starts=%+v", len(s.workers), s.channelStarts)
	}

	// 2. Update ONLY cam-2 via PUT /api/channels/cam-2 with blank passphrase:
	// cam-1 must NOT restart; cam-2 MUST restart and keep its passphrase.
	code, r = call(t, "PUT", ts.URL+"/api/channels/cam-2", map[string]any{
		"profile":    "high_resilience",
		"latency_ms": 900,
		"passphrase": "",
	})
	if code != 200 {
		t.Fatalf("PUT /api/channels/cam-2 failed: %d %+v", code, r)
	}
	if s.channelStarts["cam-1"] != 1 {
		t.Fatalf("cam-1 was interrupted! starts=%d, want 1", s.channelStarts["cam-1"])
	}
	if s.channelStarts["cam-2"] != 2 {
		t.Fatalf("cam-2 did not reload! starts=%d, want 2", s.channelStarts["cam-2"])
	}
	b, _ := os.ReadFile(p)
	if !bytes.Contains(b, []byte("pass-two-12345")) || !bytes.Contains(b, []byte("super-secret-edge-token")) {
		t.Fatalf("secrets were not preserved on channel update: %s", b)
	}

	// 3. Add cam-3 with blank ID (auto-generated slug) and SRT listen output.
	code, r = call(t, "POST", ts.URL+"/api/channels", map[string]any{
		"role":   "receiver",
		"stream": "Cam 3 Main",
		"output": map[string]any{"mode": "srt", "srt_listen": "127.0.0.1:17101"},
	})
	if code != 400 { // spaces in stream rejected
		t.Fatalf("expected 400 for spaces in stream, got %d", code)
	}
	code, r = call(t, "POST", ts.URL+"/api/channels", map[string]any{
		"role":   "receiver",
		"stream": "cam-3-main",
		"output": map[string]any{"mode": "srt", "srt_listen": "127.0.0.1:17101"},
	})
	if code != 201 {
		t.Fatalf("POST /api/channels failed: %d %+v", code, r)
	}
	added := r["channel"].(map[string]any)
	if added["id"] != "cam-3-main" {
		t.Fatalf("auto id = %v, want cam-3-main", added["id"])
	}
	if s.channelStarts["cam-1"] != 1 || s.channelStarts["cam-2"] != 2 || s.channelStarts["cam-3-main"] != 1 {
		t.Fatalf("adding cam-3 interrupted existing channels: %+v", s.channelStarts)
	}

	// 4. Reject duplicate ID (409) and duplicate srt_listen port (400).
	code, _ = call(t, "POST", ts.URL+"/api/channels", map[string]any{
		"id":     "cam-1",
		"role":   "receiver",
		"stream": "stream-dup",
		"output": map[string]any{"mode": "udp", "udp": "127.0.0.1:5009"},
	})
	if code != 409 {
		t.Fatalf("expected 409 for duplicate channel id, got %d", code)
	}
	code, _ = call(t, "POST", ts.URL+"/api/channels", map[string]any{
		"id":     "cam-4",
		"role":   "receiver",
		"stream": "stream-4",
		"output": map[string]any{"mode": "srt", "srt_listen": "0.0.0.0:17101"},
	})
	if code != 400 {
		t.Fatalf("expected 400 for duplicate srt_listen port, got %d", code)
	}

	// 5. Reconnect only cam-2 -> cam-1 and cam-3-main stay untouched.
	code, _ = call(t, "POST", ts.URL+"/api/channels/cam-2/reconnect", nil)
	if code != 200 {
		t.Fatalf("reconnect cam-2 failed: %d", code)
	}
	if s.channelStarts["cam-1"] != 1 || s.channelStarts["cam-2"] != 3 || s.channelStarts["cam-3-main"] != 1 {
		t.Fatalf("single-channel reconnect affected other channels: %+v", s.channelStarts)
	}

	// 6. Delete cam-3-main -> only cam-3-main stops.
	code, _ = call(t, "DELETE", ts.URL+"/api/channels/cam-3-main", nil)
	if code != 200 || len(s.workers) != 2 || s.channelStarts["cam-1"] != 1 {
		t.Fatalf("delete cam-3-main: code=%d workers=%d starts=%+v", code, len(s.workers), s.channelStarts)
	}

	// 7. Verify GET /api/logs returns entries and never leaks secrets.
	code, logsResp := call(t, "GET", ts.URL+"/api/logs?limit=50", nil)
	if code != 200 {
		t.Fatalf("GET /api/logs: %d", code)
	}
	entries := logsResp["entries"].([]any)
	if len(entries) == 0 {
		t.Fatalf("expected non-empty logs")
	}
	rawLogs, _ := json.Marshal(logsResp)
	if strings.Contains(string(rawLogs), "pass-one-12345") || strings.Contains(string(rawLogs), "super-secret-edge-token") {
		t.Fatalf("secret leaked into logs: %s", rawLogs)
	}
}

func TestRemoteConfigSyncAndReconnect(t *testing.T) {
	var mu sync.Mutex
	var lastHB control.Heartbeat
	var hbCount int
	var desired *control.RemoteConfig
	var cmds []control.EdgeCommand
	var receivedLogs []control.LogEntry

	mockRelay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/edge/heartbeat" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer relay-tok-999" {
			w.WriteHeader(401)
			return
		}
		var hb control.Heartbeat
		if err := json.NewDecoder(r.Body).Decode(&hb); err != nil {
			w.WriteHeader(400)
			return
		}
		mu.Lock()
		hbCount++
		lastHB = hb
		var maxSeq uint64
		for _, e := range hb.Logs {
			receivedLogs = append(receivedLogs, e)
			if e.Seq > maxSeq {
				maxSeq = e.Seq
			}
		}
		resp := control.HeartbeatResponse{
			ServerTime: time.Now().UnixMilli(),
			AckLogSeq:  maxSeq,
		}
		if desired != nil && desired.ConfigRev > hb.ConfigRev {
			cp := *desired
			resp.DesiredConfig = &cp
		}
		if len(cmds) > 0 {
			resp.Commands = append([]control.EdgeCommand(nil), cmds...)
			cmds = nil
		}
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer mockRelay.Close()

	// Start edge with 0 channels (unconfigured) but relay.api + relay.token set!
	p := filepath.Join(t.TempDir(), "config.json")
	initCfg := map[string]any{
		"id":   "remote-edge-1",
		"name": "Remote Edge",
		"relay": map[string]any{
			"host":         "127.0.0.1",
			"srt_port":     1,
			"api":          mockRelay.URL,
			"token":        "relay-tok-999",
			"heartbeat_ms": 80,
		},
	}
	b, _ := json.Marshal(initCfg)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := NewSupervisor(p, "", "")
	s.base = ctx
	s.start()
	defer s.stop()

	waitFor := func(desc string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if cond() {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for: %s", desc)
	}

	// 1. Even with 0 channels, heartbeatLoop runs and ships initial logs!
	waitFor("unconfigured edge heartbeat", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return hbCount >= 1 && lastHB.State == "unconfigured" && len(receivedLogs) > 0
	})

	// 2. Push valid remote config rev 1 with 2 channels.
	en := true
	mu.Lock()
	desired = &control.RemoteConfig{
		ConfigRev: 1,
		ID:        "remote-edge-1",
		Name:      "Remote Edge v1",
		Relay:     control.RelayConfig{Host: "127.0.0.1", SRTPort: 1, API: mockRelay.URL, HeartbeatMs: 80},
		Channels: []control.ChannelConfig{
			{ID: "ch1", Enabled: &en, Role: "receiver", Stream: "s1", Passphrase: "secret-ch1-pass", Output: control.OutputConfig{Mode: "udp", UDP: "127.0.0.1:5101"}},
			{ID: "ch2", Enabled: &en, Role: "receiver", Stream: "s2", Passphrase: "secret-ch2-pass", Output: control.OutputConfig{Mode: "udp", UDP: "127.0.0.1:5102"}},
		},
	}
	mu.Unlock()

	waitFor("remote config rev 1 applied", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return lastHB.ConfigRev == 1 && len(lastHB.Channels) == 2
	})
	if s.channelStarts["ch1"] != 1 || s.channelStarts["ch2"] != 1 {
		t.Fatalf("expected 1 start each, got %+v", s.channelStarts)
	}

	// 3. Push invalid remote config rev 2 (duplicate srt_listen port) -> rejected, error reported, workers untouched.
	mu.Lock()
	desired = &control.RemoteConfig{
		ConfigRev: 2,
		ID:        "remote-edge-1",
		Relay:     control.RelayConfig{Host: "127.0.0.1", SRTPort: 1, API: mockRelay.URL, HeartbeatMs: 80},
		Channels: []control.ChannelConfig{
			{ID: "ch1", Enabled: &en, Role: "receiver", Stream: "s1", Output: control.OutputConfig{Mode: "srt", SRTListen: "0.0.0.0:17200"}},
			{ID: "ch2", Enabled: &en, Role: "receiver", Stream: "s2", Output: control.OutputConfig{Mode: "srt", SRTListen: "0.0.0.0:17200"}},
		},
	}
	mu.Unlock()

	waitFor("remote config rev 2 error reported", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return lastHB.ConfigRev == 1 && strings.Contains(lastHB.LastRemoteConfigError, "duplicate output.srt_listen")
	})

	// 4. Push valid rev 3 updating ONLY ch2 with blank passphrases -> ch1 untouched, secrets preserved, error cleared.
	mu.Lock()
	desired = &control.RemoteConfig{
		ConfigRev: 3,
		ID:        "remote-edge-1",
		Name:      "Remote Edge v3",
		Relay:     control.RelayConfig{Host: "127.0.0.1", SRTPort: 1, API: mockRelay.URL, HeartbeatMs: 80},
		Channels: []control.ChannelConfig{
			{ID: "ch1", Enabled: &en, Role: "receiver", Stream: "s1", Output: control.OutputConfig{Mode: "udp", UDP: "127.0.0.1:5101"}},
			{ID: "ch2", Enabled: &en, Role: "receiver", Stream: "s2", Profile: "high_resilience", LatencyMs: 800, Output: control.OutputConfig{Mode: "udp", UDP: "127.0.0.1:5102"}},
		},
	}
	mu.Unlock()

	waitFor("remote config rev 3 applied", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return lastHB.ConfigRev == 3 && lastHB.LastRemoteConfigError == ""
	})
	if s.channelStarts["ch1"] != 1 || s.channelStarts["ch2"] != 2 {
		t.Fatalf("expected ch1=1 ch2=2, got %+v", s.channelStarts)
	}
	saved, _ := os.ReadFile(p)
	if !bytes.Contains(saved, []byte("secret-ch1-pass")) || !bytes.Contains(saved, []byte("secret-ch2-pass")) || !bytes.Contains(saved, []byte("relay-tok-999")) {
		t.Fatalf("secrets lost on remote config apply: %s", saved)
	}

	// 5. Queue remote reconnect command for ch1 only.
	mu.Lock()
	cmds = []control.EdgeCommand{{ID: "cmd-abc", Type: "reconnect", ChannelID: "ch1"}}
	mu.Unlock()

	waitFor("remote reconnect ch1", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.channelStarts["ch1"] == 2
	})
	if s.channelStarts["ch2"] != 2 {
		t.Fatalf("ch2 should not have reconnected: %+v", s.channelStarts)
	}
}
