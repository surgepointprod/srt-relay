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
	"testing"
	"time"
)

func newTestServer(t *testing.T, cfgPath string) (*Supervisor, *httptest.Server) {
	t.Helper()
	s := NewSupervisor(cfgPath, "", "")
	s.base = context.Background()
	s.start()
	ts := httptest.NewServer((&webServer{s: s}).routes())
	t.Cleanup(func() { ts.Close(); s.stop() })
	return s, ts
}

func call(t *testing.T, method, url string, body any) (int, map[string]any) {
	t.Helper()
	var rdr *bytes.Reader
	switch b := body.(type) {
	case nil:
		rdr = bytes.NewReader(nil)
	case string:
		rdr = bytes.NewReader([]byte(b))
	default:
		j, _ := json.Marshal(b)
		rdr = bytes.NewReader(j)
	}
	req, _ := http.NewRequest(method, url, rdr)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var m map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&m)
	return resp.StatusCode, m
}

const placeholderCfg = `{
  "id": "trailer-pve-rx1", "name": "Trailer PVE receiver", "role": "receiver",
  "stream": "<stream name, e.g. cam-test>", "passphrase": "<stream passphrase from the dashboard>",
  "relay": {"host": "<relay IP or hostname, e.g. 3.20.52.16>", "srt_port": 9000, "api": "http://<relay IP or hostname>", "token": "<RELAY_EDGE_TOKEN>"},
  "output": {"mode": "udp", "udp": "127.0.0.1:5000"}
}`

func TestUnconfiguredStartup(t *testing.T) {
	for _, tc := range []struct {
		name, content string
		write         bool
	}{
		{"missing", "", false},
		{"trailer placeholders", placeholderCfg, true},
		{"example.com", `{"role":"receiver","stream":"cam-a","relay":{"host":"relay.example.com","token":"<RELAY_EDGE_TOKEN>"}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "etc", "config.json")
			if tc.write {
				_ = os.MkdirAll(filepath.Dir(p), 0o755)
				if err := os.WriteFile(p, []byte(tc.content), 0o640); err != nil {
					t.Fatal(err)
				}
			}
			s, ts := newTestServer(t, p)
			code, h := call(t, "GET", ts.URL+"/api/health", nil)
			if code != 200 || h["ok"] != true || h["srt_version"] == "" {
				t.Fatalf("health %d %v", code, h)
			}
			code, st := call(t, "GET", ts.URL+"/api/status", nil)
			if code != 200 || st["state"] != "unconfigured" || st["config_path"] != p || st["last_error"] == "" {
				t.Fatalf("status %d %v", code, st)
			}
			if len(s.workers) != 0 {
				t.Fatal("worker started with unconfigured config")
			}
			code, c := call(t, "GET", ts.URL+"/api/config", nil)
			if code != 200 || c["passphrase"] != "" || c["has_token"] != false {
				t.Fatalf("config %d %v", code, c)
			}
			// static fallback page
			resp, err := http.Get(ts.URL + "/")
			if err != nil || resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
				t.Fatalf("index: %v %v", resp, err)
			}
			resp.Body.Close()
			for _, fav := range []struct{ path, ct string }{{"/favicon.svg", "image/svg+xml"}, {"/favicon.ico", ""}} {
				fr, err := http.Get(ts.URL + fav.path)
				if err != nil || fr.StatusCode != 200 {
					t.Fatalf("%s: %v %v", fav.path, err, fr)
				}
				if fav.ct != "" && !strings.HasPrefix(fr.Header.Get("Content-Type"), fav.ct) {
					t.Fatalf("%s content-type = %q, want %q", fav.path, fr.Header.Get("Content-Type"), fav.ct)
				}
				fr.Body.Close()
			}
		})
	}
}

func TestPutConfigSavesPreservesAndReloads(t *testing.T) {
	p := filepath.Join(t.TempDir(), "etc", "config.json")
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	_ = os.WriteFile(p, []byte(placeholderCfg), 0o640)
	s, ts := newTestServer(t, p)

	good := map[string]any{"role": "receiver", "id": "trailer-pve-rx1", "stream": "cam-test",
		"passphrase": "secret-pass-123", "relay": map[string]any{"host": "127.0.0.1", "srt_port": 1, "api": "http://127.0.0.1:1", "token": "edge-token-abc"},
		"output": map[string]any{"mode": "udp", "udp": "127.0.0.1:5000"}}
	code, r := call(t, "PUT", ts.URL+"/api/config", good)
	if code != 200 {
		t.Fatalf("put %d %v", code, r)
	}
	cv := r["config"].(map[string]any)
	if cv["passphrase"] != "" || cv["relay"].(map[string]any)["token"] != "" || cv["has_passphrase"] != true || cv["has_token"] != true {
		t.Fatalf("secrets leaked or flags wrong: %v", cv)
	}
	fi, _ := os.Stat(p)
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %o, want 600", fi.Mode().Perm())
	}
	b, _ := os.ReadFile(p)
	if !bytes.Contains(b, []byte("secret-pass-123")) || !bytes.Contains(b, []byte("edge-token-abc")) || bytes.Contains(b, []byte("<")) {
		t.Fatalf("saved file: %s", b)
	}
	if ents, _ := filepath.Glob(filepath.Join(filepath.Dir(p), ".config-*")); len(ents) != 0 {
		t.Fatalf("temp files left: %v", ents)
	}
	if s.gen != 1 || len(s.workers) == 0 {
		t.Fatalf("worker not started: gen %d", s.gen)
	}
	st := r["status"].(map[string]any)
	if st["state"] == "unconfigured" || st["stream"] != "cam-test" || st["relay_host"] != "127.0.0.1" || st["output_url"] != "udp://127.0.0.1:5000" {
		t.Fatalf("status after save: %v", st)
	}

	// Blank secrets keep the saved ones; other fields change; worker restarts.
	code, r = call(t, "PUT", ts.URL+"/api/config", map[string]any{"name": "Renamed", "passphrase": "", "relay": map[string]any{"token": ""}})
	if code != 200 {
		t.Fatalf("put2 %d %v", code, r)
	}
	b, _ = os.ReadFile(p)
	if !bytes.Contains(b, []byte("secret-pass-123")) || !bytes.Contains(b, []byte("edge-token-abc")) || !bytes.Contains(b, []byte("Renamed")) {
		t.Fatalf("secrets not preserved: %s", b)
	}
	if s.gen != 1 {
		t.Fatalf("unchanged channel should not restart on device rename: gen %d", s.gen)
	}
	_, c := call(t, "GET", ts.URL+"/api/config", nil)
	if c["name"] != "Renamed" || c["has_passphrase"] != true || c["passphrase"] != "" {
		t.Fatalf("get config: %v", c)
	}

	// New secrets replace old ones.
	code, _ = call(t, "PUT", ts.URL+"/api/config", map[string]any{"passphrase": "another-pass-456", "relay": map[string]any{"token": "new-token"}})
	b, _ = os.ReadFile(p)
	if code != 200 || !bytes.Contains(b, []byte("another-pass-456")) || !bytes.Contains(b, []byte("new-token")) {
		t.Fatalf("secret update failed: %d %s", code, b)
	}

	// reconnect restarts the worker
	before := s.gen
	code, r = call(t, "POST", ts.URL+"/api/reconnect", nil)
	if code != 200 || s.gen != before+1 {
		t.Fatalf("reconnect %d gen %d->%d", code, before, s.gen)
	}

	// invalid configs -> 400, file untouched
	before = s.gen
	saved, _ := os.ReadFile(p)
	for _, bad := range []any{
		map[string]any{"role": "proxy"},
		map[string]any{"stream": ""},
		map[string]any{"relay": map[string]any{"host": ""}},
		map[string]any{"relay": map[string]any{"host": "http://1.2.3.4"}},
		map[string]any{"relay": map[string]any{"srt_port": 70000}},
		map[string]any{"relay": map[string]any{"api": "3.20.52.16"}},
		map[string]any{"output": map[string]any{"mode": "srt", "srt_listen": "noport"}},
		map[string]any{"output": map[string]any{"mode": "hdmi"}},
		map[string]any{"passphrase": "short"},
		map[string]any{"stream": "<stream name>"},
		"{not json",
		"",
	} {
		code, r := call(t, "PUT", ts.URL+"/api/config", bad)
		if code != 400 || r["error"] == nil || r["error"] == "" {
			t.Errorf("bad %v: %d %v", bad, code, r)
		}
	}
	now, _ := os.ReadFile(p)
	if !bytes.Equal(saved, now) || s.gen != before {
		t.Fatal("invalid PUT modified config or restarted worker")
	}
}

func TestPutConfigSRTOutputURL(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.json")
	_, ts := newTestServer(t, p)
	code, r := call(t, "PUT", ts.URL+"/api/config", map[string]any{"role": "receiver", "stream": "cam-a",
		"relay": map[string]any{"host": "127.0.0.1", "srt_port": 1}, "output": map[string]any{"mode": "srt", "srt_listen": "0.0.0.0:7001"}})
	if code != 200 {
		t.Fatalf("%d %v", code, r)
	}
	u := r["status"].(map[string]any)["output_url"].(string)
	if !strings.HasPrefix(u, "srt://") || !strings.HasSuffix(u, ":7001") || strings.Contains(u, "0.0.0.0") {
		t.Fatalf("output_url %q", u)
	}
}

// mockRelay mimics the relay's /api/health and edge-token check on /api/edge/heartbeat.
func mockRelay(token string) *httptest.Server {
	m := http.NewServeMux()
	m.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"ok": true, "srt_version": "1.5.7"})
	})
	m.HandleFunc("POST /api/edge/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			writeErr(w, 401, "unauthorized")
			return
		}
		writeErr(w, 400, "bad request") // empty body: auth passed, nothing registered
	})
	return httptest.NewServer(m)
}

func checksByName(r map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, c := range r["checks"].([]any) {
		m := c.(map[string]any)
		out[m["name"].(string)] = m
	}
	return out
}

func TestConnectionTest(t *testing.T) {
	relay := mockRelay("good-token")
	defer relay.Close()
	p := filepath.Join(t.TempDir(), "config.json")
	saved, _ := json.Marshal(map[string]any{"role": "receiver", "stream": "cam-a", "passphrase": "secret-pass-123",
		"relay":  map[string]any{"host": "127.0.0.1", "srt_port": 9000, "api": relay.URL, "token": "good-token"},
		"output": map[string]any{"mode": "udp", "udp": "127.0.0.1:5000"}})
	_ = os.WriteFile(p, saved, 0o600)
	_, ts := newTestServer(t, p)

	// healthy, using saved config (no body)
	code, r := call(t, "POST", ts.URL+"/api/test", nil)
	ch := checksByName(r)
	if code != 200 || r["ok"] != true || len(ch) != 3 || !strings.Contains(ch["relay_api"]["detail"].(string), "1.5.7") {
		t.Fatalf("healthy: %d %v", code, r)
	}
	// candidate with blank token -> saved token used -> ok
	_, r = call(t, "POST", ts.URL+"/api/test", map[string]any{"relay": map[string]any{"token": ""}})
	if r["ok"] != true {
		t.Fatalf("blank token should reuse saved: %v", r)
	}
	// wrong token -> 401
	_, r = call(t, "POST", ts.URL+"/api/test", map[string]any{"relay": map[string]any{"token": "wrong"}})
	ch = checksByName(r)
	if r["ok"] != false || ch["edge_token"]["ok"] != false || ch["relay_api"]["ok"] != true || !strings.Contains(ch["edge_token"]["detail"].(string), "401") {
		t.Fatalf("wrong token: %v", r)
	}
	// unreachable relay
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()
	_, r = call(t, "POST", ts.URL+"/api/test", map[string]any{"relay": map[string]any{"api": deadURL}})
	ch = checksByName(r)
	if r["ok"] != false || ch["relay_api"]["ok"] != false || ch["edge_token"]["ok"] != false {
		t.Fatalf("unreachable: %v", r)
	}
	// unresolvable host
	_, r = call(t, "POST", ts.URL+"/api/test", map[string]any{"relay": map[string]any{"host": "bad host name"}})
	ch = checksByName(r)
	if r["ok"] != false || ch["relay_srt_address"]["ok"] != false {
		t.Fatalf("unresolvable: %v", r)
	}
	// saved config unchanged by tests
	now, _ := os.ReadFile(p)
	if !bytes.Equal(saved, now) {
		t.Fatal("test modified saved config")
	}
	_ = time.Second
}

func TestBrokenConfigIsErrorNotExit(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.json")
	_ = os.WriteFile(p, []byte("{broken"), 0o600)
	_, ts := newTestServer(t, p)
	_, st := call(t, "GET", ts.URL+"/api/status", nil)
	if st["state"] != "error" {
		t.Fatalf("%v", st)
	}
	code, _ := call(t, "PUT", ts.URL+"/api/config", map[string]any{"role": "receiver", "stream": "cam-a", "relay": map[string]any{"host": "127.0.0.1"}})
	if code != 200 {
		t.Fatalf("repair via PUT: %d", code)
	}
}
