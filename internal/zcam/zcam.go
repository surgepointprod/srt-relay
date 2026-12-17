// Package zcam is a client for the Z CAM E2-series HTTP API
// (https://github.com/imaginevision/Z-Camera-Doc/blob/master/E2/protocol/http/http.md).
package zcam

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ErrSessionBusy is returned when another client owns the camera control session (HTTP 409).
var ErrSessionBusy = errors.New("z cam control session owned by another client")

// Client talks to one camera.
type Client struct {
	Base   string // e.g. http://192.168.1.50
	Stream string // stream0 | stream1 (default stream1, the network stream)
	HTTP   *http.Client
}

// New returns a client for host (IP or host:port).
func New(host string) *Client {
	base := host
	if !strings.HasPrefix(base, "http") {
		base = "http://" + base
	}
	return &Client{Base: strings.TrimRight(base, "/"), Stream: "stream1", HTTP: &http.Client{Timeout: 3 * time.Second}}
}

// RTSPURL is the camera's RTSP URL for the network stream.
func (c *Client) RTSPURL() string {
	u, err := url.Parse(c.Base)
	if err != nil {
		return ""
	}
	return "rtsp://" + u.Hostname() + "/live_stream"
}

func (c *Client) get(ctx context.Context, path string, q url.Values) (map[string]any, error) {
	u := c.Base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusConflict {
		return nil, ErrSessionBusy
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("z cam %s: HTTP %d", path, resp.StatusCode)
	}
	out := map[string]any{}
	if len(body) > 0 {
		if err := json.Unmarshal(body, &out); err != nil {
			return nil, fmt.Errorf("z cam %s: bad JSON: %w", path, err)
		}
	}
	if code, ok := out["code"]; ok {
		if f, ok := code.(float64); ok && f != 0 {
			return out, fmt.Errorf("z cam %s: code %v %v", path, code, out["msg"])
		}
	}
	return out, nil
}

// Info is the subset of GET /info used by the edge agent.
type Info struct {
	Model string         `json:"model"`
	SW    string         `json:"sw"`
	SN    string         `json:"sn"`
	EthIP string         `json:"eth_ip"`
	Raw   map[string]any `json:"-"`
}

// Info calls GET /info (also a liveness ping).
func (c *Client) Info(ctx context.Context) (Info, error) {
	m, err := c.get(ctx, "/info", nil)
	if err != nil {
		return Info{}, err
	}
	s := func(k string) string { v, _ := m[k].(string); return v }
	return Info{Model: s("model"), SW: s("sw"), SN: s("sn"), EthIP: s("eth_ip"), Raw: m}, nil
}

// Session calls GET /ctrl/session to verify/acquire control ownership.
func (c *Client) Session(ctx context.Context) error {
	_, err := c.get(ctx, "/ctrl/session", nil)
	return err
}

// StreamSetting is the parsed query result for the network stream.
type StreamSetting struct {
	Bitrate int64          `json:"bitrate"`
	Width   int            `json:"width"`
	Height  int            `json:"height"`
	FPS     float64        `json:"fps"`
	Venc    string         `json:"venc"`
	Raw     map[string]any `json:"-"`
}

func num(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case string:
		f, _ := strconv.ParseFloat(x, 64)
		return f
	}
	return 0
}

// findStream locates the stream object in a query response. The documented
// response shape is not specified, so accept top-level fields, a "streamN"
// object, or a "data" wrapper.
func findStream(m map[string]any, stream string) map[string]any {
	if v, ok := m[stream].(map[string]any); ok {
		return v
	}
	if v, ok := m["data"].(map[string]any); ok {
		return findStream(v, stream)
	}
	return m
}

// QueryStream calls GET /ctrl/stream_setting?index=<stream>&action=query.
func (c *Client) QueryStream(ctx context.Context) (StreamSetting, error) {
	m, err := c.get(ctx, "/ctrl/stream_setting", url.Values{"index": {c.Stream}, "action": {"query"}})
	if err != nil {
		return StreamSetting{}, err
	}
	s := findStream(m, c.Stream)
	venc, _ := s["venc"].(string)
	return StreamSetting{Bitrate: int64(num(s["bitrate"])), Width: int(num(s["width"])), Height: int(num(s["height"])),
		FPS: num(s["fps"]), Venc: venc, Raw: m}, nil
}

// SetBitrate changes the live network-stream bitrate without stopping the stream:
// GET /ctrl/stream_setting?index=stream1&bitrate=<bps>.
func (c *Client) SetBitrate(ctx context.Context, bps int64) error {
	_, err := c.get(ctx, "/ctrl/stream_setting", url.Values{"index": {c.Stream}, "bitrate": {strconv.FormatInt(bps, 10)}})
	return err
}
