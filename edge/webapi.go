package main

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/surgepointprod/srt-relay/internal/control"
	"github.com/surgepointprod/srt-relay/internal/srt"
)

//go:embed web
var builtinWeb embed.FS

// ---- views ----

// ConfigView is the config as returned to the browser: secrets are blanked and
// replaced by has_passphrase / has_token.
type ConfigView struct {
	*Config
	HasPassphrase bool `json:"has_passphrase"`
	HasToken      bool `json:"has_token"`
	Exists        bool `json:"exists"`
}

func secretSet(v string) bool { return v != "" && !isPlaceholder(v) }

func (s *Supervisor) configView() ConfigView {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := cloneConfig(s.cfg)
	v := ConfigView{HasPassphrase: secretSet(c.Passphrase), HasToken: secretSet(c.Relay.Token), Exists: s.cfgExists && s.cfg != nil}
	c.Passphrase, c.Relay.Token = "", ""
	v.Config = c
	return v
}

// SRTLive is the latest live SRT stats of the running worker.
type SRTLive struct {
	Connected     bool    `json:"connected"`
	State         string  `json:"state"`
	RTTMs         float64 `json:"rtt_ms"`
	BitrateKbps   float64 `json:"bitrate_kbps"`
	LossPct       float64 `json:"loss_pct"`
	RetransPkts   int     `json:"retrans_pkts"`
	LostPkts      int     `json:"lost_pkts"`
	DropPkts      int     `json:"drop_pkts"`
	BufferMs      int     `json:"buffer_ms"`
	LatencyMs     int     `json:"latency_ms"`
	ActiveMembers int     `json:"active_members"`
	WANLinks      int     `json:"wan_links"`
	Reconnects    int     `json:"reconnects"`
	LastError     string  `json:"last_error"`
}

// StatusView is GET /api/status.
type StatusView struct {
	State            string  `json:"state"` // unconfigured | connecting | connected | error
	LastError        string  `json:"last_error"`
	UptimeS          int     `json:"uptime_s"`
	ConfigPath       string  `json:"config_path"`
	ID               string  `json:"id"`
	Name             string  `json:"name"`
	Role             string  `json:"role"`
	Stream           string  `json:"stream"`
	RelayHost        string  `json:"relay_host"`
	RelayPort        int     `json:"relay_port"`
	RelayAPI         string  `json:"relay_api"`
	OutputMode       string  `json:"output_mode,omitempty"`
	OutputURL        string  `json:"output_url"`
	SRT              SRTLive `json:"srt"`
	RelayHeartbeatOK bool    `json:"relay_heartbeat_ok"`
	LastHeartbeatAt  string  `json:"last_heartbeat_at"`
	WorkerRunning    bool    `json:"worker_running"`
	WorkerStarts     int     `json:"worker_starts"`
	Version          string  `json:"version"`
	SRTVersion       string  `json:"srt_version"`
}

func localIP() string {
	c, err := net.Dial("udp", "192.0.2.1:9") // no packet is sent
	if err == nil {
		defer c.Close()
		if a, ok := c.LocalAddr().(*net.UDPAddr); ok && !a.IP.IsUnspecified() {
			return a.IP.String()
		}
	}
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() && n.IP.To4() != nil {
				return n.IP.String()
			}
		}
	}
	return "127.0.0.1"
}

func hostPortURL(scheme, addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return scheme + "://" + addr
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = localIP()
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}

// outputURL describes where a receiver's local output can be picked up.
func outputURL(c *Config) string {
	if c.Role != "receiver" {
		return ""
	}
	switch c.Output.Mode {
	case "srt":
		if c.Output.SRTListen == "" {
			return ""
		}
		return hostPortURL("srt", c.Output.SRTListen)
	case "decklink":
		return "decklink: " + c.Output.DeckLink
	default:
		if c.Output.UDP == "" {
			return ""
		}
		return "udp://" + c.Output.UDP
	}
}

func (s *Supervisor) status() StatusView {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := StatusView{ConfigPath: s.cfgPath, UptimeS: int(time.Since(s.started).Seconds()), Version: Version, SRTVersion: srt.Version,
		WorkerStarts: s.gen}
	raw := cloneConfig(s.cfg)
	c := cloneConfig(s.cfg)
	if s.wanIfaces != "" {
		c.WAN.Links = ParseWANIfaces(s.wanIfaces)
	}
	if s.wanMode != "" {
		c.WAN.Mode = s.wanMode
	}
	c.Defaults()
	_ = raw
	host, _ := os.Hostname()
	st.ID, st.Name = c.ID, c.Name
	if s.cfg == nil {
		st.ID, st.Name = host, host
	}
	if isPlaceholder(st.ID) {
		st.ID = host
	}
	st.Role, st.Stream = c.Role, c.Stream
	st.RelayHost, st.RelayPort, st.RelayAPI = c.Relay.Host, c.Relay.SRTPort, c.Relay.API
	if c.Role == "receiver" {
		st.OutputMode = c.Output.Mode
		st.OutputURL = outputURL(c)
	}
	st.SRT = SRTLive{State: "disconnected", WANLinks: 1}
	if s.cfgProblem != "" {
		st.State = "error"
		if s.unconfig {
			st.State = "unconfigured"
		}
		st.LastError = s.cfgProblem
		return st
	}
	w := s.worker
	if w == nil || s.runErr != "" {
		st.State, st.LastError = "error", s.runErr
		if st.LastError == "" {
			st.LastError = "worker is not running"
		}
		return st
	}
	st.WorkerRunning = true
	a := w.agent
	ts := a.tr.Status()
	st.SRT = liveStats(ts)
	a.mu.Lock()
	st.RelayHeartbeatOK = a.hbOK
	if !a.hbAt.IsZero() {
		st.LastHeartbeatAt = a.hbAt.UTC().Format(time.RFC3339)
	}
	hbErr := a.hbErr
	a.mu.Unlock()
	switch {
	case ts.Connected:
		st.State = "connected"
		if c.Relay.API != "" && !a.hbOK && hbErr != "" {
			st.LastError = "relay heartbeat: " + hbErr
		}
	case ts.LastError != "":
		st.State, st.LastError = "error", ts.LastError
	default:
		st.State = "connecting"
	}
	return st
}

func liveStats(ts control.SRTStatus) SRTLive {
	l := SRTLive{Connected: ts.Connected, State: ts.State, LatencyMs: ts.LatencyMs, WANLinks: ts.WANLinks,
		Reconnects: ts.Reconnects, LastError: ts.LastError}
	if ts.Connected {
		l.ActiveMembers = 1
	}
	if len(ts.Members) > 0 {
		l.ActiveMembers = 0
		for _, m := range ts.Members {
			if m.State == "running" || m.State == "idle" {
				l.ActiveMembers++
			}
		}
	}
	if sm := ts.Sample; sm != nil {
		l.RTTMs = sm.RTTMs
		l.BitrateKbps = float64(int(sm.BitrateMbps*10000)) / 10
		l.LossPct = sm.LossPct
		l.RetransPkts = sm.RetransPkts
		l.LostPkts = sm.LostPkts
		l.DropPkts = sm.DropPkts
		l.BufferMs = sm.BufferMs
		if sm.LatencyMs > 0 {
			l.LatencyMs = sm.LatencyMs
		}
	}
	return l
}

// ---- request handling ----

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

var idRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$`)

func validHostPort(s string) bool {
	h, p, err := net.SplitHostPort(s)
	if err != nil || h == "" && !strings.HasPrefix(s, ":") {
		return false
	}
	n, err := strconv.Atoi(p)
	return err == nil && n > 0 && n < 65536
}

func validHost(h string) bool {
	if h == "" || len(h) > 253 || strings.ContainsAny(h, " /\\@?#") || strings.Contains(h, "://") {
		return false
	}
	if net.ParseIP(h) != nil {
		return true
	}
	for _, l := range strings.Split(strings.TrimSuffix(h, "."), ".") {
		if l == "" || len(l) > 63 {
			return false
		}
		for _, r := range l {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
				return false
			}
		}
	}
	return true
}

// candidate decodes a submitted config on top of the saved one (omitted fields keep
// their saved values) and keeps saved secrets when the submitted ones are blank.
// It returns the merged config as it would be stored (defaults are not filled in).
func (s *Supervisor) candidate(body []byte) (*Config, error) {
	s.mu.Lock()
	cur := cloneConfig(s.cfg)
	s.mu.Unlock()
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return cur, nil
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(body, &probe); err != nil {
		return nil, fmt.Errorf("invalid JSON: %v", err)
	}
	if probe == nil {
		return nil, errors.New("body must be a JSON object")
	}
	merged := cloneConfig(cur)
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(merged); err != nil {
		return nil, fmt.Errorf("invalid config: %v", err)
	}
	if strings.TrimSpace(merged.Passphrase) == "" {
		merged.Passphrase = cur.Passphrase
		if isPlaceholder(merged.Passphrase) {
			merged.Passphrase = "" // template text is not a secret worth keeping
		}
	}
	if strings.TrimSpace(merged.Relay.Token) == "" {
		merged.Relay.Token = cur.Relay.Token
	}
	return merged, nil
}

// validateCandidate checks a merged config for the web UI.
func validateCandidate(c *Config) error {
	if c.Role != "receiver" && c.Role != "sender" {
		return fmt.Errorf("role must be \"receiver\" or \"sender\" (got %q)", c.Role)
	}
	if strings.TrimSpace(c.Stream) == "" {
		return errors.New("stream is required")
	}
	if isPlaceholder(c.Stream) {
		return fmt.Errorf("stream still has a placeholder value (%s)", c.Stream)
	}
	if strings.ContainsAny(c.Stream, " /\\?#&") || len(c.Stream) > 64 {
		return errors.New("stream may only contain letters, digits, '.', '_' and '-' (max 64)")
	}
	if c.ID != "" && !idRe.MatchString(c.ID) {
		return errors.New("id may only contain letters, digits, '.', '_' and '-' (max 63, must start with a letter or digit)")
	}
	if strings.TrimSpace(c.Relay.Host) == "" {
		return errors.New("relay.host is required")
	}
	if isPlaceholder(c.Relay.Host) {
		return fmt.Errorf("relay.host still has a placeholder value (%s)", c.Relay.Host)
	}
	if !validHost(strings.TrimSpace(c.Relay.Host)) {
		return fmt.Errorf("relay.host %q is not a valid IP address or hostname (no http://, no port)", c.Relay.Host)
	}
	if c.Relay.SRTPort != 0 && (c.Relay.SRTPort < 1 || c.Relay.SRTPort > 65535) {
		return fmt.Errorf("relay.srt_port %d is out of range (1-65535)", c.Relay.SRTPort)
	}
	if c.Relay.API != "" {
		if isPlaceholder(c.Relay.API) {
			return fmt.Errorf("relay.api still has a placeholder value (%s)", c.Relay.API)
		}
		u, err := url.Parse(c.Relay.API)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("relay.api %q must be an http:// or https:// URL, e.g. http://3.20.52.16", c.Relay.API)
		}
	}
	if isPlaceholder(c.Relay.Token) {
		return errors.New("relay.token still has a placeholder value; enter the relay edge token")
	}
	if isPlaceholder(c.Passphrase) {
		return errors.New("passphrase still has a placeholder value; enter the stream passphrase (or leave empty for an unencrypted stream)")
	}
	if c.Passphrase != "" && (len(c.Passphrase) < 10 || len(c.Passphrase) > 79) {
		return fmt.Errorf("passphrase must be 10-79 characters (got %d)", len(c.Passphrase))
	}
	if c.Role == "receiver" {
		switch c.Output.Mode {
		case "", "udp":
			if c.Output.UDP != "" && !validHostPort(c.Output.UDP) {
				return fmt.Errorf("output.udp %q must be host:port, e.g. 127.0.0.1:5000", c.Output.UDP)
			}
		case "srt":
			if c.Output.SRTListen == "" || !validHostPort(c.Output.SRTListen) {
				return fmt.Errorf("output.srt_listen %q must be host:port, e.g. 0.0.0.0:7001", c.Output.SRTListen)
			}
		case "decklink":
			if c.Output.DeckLink == "" {
				return errors.New("output.decklink (device name) is required for output.mode decklink")
			}
		default:
			return fmt.Errorf("output.mode %q must be udp, srt or decklink", c.Output.Mode)
		}
	} else {
		switch c.Input.Mode {
		case "", "zcam":
			if c.Input.Mode == "zcam" && c.Input.ZCam.Host == "" {
				return errors.New("input.zcam.host is required for input.mode zcam")
			}
		case "sdi":
		case "lan":
			if l := c.Input.LAN.Listen; l != "" && !strings.HasPrefix(l, "udp://") && !strings.HasPrefix(l, "srt://") {
				return fmt.Errorf("input.lan.listen %q must start with udp:// or srt://", l)
			}
		default:
			return fmt.Errorf("input.mode %q must be zcam, sdi or lan", c.Input.Mode)
		}
	}
	d := cloneConfig(c)
	d.Defaults()
	if err := d.Validate(); err != nil {
		return err
	}
	if _, err := ResolveLinks(d.WAN.Links); err != nil {
		return err
	}
	return nil
}

func readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	return io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<18))
}

// ---- connectivity test ----

// Check is one step of POST /api/test.
type Check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

func relayAPIBase(c *Config) string {
	if c.Relay.API != "" {
		return strings.TrimRight(c.Relay.API, "/")
	}
	h := c.Relay.Host
	if strings.Contains(h, ":") {
		h = "[" + h + "]"
	}
	return "http://" + h
}

func runTest(ctx context.Context, c *Config) (bool, []Check) {
	var checks []Check
	all := true
	add := func(name string, ok bool, detail string) {
		checks = append(checks, Check{name, ok, detail})
		all = all && ok
	}
	client := &http.Client{Timeout: 5 * time.Second}
	base := relayAPIBase(c)

	// 1. relay HTTP API reachable
	t0 := time.Now()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/health", nil)
	resp, err := client.Do(req)
	if err != nil {
		add("relay_api", false, fmt.Sprintf("cannot reach %s/api/health: %v", base, unwrapURLErr(err)))
	} else {
		var h struct {
			OK         bool   `json:"ok"`
			SRTVersion string `json:"srt_version"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&h)
		resp.Body.Close()
		ms := float64(time.Since(t0).Microseconds()) / 1000
		if resp.StatusCode == 200 && h.OK {
			add("relay_api", true, fmt.Sprintf("%s reachable, libsrt %s, %.1f ms", base, h.SRTVersion, ms))
		} else {
			add("relay_api", false, fmt.Sprintf("%s/api/health answered HTTP %d", base, resp.StatusCode))
		}
	}

	// 2. edge token: the heartbeat endpoint with an empty body. Auth runs first, so 401 =
	// wrong token; 400 (bad request) means the token was accepted and nothing is registered.
	hb, _ := json.Marshal(map[string]string{})
	req, _ = http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/edge/heartbeat", bytes.NewReader(hb))
	req.Header.Set("Content-Type", "application/json")
	if c.Relay.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Relay.Token)
	}
	resp, err = client.Do(req)
	if err != nil {
		add("edge_token", false, fmt.Sprintf("cannot reach %s: %v", base, unwrapURLErr(err)))
	} else {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		resp.Body.Close()
		switch {
		case resp.StatusCode == 401 || resp.StatusCode == 403:
			if c.Relay.Token == "" {
				add("edge_token", false, "relay requires an edge token but none is set")
			} else {
				add("edge_token", false, "relay rejected the edge token (HTTP 401)")
			}
		case resp.StatusCode == 400 || resp.StatusCode == 200:
			add("edge_token", true, "edge token accepted by the relay")
		case resp.StatusCode == 404:
			add("edge_token", false, "relay has no /api/edge/heartbeat endpoint (HTTP 404); is relay.api the relay?")
		default:
			add("edge_token", false, fmt.Sprintf("unexpected HTTP %d from %s/api/edge/heartbeat", resp.StatusCode, base))
		}
	}

	// 3. relay SRT address resolves
	port := c.Relay.SRTPort
	if port == 0 {
		port = 9000
	}
	target := net.JoinHostPort(c.Relay.Host, strconv.Itoa(port))
	if c.Relay.Host == "" {
		add("relay_srt_address", false, "relay.host is not set")
	} else {
		rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		ips, err := net.DefaultResolver.LookupIPAddr(rctx, c.Relay.Host)
		cancel()
		if err != nil || len(ips) == 0 {
			add("relay_srt_address", false, fmt.Sprintf("cannot resolve %s: %v", c.Relay.Host, err))
		} else {
			var list []string
			for _, ip := range ips {
				list = append(list, ip.IP.String())
			}
			add("relay_srt_address", true, fmt.Sprintf("%s resolves to %s (SRT is UDP; reachability shows in the connection status)", target, strings.Join(list, ", ")))
		}
	}
	return all, checks
}

func unwrapURLErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// ---- server ----

type webServer struct {
	s      *Supervisor
	webDir string
}

func resolveWebDir(dir string) string {
	cands := []string{dir}
	if dir == "" {
		cands = []string{"/opt/srt-relay/edge/web", "edge/web"}
		if exe, err := os.Executable(); err == nil {
			cands = append(cands, path.Join(path.Dir(exe), "edge", "web"))
		}
	}
	for _, d := range cands {
		if d == "" {
			continue
		}
		if fi, err := os.Stat(path.Join(d, "index.html")); err == nil && !fi.IsDir() {
			return d
		}
	}
	return ""
}

func (ws *webServer) routes() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"ok": true, "srt_version": srt.Version, "version": Version})
	})
	m.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, ws.s.status())
	})
	m.HandleFunc("GET /api/config", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, ws.configView())
	})
	m.HandleFunc("PUT /api/config", ws.putConfig)
	m.HandleFunc("POST /api/config", ws.putConfig)
	m.HandleFunc("POST /api/test", ws.postTest)
	m.HandleFunc("POST /api/reconnect", func(w http.ResponseWriter, r *http.Request) {
		ws.s.restart()
		st := ws.s.status()
		writeJSON(w, 200, map[string]any{"ok": st.State != "error" && st.State != "unconfigured", "status": st})
	})
	m.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, 404, "unknown endpoint")
	})
	m.HandleFunc("/", ws.static)
	return m
}

// configView adds defaults for an empty config so the form has sensible values.
func (ws *webServer) configView() ConfigView {
	v := ws.s.configView()
	if v.Role == "" {
		v.Role = "receiver"
	}
	if v.Relay.SRTPort == 0 {
		v.Relay.SRTPort = 9000
	}
	return v
}

func (ws *webServer) putConfig(w http.ResponseWriter, r *http.Request) {
	body, err := readBody(w, r)
	if err != nil {
		writeErr(w, 400, "cannot read body: "+err.Error())
		return
	}
	if len(bytes.TrimSpace(body)) == 0 {
		writeErr(w, 400, "empty body: send the config JSON")
		return
	}
	c, err := ws.s.candidate(body)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	c.Relay.Host = strings.TrimSpace(c.Relay.Host)
	c.Stream = strings.TrimSpace(c.Stream)
	c.Relay.API = strings.TrimSpace(c.Relay.API)
	if c.Role == "" {
		c.Role = "receiver"
	}
	if err := validateCandidate(c); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := ws.s.save(c); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "config": ws.configView(), "status": ws.s.status()})
}

func (ws *webServer) postTest(w http.ResponseWriter, r *http.Request) {
	body, err := readBody(w, r)
	if err != nil {
		writeErr(w, 400, "cannot read body: "+err.Error())
		return
	}
	c, err := ws.s.candidate(body)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if strings.TrimSpace(c.Relay.Host) == "" || isPlaceholder(c.Relay.Host) {
		writeJSON(w, 200, map[string]any{"ok": false, "checks": []Check{{Name: "relay_api", Detail: "relay.host is not set"}}})
		return
	}
	if c.Relay.API != "" && isPlaceholder(c.Relay.API) {
		c.Relay.API = ""
	}
	ok, checks := runTest(r.Context(), c)
	writeJSON(w, 200, map[string]any{"ok": ok, "checks": checks})
}

func (ws *webServer) static(w http.ResponseWriter, r *http.Request) {
	var fsys fs.FS
	if ws.webDir != "" {
		fsys = os.DirFS(ws.webDir)
	} else {
		fsys, _ = fs.Sub(builtinWeb, "web")
	}
	p := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
	if p != "" && p != "." {
		if f, err := fsys.Open(p); err == nil {
			fi, serr := f.Stat()
			f.Close()
			if serr == nil && !fi.IsDir() {
				http.ServeFileFS(w, r, fsys, p)
				return
			}
		}
		if strings.Contains(path.Base(p), ".") {
			http.NotFound(w, r)
			return
		}
	}
	b, err := fs.ReadFile(fsys, "index.html")
	if err != nil {
		http.Error(w, "web UI not found", 500)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(b)
}

// startWebServer listens on addr and serves the API + UI.
func startWebServer(s *Supervisor, addr, webDir string) (*http.Server, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	ws := &webServer{s: s, webDir: resolveWebDir(webDir)}
	if ws.webDir == "" {
		log.Printf("local web UI: using built-in page (no web directory found)")
	} else {
		log.Printf("local web UI: serving %s", ws.webDir)
	}
	srv := &http.Server{Handler: ws.routes(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Printf("local web UI: %v", err)
		}
	}()
	log.Printf("local setup & status UI listening on http://%s/", ln.Addr())
	return srv, nil
}
