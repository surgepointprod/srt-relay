package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/surgepointprod/srt-relay/internal/control"
)

func TestRelayEdgeControlAndLogsAPI(t *testing.T) {
	st, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hub := NewHub(Config{SRTPort: 9000}, st)
	api := NewAPI(hub, Config{SRTPort: 9000, Password: "", EdgeToken: "edge-tok"})
	ts := httptest.NewServer(api.Routes())
	defer ts.Close()

	postJSON := func(method, path string, body any, auth string) (int, map[string]any) {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req, _ := http.NewRequest(method, ts.URL+path, &buf)
		req.Header.Set("Content-Type", "application/json")
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	// 1. Edge sends heartbeat with 2 channels, sanitized device_config, and 2 logs.
	en := true
	hb := control.Heartbeat{
		ID:         "trailer-1",
		Name:       "Trailer 1",
		Role:       "receiver",
		Stream:     "cam-a",
		Version:    "0.2.0",
		SRTVersion: "1.5.7",
		State:      "connected",
		ConfigRev:  0,
		Channels: []control.ChannelTelemetry{
			{ID: "ch1", Enabled: true, Role: "receiver", Stream: "cam-a", State: "connected", SRT: control.SRTStatus{Connected: true, WANLinks: 1}},
			{ID: "ch2", Enabled: true, Role: "receiver", Stream: "cam-b", State: "connected", SRT: control.SRTStatus{Connected: true, WANLinks: 2}},
		},
		DeviceConfig: &control.RemoteConfig{
			ID:    "trailer-1",
			Name:  "Trailer 1",
			Relay: control.RelayConfig{Host: "3.20.52.16", SRTPort: 9000, API: "http://3.20.52.16", HasToken: true},
			Channels: []control.ChannelConfig{
				{ID: "ch1", Enabled: &en, Role: "receiver", Stream: "cam-a", HasPassphrase: true, Output: control.OutputConfig{Mode: "udp", UDP: "10.19.69.140:5000"}},
				{ID: "ch2", Enabled: &en, Role: "receiver", Stream: "cam-b", Output: control.OutputConfig{Mode: "srt", SRTListen: "0.0.0.0:7002"}},
			},
		},
		Logs: []control.LogEntry{
			{Seq: 1, TS: time.Now().UTC().Format(time.RFC3339), Level: "info", Channel: "ch1", Msg: "connected"},
			{Seq: 2, TS: time.Now().UTC().Format(time.RFC3339), Level: "warn", Channel: "ch2", Msg: "reconnecting"},
		},
	}
	code, hbResp := postJSON("POST", "/api/edge/heartbeat", hb, "edge-tok")
	if code != 200 || hbResp["ack_log_seq"].(float64) != 2 {
		t.Fatalf("heartbeat resp: %d %+v", code, hbResp)
	}

	// 2. ForStream / WANLinks recognize multi-stream channels.
	if got := hub.edges.ForStream("cam-b"); len(got) != 1 || got[0] != "trailer-1" {
		t.Fatalf("ForStream(cam-b) = %v, want [trailer-1]", got)
	}
	if wl := hub.edges.WANLinks("cam-b", "receiver"); wl != 2 {
		t.Fatalf("WANLinks(cam-b) = %d, want 2", wl)
	}

	// 3. GET /api/edges/{id} returns enriched view; unknown returns 404.
	code, ev := postJSON("GET", "/api/edges/trailer-1", nil, "")
	if code != 200 || ev["online"] != true || ev["state"] != "connected" || len(ev["channels"].([]any)) != 2 {
		t.Fatalf("GET /api/edges/trailer-1: %d %+v", code, ev)
	}
	code, _ = postJSON("GET", "/api/edges/nope", nil, "")
	if code != 404 {
		t.Fatalf("expected 404 for unknown edge, got %d", code)
	}

	// 4. GET /api/edges/{id}/logs with channel filter and since_seq.
	code, lr := postJSON("GET", "/api/edges/trailer-1/logs?channel=ch2", nil, "")
	if code != 200 || len(lr["entries"].([]any)) != 1 || lr["latest_seq"].(float64) != 2 {
		t.Fatalf("GET /api/edges/trailer-1/logs: %d %+v", code, lr)
	}

	// 5. PUT /api/edges/{id}/config validates, bumps pending_config_rev, and never echoes secrets.
	code, _ = postJSON("PUT", "/api/edges/trailer-1/config", control.RemoteConfig{
		Channels: []control.ChannelConfig{
			{ID: "ch1", Role: "receiver", Stream: "cam-a", Output: control.OutputConfig{Mode: "srt", SRTListen: "0.0.0.0:7001"}},
			{ID: "ch2", Role: "receiver", Stream: "cam-b", Output: control.OutputConfig{Mode: "srt", SRTListen: "0.0.0.0:7001"}},
		},
	}, "")
	if code != 400 {
		t.Fatalf("expected 400 for duplicate srt_listen, got %d", code)
	}

	code, pr := postJSON("PUT", "/api/edges/trailer-1/config", control.RemoteConfig{
		Name: "Trailer 1 Updated",
		Channels: []control.ChannelConfig{
			{ID: "ch1", Role: "receiver", Stream: "cam-a", Passphrase: "brand-new-secret-123", Output: control.OutputConfig{Mode: "udp", UDP: "10.19.69.140:5000"}},
		},
	}, "")
	if code != 200 || pr["pending_config_rev"].(float64) != 1 {
		t.Fatalf("PUT /api/edges/trailer-1/config: %d %+v", code, pr)
	}
	rawPR, _ := json.Marshal(pr)
	if bytes.Contains(rawPR, []byte("brand-new-secret-123")) {
		t.Fatalf("PUT response leaked passphrase: %s", rawPR)
	}

	// 6. Queue reconnect command and verify next heartbeat delivers both desired_config and commands.
	code, rr := postJSON("POST", "/api/edges/trailer-1/reconnect", map[string]string{"channel_id": "ch1"}, "")
	if code != 200 || rr["ok"] != true || rr["channel_id"] != "ch1" {
		t.Fatalf("POST reconnect: %d %+v", code, rr)
	}

	hb.Logs = nil
	code, hbResp = postJSON("POST", "/api/edge/heartbeat", hb, "edge-tok")
	if code != 200 {
		t.Fatalf("heartbeat 2: %d", code)
	}
	dc := hbResp["desired_config"].(map[string]any)
	if dc["config_rev"].(float64) != 1 {
		t.Fatalf("expected desired_config rev 1, got %+v", dc)
	}
	cmds := hbResp["commands"].([]any)
	if len(cmds) != 1 || cmds[0].(map[string]any)["type"] != "reconnect" {
		t.Fatalf("expected 1 reconnect command, got %+v", cmds)
	}

	// 7. Edge reports applied config_rev=1 -> desired_config stops being sent and pending becomes false.
	hb.ConfigRev = 1
	code, hbResp = postJSON("POST", "/api/edge/heartbeat", hb, "edge-tok")
	if code != 200 || hbResp["desired_config"] != nil || hbResp["commands"] != nil {
		t.Fatalf("heartbeat 3 should have no pending config/commands: %+v", hbResp)
	}
	code, cfgView := postJSON("GET", "/api/edges/trailer-1/config", nil, "")
	if code != 200 || cfgView["applied_config_rev"].(float64) != 1 || cfgView["pending_config_rev"].(float64) != 1 {
		t.Fatalf("GET /api/edges/trailer-1/config: %d %+v", code, cfgView)
	}
}
