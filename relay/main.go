// Command relay is the AWS-hosted SRT relay: libsrt listener with stream-id
// routing, 1-to-many fan-out, socket groups, live SRT stats, the Starlink path
// optimizer, the edge control API and the web dashboard.
package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// Config is the relay configuration (flags override environment).
type Config struct {
	HTTPAddr   string
	SRTBind    string
	SRTPort    int
	SRTLAPort  int
	DataDir    string
	WebDir     string
	Password   string
	APIToken   string
	EdgeToken  string
	PublicHost string
	LatencyMs  int
	PeerIdleMs int
	RcvBuf     int
	SndBuf     int
	FC         int
	OheadBWPct int
	AutoCreate bool
}

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func envInt(k string, d int) int {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return d
}

func defaultWebDir() string {
	for _, c := range []string{"web", "../web", "/app/web"} {
		if st, err := os.Stat(filepath.Join(c, "index.html")); err == nil && !st.IsDir() {
			abs, _ := filepath.Abs(c)
			return abs
		}
	}
	if exe, err := os.Executable(); err == nil {
		return filepath.Join(filepath.Dir(exe), "web")
	}
	return "web"
}

func main() {
	var c Config
	flag.StringVar(&c.HTTPAddr, "http", env("RELAY_HTTP", ":8080"), "HTTP listen address (dashboard + API)")
	flag.StringVar(&c.SRTBind, "srt-bind", env("RELAY_SRT_BIND", "0.0.0.0"), "SRT bind IPv4 address")
	flag.IntVar(&c.SRTPort, "srt-port", envInt("RELAY_SRT_PORT", 9000), "SRT listener UDP port (stream-id routing)")
	flag.IntVar(&c.SRTLAPort, "srtla-port", envInt("RELAY_SRTLA_PORT", 0), "public SRTLA receiver port (informational; srtla-rec sidecar)")
	flag.StringVar(&c.DataDir, "data", env("RELAY_DATA", "data"), "state directory")
	flag.StringVar(&c.WebDir, "web", env("RELAY_WEB", ""), "dashboard directory")
	flag.StringVar(&c.Password, "password", env("RELAY_PASSWORD", ""), "dashboard password (empty disables auth)")
	flag.StringVar(&c.APIToken, "api-token", env("RELAY_API_TOKEN", ""), "bearer token for scripted API access")
	flag.StringVar(&c.EdgeToken, "edge-token", env("RELAY_EDGE_TOKEN", ""), "bearer token for edge agents (defaults to password)")
	flag.StringVar(&c.PublicHost, "public-host", env("RELAY_PUBLIC_HOST", ""), "public hostname/IP shown in device URLs")
	flag.IntVar(&c.LatencyMs, "latency", envInt("RELAY_LATENCY_MS", 80), "listener SRT latency floor in ms (callers may ask for more)")
	flag.IntVar(&c.PeerIdleMs, "peer-idle", envInt("RELAY_PEER_IDLE_MS", 5000), "SRT peer idle timeout ms")
	flag.IntVar(&c.RcvBuf, "rcvbuf", envInt("RELAY_RCVBUF", 0), "SRTO_RCVBUF bytes (0 = libsrt default)")
	flag.IntVar(&c.SndBuf, "sndbuf", envInt("RELAY_SNDBUF", 0), "SRTO_SNDBUF bytes (0 = libsrt default)")
	flag.IntVar(&c.FC, "fc", envInt("RELAY_FC", 0), "SRTO_FC packets (0 = libsrt default)")
	flag.IntVar(&c.OheadBWPct, "oheadbw", envInt("RELAY_OHEADBW", 25), "SRTO_OHEADBW percent for downlinks")
	flag.BoolVar(&c.AutoCreate, "auto-create", env("RELAY_AUTO_CREATE", "") == "1", "create streams on first connection")
	flag.Parse()
	if c.WebDir == "" {
		c.WebDir = defaultWebDir()
	}
	if c.Password == "" {
		log.Printf("WARNING: RELAY_PASSWORD is empty, dashboard and API are open")
	}
	store, err := OpenStore(c.DataDir)
	if err != nil {
		log.Fatal(err)
	}
	hub := NewHub(c, store)
	if err := hub.Start(); err != nil {
		log.Fatal(err)
	}
	api := NewAPI(hub, c)
	srv := &http.Server{Addr: c.HTTPAddr, Handler: api.Routes(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		log.Printf("dashboard/API on %s (web %s)", c.HTTPAddr, c.WebDir)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
	hub.Close()
}
