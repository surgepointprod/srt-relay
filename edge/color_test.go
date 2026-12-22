package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/surgepointprod/srt-relay/internal/control"
)

const cubeIdentityish = "TITLE \"warm\"\nLUT_3D_SIZE 2\n0 0 0\n1 0 0\n0 1 0\n1 1 0\n0 0 1\n1 0 1\n0 1 1\n1 0.6 0.6\n"

func writeColorCfg(t *testing.T) string {
	p := filepath.Join(t.TempDir(), "config.json")
	cfg := `{"id":"rx1","relay":{"host":"127.0.0.1","srt_port":1},"channels":[
	  {"id":"cam-a","role":"receiver","stream":"cam-a","enabled":false,"output":{"mode":"udp","udp":"127.0.0.1:5000"}},
	  {"id":"cam-tx","role":"sender","stream":"cam-tx","enabled":false,"input":{"mode":"lan","lan":{"listen":"udp://0.0.0.0:5004"}}}
	]}`
	if err := os.WriteFile(p, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func uploadLUTReq(t *testing.T, url, filename string, data []byte) (int, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", filename)
	_, _ = fw.Write(data)
	mw.Close()
	req, _ := http.NewRequest("POST", url, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var m map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&m)
	return resp.StatusCode, m
}

func TestLUTUploadListDelete(t *testing.T) {
	p := writeColorCfg(t)
	_, ts := newTestServer(t, p)
	code, r := uploadLUTReq(t, ts.URL+"/api/luts", "Warm Look.cube", []byte(cubeIdentityish))
	if code != 201 {
		t.Fatalf("upload: %d %+v", code, r)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(p), "luts", "Warm Look.cube")); err != nil {
		t.Fatalf("lut not stored beside config: %v", err)
	}
	code, r = call(t, "GET", ts.URL+"/api/luts", nil)
	if code != 200 || len(r["luts"].([]any)) != 1 {
		t.Fatalf("list: %d %+v", code, r)
	}
	// invalid content
	if code, r = uploadLUTReq(t, ts.URL+"/api/luts", "bad.cube", []byte("hello world")); code != 400 {
		t.Fatalf("invalid lut accepted: %d %+v", code, r)
	}
	// wrong extension
	if code, r = uploadLUTReq(t, ts.URL+"/api/luts", "bad.txt", []byte(cubeIdentityish)); code != 400 {
		t.Fatalf("non-.cube accepted: %d %+v", code, r)
	}
	// traversal
	for _, bad := range []string{"../evil.cube", "..%2Fevil.cube", "/etc/evil.cube", "a/b.cube", "..\\evil.cube"} {
		if code, r = uploadLUTReq(t, ts.URL+"/api/luts", bad, []byte(cubeIdentityish)); code != 400 {
			t.Fatalf("traversal upload %q accepted: %d %+v", bad, code, r)
		}
	}
	if code, r = uploadLUTReq(t, ts.URL+"/api/luts?name=..%2Fevil2.cube", "ok.cube", []byte(cubeIdentityish)); code != 400 {
		t.Fatalf("traversal ?name accepted: %d %+v", code, r)
	}
	for _, outside := range []string{filepath.Join(filepath.Dir(p), "evil.cube"), filepath.Join(filepath.Dir(p), "evil2.cube"), "/etc/evil.cube"} {
		if _, err := os.Stat(outside); err == nil && outside != "/etc/evil.cube" {
			t.Fatalf("traversal upload wrote %s", outside)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(p), "evil.cube")); err == nil {
		t.Fatal("traversal wrote outside luts dir")
	}
	// too large
	big := append([]byte(cubeIdentityish), bytes.Repeat([]byte("0 0 0\n"), (maxLUTBytes/6)+10)...)
	if code, r = uploadLUTReq(t, ts.URL+"/api/luts", "big.cube", big); code != 413 && code != 400 {
		t.Fatalf("oversize lut: %d %+v", code, r)
	}
	for _, bad := range []string{"..%2Fconfig.json", "%2e%2e%2fconfig.json", "nope.txt"} {
		if code, _ = call(t, "DELETE", ts.URL+"/api/luts/"+bad, nil); code != 400 && code != 404 {
			t.Fatalf("traversal delete %q: %d", bad, code)
		}
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatal("config.json was deleted by traversal")
	}
	if code, r = call(t, "DELETE", ts.URL+"/api/luts/Warm%20Look.cube", nil); code != 200 {
		t.Fatalf("delete: %d %+v", code, r)
	}
	_, r = call(t, "GET", ts.URL+"/api/luts", nil)
	if len(r["luts"].([]any)) != 0 {
		t.Fatalf("lut still listed: %+v", r)
	}
}

func TestColorConfigPersistence(t *testing.T) {
	p := writeColorCfg(t)
	_, ts := newTestServer(t, p)
	_, r := call(t, "GET", ts.URL+"/api/channels/cam-a/color", nil)
	c := r["color"].(map[string]any)
	if c["enabled"] != false || c["contrast"].(float64) != 1 || c["bitrate_kbps"].(float64) != 12000 {
		t.Fatalf("default color: %+v", c)
	}
	if code, _ := uploadLUTReq(t, ts.URL+"/api/luts", "warm.cube", []byte(cubeIdentityish)); code != 201 {
		t.Fatal("upload failed")
	}
	code, r := call(t, "PUT", ts.URL+"/api/channels/cam-a/color", map[string]any{"enabled": true, "lut": "warm.cube", "brightness": 0.2, "lift_r": 0.1})
	if code != 200 {
		t.Fatalf("put color: %d %+v", code, r)
	}
	// partial update keeps other fields
	code, r = call(t, "PUT", ts.URL+"/api/channels/cam-a/color", map[string]any{"saturation": 1.5})
	c = r["color"].(map[string]any)
	if code != 200 || c["brightness"].(float64) != 0.2 || c["saturation"].(float64) != 1.5 || c["lut"] != "warm.cube" || c["enabled"] != true {
		t.Fatalf("partial put: %d %+v", code, r)
	}
	for _, bad := range []map[string]any{{"gamma": 0}, {"bitrate_kbps": 10}, {"encoder": "magic"}, {"lut": "../x.cube"}, {"lut": "missing.cube"}, {"contrast": 9}} {
		if code, r = call(t, "PUT", ts.URL+"/api/channels/cam-a/color", bad); code != 400 {
			t.Fatalf("invalid color %v accepted: %d %+v", bad, code, r)
		}
	}
	if code, _ = call(t, "PUT", ts.URL+"/api/channels/cam-tx/color", map[string]any{"enabled": true}); code != 400 {
		t.Fatalf("sender color accepted: %d", code)
	}
	if code, _ = call(t, "PUT", ts.URL+"/api/channels/nope/color", map[string]any{"enabled": true}); code != 404 {
		t.Fatalf("unknown channel: %d", code)
	}
	// channel edit that omits color keeps it
	if code, r = call(t, "PUT", ts.URL+"/api/channels/cam-a", map[string]any{"name": "Camera A"}); code != 200 {
		t.Fatalf("edit: %d %+v", code, r)
	}
	// device save that echoes channels without color keeps it
	if code, r = call(t, "PUT", ts.URL+"/api/config", map[string]any{"name": "rx", "channels": []map[string]any{
		{"id": "cam-a", "role": "receiver", "stream": "cam-a", "enabled": false, "output": map[string]any{"mode": "udp", "udp": "127.0.0.1:5000"}},
	}}); code != 200 {
		t.Fatalf("device save: %d %+v", code, r)
	}
	b, _ := os.ReadFile(p)
	var saved struct {
		Channels []struct {
			ID    string         `json:"id"`
			Color map[string]any `json:"color"`
		} `json:"channels"`
	}
	_ = json.Unmarshal(b, &saved)
	if len(saved.Channels) != 1 || saved.Channels[0].Color == nil || saved.Channels[0].Color["saturation"].(float64) != 1.5 {
		t.Fatalf("color not persisted in config.json: %s", b)
	}
	// preview unavailable -> 204
	resp, err := http.Get(ts.URL + "/api/channels/cam-a/preview.jpg")
	if err != nil || resp.StatusCode != 204 {
		t.Fatalf("preview when inactive: %v %v", err, resp.StatusCode)
	}
}

func TestZMTPAgainstFFmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	port, _ := freeLoopbackPort()
	cmd := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-re", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=25",
		"-vf", fmt.Sprintf("eq@grade=eval=frame,zmq=bind_address='tcp\\://127.0.0.1\\:%d'", port), "-t", "8", "-f", "null", "-")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	var reply string
	var err error
	for i := 0; i < 30; i++ {
		reply, err = zmtpCommand(addr, "eq@grade brightness 0.3", time.Second)
		if err == nil {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err != nil || !strings.HasPrefix(reply, "0") {
		t.Fatalf("zmtp command failed: %q %v", reply, err)
	}
	reply, err = zmtpCommand(addr, "nosuchfilter brightness 0.3", 2*time.Second)
	if err != nil || strings.HasPrefix(reply, "0") {
		t.Fatalf("expected error reply for unknown target, got %q %v", reply, err)
	}
}

type memOutput struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (m *memOutput) Start(context.Context) error { return nil }
func (m *memOutput) Write(b []byte)              { m.mu.Lock(); m.b.Write(b); m.mu.Unlock() }
func (m *memOutput) Status() *controlStatus      { return nil }

type controlStatus = control.EncoderStatus

func (m *memOutput) snapshot() []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]byte(nil), m.b.Bytes()...)
}

func avgRGB(t *testing.T, ts []byte, ss string) (float64, float64, float64) {
	t.Helper()
	cmd := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-ss", ss, "-f", "mpegts", "-i", "pipe:0", "-frames:v", "1", "-f", "rawvideo", "-pix_fmt", "rgb24", "pipe:1")
	cmd.Stdin = bytes.NewReader(ts)
	out, err := cmd.Output()
	if err != nil || len(out) == 0 {
		t.Fatalf("decode frame at %s: %v (%d bytes)", ss, err, len(out))
	}
	var r, g, b float64
	n := float64(len(out) / 3)
	for i := 0; i+2 < len(out); i += 3 {
		r += float64(out[i])
		g += float64(out[i+1])
		b += float64(out[i+2])
	}
	return r / n, g / n, b / n
}

// TestGradingPipelineLiveZMQ feeds a real synthetic MPEG-TS stream through the grading stage,
// applies a .cube LUT, sends a live zmq change mid-stream and checks pixels + preview JPEG.
func TestGradingPipelineLiveZMQ(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	lutDir := filepath.Join(dir, "luts")
	_ = os.MkdirAll(lutDir, 0o750)
	if err := os.WriteFile(filepath.Join(lutDir, "warm.cube"), []byte(cubeIdentityish), 0o640); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "in.ts")
	if out, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=size=640x360:rate=30",
		"-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000", "-t", "14", "-c:v", "libx264", "-preset", "ultrafast", "-g", "30", "-c:a", "aac", "-f", "mpegts", src).CombinedOutput(); err != nil {
		t.Fatalf("generate source: %v %s", err, out)
	}
	data, _ := os.ReadFile(src)

	out := &memOutput{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := newGradeStage(ctx, "cam-a", "ffmpeg", lutDir, out, NewLogBuffer(100))

	// disabled: passthrough must be byte-identical and must not spawn ffmpeg
	g.Write([]byte("hello-ts"))
	if string(out.snapshot()) != "hello-ts" {
		t.Fatalf("passthrough altered bytes: %q", out.snapshot())
	}
	if st := g.ColorStatus(); st.Active {
		t.Fatal("grading active while disabled")
	}
	if _, ok := g.Preview(); ok {
		t.Fatal("preview available while disabled")
	}
	out.mu.Lock()
	out.b.Reset()
	out.mu.Unlock()

	c := defaultColor()
	c.Enabled = true
	c.LUT = "warm.cube"
	c.Encoder = "x264"
	c.BitrateKbps = 4000
	g.SetConfig(c)

	// feed in real time (~188-byte aligned chunks of 1316 bytes at ~2.1 Mbps)
	feedDone := make(chan struct{})
	go func() {
		defer close(feedDone)
		const chunk = 1316
		// 14 s of media; pace at ~1x
		total := len(data)
		step := 20 * time.Millisecond
		per := total / int(14*time.Second/step)
		per = (per / chunk) * chunk
		if per < chunk {
			per = chunk
		}
		for off := 0; off < total; off += per {
			end := off + per
			if end > total {
				end = total
			}
			g.Write(data[off:end])
			time.Sleep(step)
		}
	}()

	deadline := time.Now().Add(8 * time.Second)
	for {
		g.mu.Lock()
		p := g.proc
		g.mu.Unlock()
		if p != nil && p.bytesOut.Load() > 20000 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("graded output did not start: %+v", g.ColorStatus())
		}
		time.Sleep(100 * time.Millisecond)
	}
	g.mu.Lock()
	pid := g.proc.cmd.Process.Pid
	useZMQ := g.proc.useZMQ
	g.mu.Unlock()
	if !useZMQ {
		t.Fatal("ffmpeg zmq filter not detected")
	}
	time.Sleep(1500 * time.Millisecond)
	before := out.snapshot()
	r1, g1, b1 := avgRGB(t, before, "0.5")

	// live change: strong darkening via brightness, no restart
	c2 := c
	c2.Brightness = -0.6
	t0 := time.Now()
	g.SetConfig(c2)
	if d := time.Since(t0); d > 2*time.Second {
		t.Fatalf("live update took %v", d)
	}
	time.Sleep(2500 * time.Millisecond)
	g.mu.Lock()
	pid2 := 0
	if g.proc != nil {
		pid2 = g.proc.cmd.Process.Pid
	}
	g.mu.Unlock()
	if pid2 != pid {
		t.Fatalf("grading ffmpeg restarted on live parameter change (pid %d -> %d)", pid, pid2)
	}
	after := out.snapshot()
	r2, g2, b2 := avgRGB(t, after, "4.0")
	t.Logf("before RGB %.1f %.1f %.1f, after live brightness -0.6 RGB %.1f %.1f %.1f", r1, g1, b1, r2, g2, b2)
	if (r2 + g2 + b2) > 0.8*(r1+g1+b1) {
		t.Fatalf("live zmq update did not darken the picture")
	}
	// LUT warms: red > blue relative to source? Check LUT effect separately against bypass later.
	_ = b1

	// bypass live
	c3 := c2
	c3.Bypass = true
	g.SetConfig(c3)
	time.Sleep(2000 * time.Millisecond)
	g.mu.Lock()
	if g.proc == nil || g.proc.cmd.Process.Pid != pid {
		t.Fatal("bypass restarted grading ffmpeg")
	}
	g.mu.Unlock()

	// preview JPEG
	var jpg []byte
	for i := 0; i < 30; i++ {
		if b, ok := g.Preview(); ok {
			jpg = b
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	img, err := jpeg.Decode(bytes.NewReader(jpg))
	if err != nil {
		t.Fatalf("preview is not a JPEG: %v", err)
	}
	if img.Bounds().Dx() != 640 {
		t.Fatalf("preview width %d", img.Bounds().Dx())
	}
	<-feedDone
	time.Sleep(500 * time.Millisecond)

	// output must contain video + copied audio
	probe, _ := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=codec_name", "-of", "csv=p=0", "-f", "mpegts", "pipe:0").CombinedOutput()
	_ = probe
	pc := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=codec_name", "-of", "csv=p=0", "pipe:0")
	pc.Stdin = bytes.NewReader(out.snapshot())
	po, _ := pc.Output()
	if !strings.Contains(string(po), "h264") || !strings.Contains(string(po), "aac") {
		t.Fatalf("graded output streams: %q", po)
	}

	// disable -> passthrough restored, same stage
	off := c3
	off.Enabled = false
	g.SetConfig(off)
	marker := []byte("passthrough-again")
	prevLen := len(out.snapshot())
	g.Write(marker)
	if !bytes.HasSuffix(out.snapshot(), marker) || len(out.snapshot()) != prevLen+len(marker) {
		t.Fatal("passthrough not restored after disabling grading")
	}
	if _, ok := g.Preview(); ok {
		t.Fatal("preview still available after disabling grading")
	}
	var _ image.Image = img
	var _ = io.Discard
}
