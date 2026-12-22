package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// findChannel returns the channel with id, handling legacy single-stream configs.
func findChannel(c *Config, id string) (int, []ChannelConfig) {
	chs := c.EffectiveChannels()
	for i, ch := range chs {
		if ch.ID == id {
			return i, chs
		}
	}
	return -1, chs
}

func (ws *webServer) channelColor(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ws.s.mu.Lock()
	cur := cloneConfig(ws.s.cfg)
	ws.s.mu.Unlock()
	idx, chs := findChannel(cur, id)
	if idx < 0 {
		writeErr(w, 404, fmt.Sprintf("unknown channel %q", id))
		return
	}
	ch := chs[idx]
	if r.Method == http.MethodGet {
		writeJSON(w, 200, map[string]any{"ok": true, "channel_id": id, "role": ch.Role, "color": colorOf(ch), "status": ws.channelColorStatus(id), "caps": colorCaps(cur.FFmpeg)})
		return
	}
	if ch.Role != "receiver" {
		writeErr(w, 400, "color grading is only available on receiver channels")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<16))
	if err != nil {
		writeErr(w, 400, "cannot read body: "+err.Error())
		return
	}
	next, err := decodeColorPatch(colorOf(ch), body)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := validateColor(next, ws.s.lutDir()); err != nil {
		writeErr(w, 400, err.Error())
		return
	}

	ws.s.mu.Lock()
	cur = cloneConfig(ws.s.cfg)
	ws.s.mu.Unlock()
	idx, chs = findChannel(cur, id)
	if idx < 0 {
		writeErr(w, 404, fmt.Sprintf("unknown channel %q", id))
		return
	}
	cp := next
	chs[idx].Color = &cp
	saved := cloneConfig(cur)
	saved.Channels = chs
	saved.Stream, saved.Passphrase, saved.Role = "", "", ""
	if err := ws.s.save(saved); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	emitLog(ws.s.logs, "info", id, "color: settings saved (enabled %v, bypass %v, lut %q, encoder %s, %d kbps)", next.Enabled, next.Bypass, next.LUT, next.Encoder, next.BitrateKbps)
	writeJSON(w, 200, map[string]any{"ok": true, "channel_id": id, "color": next, "status": ws.channelColorStatus(id)})
}

func (ws *webServer) channelColorStatus(id string) *ColorStatus {
	ws.s.mu.Lock()
	defer ws.s.mu.Unlock()
	w := ws.s.workers[id]
	if w == nil || w.agent == nil {
		return nil
	}
	w.agent.colorMu.Lock()
	g := w.agent.grade
	w.agent.colorMu.Unlock()
	if g == nil {
		return nil
	}
	st := g.ColorStatus()
	return &st
}

func (ws *webServer) channelPreview(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ws.s.mu.Lock()
	cw := ws.s.workers[id]
	var g *gradeStage
	if cw != nil && cw.agent != nil {
		cw.agent.colorMu.Lock()
		g = cw.agent.grade
		cw.agent.colorMu.Unlock()
	}
	ws.s.mu.Unlock()
	if g == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	b, ok := g.Preview()
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(b)
}

func (ws *webServer) listLUTsHandler(w http.ResponseWriter, r *http.Request) {
	l, err := listLUTs(ws.s.lutDir())
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"luts": l})
}

// uploadLUT accepts multipart/form-data (field "file") or a raw body with ?name=<file>.cube.
func (ws *webServer) uploadLUT(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxLUTBytes+(1<<16))
	name := r.URL.Query().Get("name")
	var data []byte
	ct := r.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "multipart/form-data") {
		if err := r.ParseMultipartForm(maxLUTBytes + (1 << 16)); err != nil {
			writeErr(w, 400, "invalid upload: "+err.Error())
			return
		}
		f, hdr, err := r.FormFile("file")
		if err != nil {
			writeErr(w, 400, "missing file field")
			return
		}
		defer f.Close()
		if name == "" {
			name = hdr.Filename
			// mime/multipart reduces the filename to its base name; inspect the raw header so
			// client paths and traversal attempts are rejected instead of silently renamed.
			if cd := hdr.Header.Get("Content-Disposition"); cd != "" {
				if _, params, err := mime.ParseMediaType(cd); err == nil {
					if raw, ok := params["filename"]; ok {
						name = raw
					}
				}
			}
		}
		data, err = io.ReadAll(io.LimitReader(f, maxLUTBytes+1))
		if err != nil {
			writeErr(w, 400, "cannot read upload: "+err.Error())
			return
		}
	} else {
		var err error
		data, err = io.ReadAll(io.LimitReader(r.Body, maxLUTBytes+1))
		if err != nil {
			writeErr(w, 400, "cannot read upload: "+err.Error())
			return
		}
	}
	name = strings.TrimSpace(name)
	if strings.ContainsAny(name, "/\\") || strings.Contains(name, "..") {
		writeErr(w, 400, "invalid LUT file name")
		return
	}
	if !strings.HasSuffix(strings.ToLower(name), ".cube") && name != "" && !strings.Contains(name, ".") {
		name += ".cube"
	}
	if !validLUTName(name) {
		writeErr(w, 400, "LUT file name must be a plain name ending in .cube (letters, digits, spaces, '.', '_', '-', '+', '(', ')')")
		return
	}
	if len(data) > maxLUTBytes {
		writeErr(w, 413, "LUT file is larger than 20 MB")
		return
	}
	if err := checkCube(data); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := writeFileAtomic(ws.s.lutDir(), name, data, 0o640); err != nil {
		writeErr(w, 500, "cannot store LUT: "+err.Error())
		return
	}
	emitLog(ws.s.logs, "info", "", "color: LUT %q uploaded (%d bytes)", name, len(data))
	l, _ := listLUTs(ws.s.lutDir())
	writeJSON(w, 201, map[string]any{"ok": true, "lut": LUTInfo{Name: name, Size: int64(len(data))}, "luts": l})
}

func (ws *webServer) deleteLUT(w http.ResponseWriter, r *http.Request) {
	name, err := url.PathUnescape(r.PathValue("name"))
	if err != nil {
		writeErr(w, 400, "invalid LUT file name")
		return
	}
	if !validLUTName(name) {
		writeErr(w, 400, "invalid LUT file name")
		return
	}
	p := filepath.Join(ws.s.lutDir(), name)
	if err := os.Remove(p); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeErr(w, 404, fmt.Sprintf("LUT %q not found", name))
			return
		}
		writeErr(w, 500, err.Error())
		return
	}
	emitLog(ws.s.logs, "info", "", "color: LUT %q deleted", name)
	l, _ := listLUTs(ws.s.lutDir())
	writeJSON(w, 200, map[string]any{"ok": true, "luts": l})
}

func (ws *webServer) colorCapsHandler(w http.ResponseWriter, r *http.Request) {
	ws.s.mu.Lock()
	ff := ""
	if ws.s.cfg != nil {
		ff = ws.s.cfg.FFmpeg
	}
	ws.s.mu.Unlock()
	writeJSON(w, 200, colorCapsWait(ff))
}

// jsonHasKey reports whether a JSON object body contains key at the top level.
func jsonHasKey(body []byte, key string) bool {
	var raw map[string]json.RawMessage
	if json.Unmarshal(body, &raw) != nil {
		return false
	}
	_, ok := raw[key]
	return ok
}

// preserveChannelColors keeps saved per-channel grading settings for channels whose submitted
// JSON omitted "color" (e.g. the channel edit form or the device settings save).
func preserveChannelColors(cur *Config, next *Config, body []byte) {
	var probe struct {
		Channels []map[string]json.RawMessage `json:"channels"`
	}
	if json.Unmarshal(body, &probe) != nil || probe.Channels == nil {
		return
	}
	has := map[string]bool{}
	for _, rc := range probe.Channels {
		var id string
		if v, ok := rc["id"]; ok {
			_ = json.Unmarshal(v, &id)
		}
		if _, ok := rc["color"]; ok {
			has[id] = true
		}
	}
	curByID := map[string]*ColorConfig{}
	for _, ch := range cur.EffectiveChannels() {
		if ch.Color != nil {
			c := *ch.Color
			curByID[ch.ID] = &c
		}
	}
	if len(next.Channels) == 0 {
		return
	}
	ids := EnsureChannelIDs(next.Channels)
	for i := range next.Channels {
		id := ids[i].ID
		if has[id] || next.Channels[i].Color != nil {
			continue
		}
		if c, ok := curByID[id]; ok {
			next.Channels[i].Color = c
		}
	}
}
