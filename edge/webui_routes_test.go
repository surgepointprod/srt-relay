package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// uiCall is one API request the srt-edge web UI makes.
type uiCall struct {
	method, path, src string
}

var (
	// edge-web-ui style: api("/api/channels/" + encodeURIComponent(id), { method: "PUT", ... })
	reOptsAPI = regexp.MustCompile(`\b(?:api|japi)\(\s*["'\x60](/api/[^"'\x60?]*)`)
	// direct fetch("/api/...", { method: "POST" }) calls (uploads, deletes, preview images)
	reFetchAPI   = regexp.MustCompile(`\bfetch\(\s*["\x60](/api/[^"\x60?]*)`)
	reOptsMethod = regexp.MustCompile(`method:\s*["']([A-Z]+)["']`)
	// built-in style: api('PUT', '/api/channels/' + encodeURIComponent(orig), body)
	reArgsAPI = regexp.MustCompile(`\bapi\(\s*["']([A-Z]+)["']\s*,\s*["'\x60](/api/[^"'\x60?]*)`)
)

func scanUICalls(src, name string) []uiCall {
	var out []uiCall
	for _, m := range reArgsAPI.FindAllStringSubmatchIndex(src, -1) {
		out = append(out, uiCall{src[m[2]:m[3]], src[m[4]:m[5]], name})
	}
	for _, m := range reOptsAPI.FindAllStringSubmatchIndex(src, -1) {
		// skip the built-in two-argument form, already captured above
		if reArgsAPI.MatchString(src[m[0]:m[1]]) {
			continue
		}
		path := src[m[2]:m[3]]
		// include a literal suffix such as + "/reconnect"
		rest := src[m[3]+1:]
		if sm := regexp.MustCompile(`^\s*\+\s*[A-Za-z0-9_.()]+\s*\+\s*["'](/[^"']*)["']`).FindStringSubmatch(rest); sm != nil && strings.HasSuffix(path, "/") {
			path += "{id}" + sm[1]
		}
		method := "GET"
		tail := src[m[1]:min(len(src), m[1]+200)]
		if end := strings.Index(tail, ");"); end >= 0 {
			tail = tail[:end]
		}
		if mm := reOptsMethod.FindStringSubmatch(tail); mm != nil {
			method = mm[1]
		}
		out = append(out, uiCall{method, path, name})
	}
	return out
}

func scanFetchCalls(src, name string) []uiCall {
	var out []uiCall
	for _, m := range reFetchAPI.FindAllStringSubmatchIndex(src, -1) {
		path := src[m[2]:m[3]]
		rest := src[m[3]+1:]
		if sm := regexp.MustCompile(`^\s*\+\s*[A-Za-z0-9_.()]+\s*\+\s*["'](/[^"']*)["']`).FindStringSubmatch(rest); sm != nil && strings.HasSuffix(path, "/") {
			path += "{id}" + sm[1]
		} else if strings.HasSuffix(path, "/") {
			path += "{name}"
		}
		method := "GET"
		tail := src[m[1]:min(len(src), m[1]+200)]
		if end := strings.Index(tail, ");"); end >= 0 {
			tail = tail[:end]
		}
		if mm := reOptsMethod.FindStringSubmatch(tail); mm != nil {
			method = mm[1]
		}
		out = append(out, uiCall{method, path, name})
	}
	return out
}

// TestWebUICallsMatchRoutes checks that every /api request made by the srt-edge
// web UI (the built-in files under edge/web) is served by a registered route,
// i.e. never falls through to the "unknown endpoint" 404 handler.
func TestWebUICallsMatchRoutes(t *testing.T) {
	var calls []uiCall
	err := filepath.WalkDir("web", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !strings.HasSuffix(p, ".js") && !strings.HasSuffix(p, ".html") {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		calls = append(calls, scanUICalls(string(b), p)...)
		calls = append(calls, scanFetchCalls(string(b), p)...)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) < 8 {
		t.Fatalf("found only %d UI API calls; scanner likely broken: %+v", len(calls), calls)
	}

	p := filepath.Join(t.TempDir(), "config.json")
	legacy := `{"id":"rx1","role":"receiver","stream":"cam-test","passphrase":"legacy-secret-pass","relay":{"host":"127.0.0.1","srt_port":1},"output":{"mode":"udp","udp":"127.0.0.1:5000"}}`
	if err := os.WriteFile(p, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	_, ts := newTestServer(t, p)

	seen := map[string]bool{}
	for _, c := range calls {
		path := c.path
		if strings.HasSuffix(path, "/") {
			path += "no-such-channel" // "/api/channels/" + id
		}
		path = strings.ReplaceAll(path, "{id}", "no-such-channel")
		path = strings.ReplaceAll(path, "{name}", "no-such.cube")
		key := c.method + " " + path
		if seen[key] {
			continue
		}
		seen[key] = true
		code, resp := call(t, c.method, ts.URL+path, map[string]any{})
		if code == 404 && resp["error"] == "unknown endpoint" {
			t.Errorf("UI (%s) calls %s %s but the server has no such route", c.src, c.method, c.path)
			continue
		}
		if code == 405 {
			t.Errorf("UI (%s) calls %s %s: method not allowed", c.src, c.method, c.path)
			continue
		}
		t.Logf("UI %-6s %-32s -> %d", c.method, path, code)
	}
}

// TestChannelCRUDEndpoints exercises the add / edit / toggle / delete / reconnect
// endpoints exactly as the multi-channel web UI calls them.
func TestChannelCRUDEndpoints(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.json")
	legacy := `{"id":"rx1","role":"receiver","stream":"pad-cam","passphrase":"legacy-secret-pass","relay":{"host":"127.0.0.1","srt_port":1},"output":{"mode":"udp","udp":"127.0.0.1:5000"}}`
	if err := os.WriteFile(p, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	_, ts := newTestServer(t, p)

	code, r := call(t, "POST", ts.URL+"/api/channels", map[string]any{
		"id": "cam-2", "name": "", "enabled": true, "role": "receiver", "stream": "cam-2",
		"passphrase": "", "profile": "balanced", "latency_ms": 500,
		"output": map[string]any{"mode": "udp", "udp": "127.0.0.1:5002"},
	})
	if code != 201 {
		t.Fatalf("POST /api/channels: %d %+v", code, r)
	}
	code, r = call(t, "PUT", ts.URL+"/api/channels/cam-2", map[string]any{"enabled": false})
	if code != 200 {
		t.Fatalf("PUT /api/channels/cam-2 (toggle): %d %+v", code, r)
	}
	code, r = call(t, "PUT", ts.URL+"/api/channels/cam-2", map[string]any{
		"id": "cam-2", "enabled": true, "role": "receiver", "stream": "cam-2", "latency_ms": 800,
		"output": map[string]any{"mode": "udp", "udp": "127.0.0.1:5002"},
	})
	if code != 200 {
		t.Fatalf("PUT /api/channels/cam-2 (edit): %d %+v", code, r)
	}
	code, r = call(t, "POST", ts.URL+"/api/channels/cam-2/reconnect", nil)
	if code != 200 {
		t.Fatalf("POST /api/channels/cam-2/reconnect: %d %+v", code, r)
	}
	code, r = call(t, "DELETE", ts.URL+"/api/channels/cam-2", nil)
	if code != 200 {
		t.Fatalf("DELETE /api/channels/cam-2: %d %+v", code, r)
	}
	_, cfg := call(t, "GET", ts.URL+"/api/config", nil)
	for _, c := range cfg["channels"].([]any) {
		if c.(map[string]any)["id"] == "cam-2" {
			t.Fatalf("cam-2 still present after delete: %+v", cfg["channels"])
		}
	}
}
