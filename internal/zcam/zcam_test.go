package zcam

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestClientAgainstFakeCamera(t *testing.T) {
	var mu sync.Mutex
	bitrate := int64(10000000)
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, r.URL.String())
		switch r.URL.Path {
		case "/info":
			w.Write([]byte(`{"model":"e2","sw":"0.98","sn":"329A0010009","eth_ip":"192.168.9.81"}`))
		case "/ctrl/session":
			w.Write([]byte(`{"code":0}`))
		case "/ctrl/stream_setting":
			q := r.URL.Query()
			if q.Get("index") != "stream1" {
				http.Error(w, "bad index", 400)
				return
			}
			if q.Get("action") == "query" {
				w.Write([]byte(`{"code":0,"stream1":{"width":1920,"height":1080,"fps":59.94,"venc":"h265","bitrate":` + itoa(bitrate) + `}}`))
				return
			}
			if b := q.Get("bitrate"); b != "" {
				bitrate = atoi(b)
				w.Write([]byte(`{"code":0,"desc":"","msg":""}`))
				return
			}
			w.Write([]byte(`{"code":-1,"msg":"bad"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := New(strings.TrimPrefix(srv.URL, "http://"))
	ctx := context.Background()
	info, err := c.Info(ctx)
	if err != nil || info.Model != "e2" || info.SN != "329A0010009" {
		t.Fatalf("info %+v %v", info, err)
	}
	if err := c.Session(ctx); err != nil {
		t.Fatal(err)
	}
	st, err := c.QueryStream(ctx)
	if err != nil || st.Bitrate != 10000000 || st.Width != 1920 || st.Venc != "h265" {
		t.Fatalf("query %+v %v", st, err)
	}
	if err := c.SetBitrate(ctx, 6000000); err != nil {
		t.Fatal(err)
	}
	if st, _ = c.QueryStream(ctx); st.Bitrate != 6000000 {
		t.Fatalf("bitrate not applied: %d", st.Bitrate)
	}
	found := false
	for _, u := range calls {
		if u == "/ctrl/stream_setting?bitrate=6000000&index=stream1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("set call not seen: %v", calls)
	}
	if !strings.HasPrefix(c.RTSPURL(), "rtsp://127.0.0.1/live_stream") {
		t.Fatal(c.RTSPURL())
	}
}

func TestSessionBusy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(409) }))
	defer srv.Close()
	if err := New(srv.URL).Session(context.Background()); err != ErrSessionBusy {
		t.Fatal(err)
	}
}

func TestErrorCode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"code":-1,"msg":"busy"}`)) }))
	defer srv.Close()
	if err := New(srv.URL).SetBitrate(context.Background(), 1); err == nil {
		t.Fatal("expected error")
	}
}

func itoa(v int64) string {
	b := []byte{}
	if v == 0 {
		return "0"
	}
	for v > 0 {
		b = append([]byte{byte('0' + v%10)}, b...)
		v /= 10
	}
	return string(b)
}

func atoi(s string) int64 {
	var n int64
	for _, c := range s {
		n = n*10 + int64(c-'0')
	}
	return n
}
