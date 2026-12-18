package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/surgepointprod/srt-relay/internal/control"
	"github.com/surgepointprod/srt-relay/internal/optimizer"
	"github.com/surgepointprod/srt-relay/internal/srt"
)

// API serves the REST/WebSocket API and the dashboard.
type API struct {
	hub      *Hub
	cfg      Config
	mu       sync.Mutex
	sessions map[string]time.Time
	upgrader websocket.Upgrader
}

const sessionCookie = "srtrelay_session"
const sessionTTL = 7 * 24 * time.Hour

// NewAPI creates the API.
func NewAPI(h *Hub, cfg Config) *API {
	return &API{hub: h, cfg: cfg, sessions: map[string]time.Time{}, upgrader: websocket.Upgrader{ReadBufferSize: 1024, WriteBufferSize: 1 << 16}}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func eq(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

func (a *API) authEnabled() bool { return a.cfg.Password != "" }

func (a *API) authed(r *http.Request) bool {
	if !a.authEnabled() {
		return true
	}
	if t := bearer(r); t != "" && a.cfg.APIToken != "" && eq(t, a.cfg.APIToken) {
		return true
	}
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	exp, ok := a.sessions[c.Value]
	if !ok || time.Now().After(exp) {
		delete(a.sessions, c.Value)
		return false
	}
	return true
}

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if strings.HasPrefix(h, "Bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

func (a *API) edgeAuthed(r *http.Request) bool {
	tok := a.cfg.EdgeToken
	if tok == "" {
		tok = a.cfg.Password
	}
	if tok == "" {
		return true
	}
	return eq(bearer(r), tok)
}

func (a *API) guard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !a.authed(r) {
			writeErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next(w, r)
	}
}

// Routes builds the HTTP handler.
func (a *API) Routes() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"ok": true, "srt_version": srt.Version})
	})
	m.HandleFunc("POST /api/login", a.login)
	m.HandleFunc("POST /api/logout", a.logout)
	m.HandleFunc("GET /api/session", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]bool{"authenticated": a.authed(r), "auth_enabled": a.authEnabled()})
	})
	m.HandleFunc("GET /api/info", a.guard(a.info))
	m.HandleFunc("GET /api/streams", a.guard(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, a.hub.Streams(0)) }))
	m.HandleFunc("POST /api/streams", a.guard(a.createStream))
	m.HandleFunc("GET /api/streams/{name}", a.guard(a.getStream))
	m.HandleFunc("DELETE /api/streams/{name}", a.guard(a.deleteStream))
	m.HandleFunc("POST /api/streams/{name}/profile", a.guard(a.setProfile))
	m.HandleFunc("GET /api/streams/{name}/urls", a.guard(a.urls))
	m.HandleFunc("GET /api/edges", a.guard(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, a.hub.edges.List(time.Now())) }))
	m.HandleFunc("GET /api/edges/{id}", a.guard(a.getEdge))
	m.HandleFunc("GET /api/edges/{id}/config", a.guard(a.getEdgeConfig))
	m.HandleFunc("PUT /api/edges/{id}/config", a.guard(a.putEdgeConfig))
	m.HandleFunc("POST /api/edges/{id}/config", a.guard(a.edgeConfig))
	m.HandleFunc("POST /api/edges/{id}/reconnect", a.guard(a.reconnectEdge))
	m.HandleFunc("GET /api/edges/{id}/logs", a.guard(a.getEdgeLogs))
	m.HandleFunc("POST /api/edge/heartbeat", a.heartbeat)
	m.HandleFunc("GET /api/ws", a.ws)
	m.Handle("/", a.static())
	return securityHeaders(m)
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		h.ServeHTTP(w, r)
	})
}

func (a *API) static() http.Handler {
	fs := http.FileServer(http.Dir(a.cfg.WebDir))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := filepath.Clean(r.URL.Path)
		if p == "/" || p == "." {
			w.Header().Set("Cache-Control", "no-cache")
		} else if _, err := os.Stat(filepath.Join(a.cfg.WebDir, p)); err != nil {
			r.URL.Path = "/"
		}
		fs.ServeHTTP(w, r)
	})
}

var loginMu sync.Mutex

func (a *API) login(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		writeErr(w, 400, "bad request")
		return
	}
	if !a.authEnabled() {
		writeJSON(w, 200, map[string]bool{"ok": true})
		return
	}
	if !eq(body.Password, a.cfg.Password) {
		loginMu.Lock()
		time.Sleep(400 * time.Millisecond)
		loginMu.Unlock()
		writeErr(w, 401, "wrong password")
		return
	}
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	tok := hex.EncodeToString(b)
	a.mu.Lock()
	a.sessions[tok] = time.Now().Add(sessionTTL)
	a.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: tok, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode,
		Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https", MaxAge: int(sessionTTL.Seconds())})
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (a *API) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		a.mu.Lock()
		delete(a.sessions, c.Value)
		a.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1})
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (a *API) publicHost(r *http.Request) string {
	if a.cfg.PublicHost != "" {
		return a.cfg.PublicHost
	}
	h := r.Host
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	return h
}

func (a *API) info(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{
		"srt_version":      srt.Version,
		"socket_groups":    a.hub.bonding,
		"srt_port":         a.cfg.SRTPort,
		"srtla_port":       a.cfg.SRTLAPort,
		"public_host":      a.publicHost(r),
		"auth_enabled":     a.authEnabled(),
		"relay_latency_ms": a.cfg.LatencyMs,
		"fixed_port_min":   FixedPortMin,
		"fixed_port_max":   FixedPortMax,
		"presets":          optimizer.Presets,
		"default_profile":  optimizer.DefaultProfile,
		"thresholds": map[string]float64{"burst_loss_pct": optimizer.BurstLossPct, "rtt_spike_ms": optimizer.RTTSpikeMs,
			"high_rtt_ms": optimizer.HighRTTMs, "high_jitter_ms": optimizer.HighJitterMs, "sustained_loss_pct": optimizer.SustainedLossPct},
	})
}

func (a *API) createStream(w http.ResponseWriter, r *http.Request) {
	var d StreamDef
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&d); err != nil {
		writeErr(w, 400, "bad request")
		return
	}
	d.Name = strings.TrimSpace(d.Name)
	out, err := a.hub.CreateStream(d)
	if errors.Is(err, errExists) {
		writeErr(w, 409, err.Error())
		return
	}
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	v, _ := a.hub.Stream(out.Name, 0)
	writeJSON(w, 201, v)
}

func (a *API) getStream(w http.ResponseWriter, r *http.Request) {
	n, _ := strconv.Atoi(r.URL.Query().Get("history"))
	if n <= 0 || n > HistoryLen {
		n = HistoryLen
	}
	v, ok := a.hub.Stream(r.PathValue("name"), n)
	if !ok {
		writeErr(w, 404, "no such stream")
		return
	}
	writeJSON(w, 200, v)
}

func (a *API) deleteStream(w http.ResponseWriter, r *http.Request) {
	if !a.hub.DeleteStream(r.PathValue("name")) {
		writeErr(w, 404, "no such stream")
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (a *API) setProfile(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Profile string `json:"profile"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&body); err != nil {
		writeErr(w, 400, "bad request")
		return
	}
	if err := a.hub.SetProfile(r.PathValue("name"), body.Profile); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// DeviceURL is a ready-to-paste connection description.
type DeviceURL struct {
	Device  string            `json:"device"`
	Role    string            `json:"role"`
	URL     string            `json:"url"`
	Fields  map[string]string `json:"fields"`
	Snippet string            `json:"snippet,omitempty"`
}

func srtURL(host string, port int, sid, pass string, latency int) string {
	q := url.Values{}
	if sid != "" {
		q.Set("streamid", sid)
	}
	if pass != "" {
		q.Set("passphrase", pass)
	}
	if latency > 0 {
		q.Set("latency", strconv.Itoa(latency))
	}
	q.Set("mode", "caller")
	return "srt://" + net.JoinHostPort(host, strconv.Itoa(port)) + "?" + q.Encode()
}

func (a *API) urls(w http.ResponseWriter, r *http.Request) {
	d, ok := a.hub.Def(r.PathValue("name"))
	if !ok {
		writeErr(w, 404, "no such stream")
		return
	}
	host := a.publicHost(r)
	prof, _ := optimizer.Preset(d.Profile)
	if prof.ID == "" {
		prof, _ = optimizer.Preset(optimizer.DefaultProfile)
	}
	lat := prof.LatencyMs
	pubPort, playPort := a.cfg.SRTPort, a.cfg.SRTPort
	pubSID := control.StreamID(d.Name, "publish", "")
	playSID := control.StreamID(d.Name, "request", "d300")
	if d.PublishPort > 0 {
		pubPort, pubSID = d.PublishPort, ""
	}
	if d.PlayPort > 0 {
		playPort, playSID = d.PlayPort, ""
	}
	fields := func(port int, sid string) map[string]string {
		f := map[string]string{"Mode": "Caller", "Address": host, "Port": strconv.Itoa(port), "Latency (ms)": strconv.Itoa(lat)}
		if sid != "" {
			f["Stream ID"] = sid
		}
		if d.Passphrase != "" {
			f["Passphrase"] = d.Passphrase
			f["Key length"] = "AES-128"
		}
		return f
	}
	edgeCfg := map[string]any{
		"id": d.Name + "-cam", "role": "sender", "stream": d.Name,
		"relay":      map[string]any{"host": host, "srt_port": a.cfg.SRTPort, "api": "https://" + host, "token": "<EDGE_TOKEN>"},
		"passphrase": d.Passphrase,
		"srt":        map[string]any{"latency_ms": prof.LatencyMs, "fec": prof.FEC, "oheadbw_pct": prof.OheadBWPct, "profile": prof.ID},
		"input":      map[string]any{"mode": "zcam", "zcam": map[string]any{"host": "192.168.1.50"}},
		"abr":        map[string]any{"enabled": prof.ABR.Enabled, "min_kbps": prof.ABR.MinKbps, "max_kbps": prof.ABR.MaxKbps},
		"wan":        map[string]any{"mode": "single", "links": []any{}},
	}
	snip, _ := json.MarshalIndent(edgeCfg, "", "  ")
	out := []DeviceURL{
		{Device: "Kiloview E3", Role: "publish", URL: srtURL(host, pubPort, pubSID, d.Passphrase, lat), Fields: fields(pubPort, pubSID)},
		{Device: "Kiloview D300", Role: "request", URL: srtURL(host, playPort, playSID, d.Passphrase, lat), Fields: fields(playPort, playSID)},
		{Device: "Edge Agent", Role: "publish", URL: srtURL(host, a.cfg.SRTPort, control.StreamID(d.Name, "publish", "edge"), d.Passphrase, lat),
			Fields: fields(a.cfg.SRTPort, control.StreamID(d.Name, "publish", "edge")), Snippet: string(snip)},
		{Device: "ffmpeg / VLC", Role: "request", URL: srtURL(host, a.cfg.SRTPort, control.StreamID(d.Name, "request", "monitor"), d.Passphrase, lat),
			Fields: fields(a.cfg.SRTPort, control.StreamID(d.Name, "request", "monitor"))},
	}
	writeJSON(w, 200, out)
}

func (a *API) edgeConfig(w http.ResponseWriter, r *http.Request) {
	var p ConfigPatch
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&p); err != nil {
		writeErr(w, 400, "bad request")
		return
	}
	c, err := a.hub.edges.Apply(r.PathValue("id"), p)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, c)
}

func (a *API) getEdge(w http.ResponseWriter, r *http.Request) {
	v, ok := a.hub.edges.Get(r.PathValue("id"), time.Now())
	if !ok {
		writeErr(w, 404, "unknown edge")
		return
	}
	writeJSON(w, 200, v)
}

func (a *API) getEdgeConfig(w http.ResponseWriter, r *http.Request) {
	v, ok := a.hub.edges.GetConfig(r.PathValue("id"))
	if !ok {
		writeErr(w, 404, "unknown edge")
		return
	}
	writeJSON(w, 200, v)
}

func (a *API) putEdgeConfig(w http.ResponseWriter, r *http.Request) {
	var rc control.RemoteConfig
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<18)).Decode(&rc); err != nil {
		writeErr(w, 400, "bad request: "+err.Error())
		return
	}
	rev, san, err := a.hub.edges.PutConfig(r.PathValue("id"), rc)
	if err != nil {
		if strings.HasPrefix(err.Error(), "unknown edge") {
			writeErr(w, 404, err.Error())
			return
		}
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{
		"ok":                 true,
		"pending_config_rev": rev,
		"desired_config":     san,
	})
}

func (a *API) reconnectEdge(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ChannelID string `json:"channel_id"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body)
	}
	cmd, err := a.hub.edges.QueueReconnect(r.PathValue("id"), body.ChannelID)
	if err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{
		"ok":         true,
		"command_id": cmd.ID,
		"channel_id": cmd.ChannelID,
	})
}

func (a *API) getEdgeLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	sinceSeq, _ := strconv.ParseUint(q.Get("since_seq"), 10, 64)
	channel := strings.TrimSpace(q.Get("channel"))
	entries, latest, ok := a.hub.edges.Logs(r.PathValue("id"), limit, sinceSeq, channel)
	if !ok {
		writeErr(w, 404, "unknown edge")
		return
	}
	if entries == nil {
		entries = []control.LogEntry{}
	}
	writeJSON(w, 200, map[string]any{
		"edge_id":    r.PathValue("id"),
		"entries":    entries,
		"latest_seq": latest,
	})
}

func (a *API) heartbeat(w http.ResponseWriter, r *http.Request) {
	if !a.edgeAuthed(r) {
		writeErr(w, 401, "unauthorized")
		return
	}
	var hb control.Heartbeat
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&hb); err != nil {
		writeErr(w, 400, "bad request")
		return
	}
	if !nameRe.MatchString(hb.ID) {
		writeErr(w, 400, "invalid edge id")
		return
	}
	remote := r.Header.Get("X-Forwarded-For")
	if remote == "" {
		remote = r.RemoteAddr
	}
	resp := a.hub.edges.Heartbeat(hb, remote, time.Now())
	writeJSON(w, 200, resp)
}

func (a *API) ws(w http.ResponseWriter, r *http.Request) {
	if !a.authed(r) {
		writeErr(w, 401, "unauthorized")
		return
	}
	conn, err := a.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()
	send := func() error {
		_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		return conn.WriteJSON(map[string]any{"type": "tick", "t": time.Now().UnixMilli(), "streams": a.hub.Streams(3), "edges": a.hub.edges.List(time.Now())})
	}
	if err := send(); err != nil {
		return
	}
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
			if err := send(); err != nil {
				log.Printf("ws: %v", err)
				return
			}
		}
	}
}
