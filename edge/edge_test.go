package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseWANIfaces(t *testing.T) {
	ls := ParseWANIfaces("eth0:10, wwan0:5,192.168.8.2,usb0")
	if len(ls) != 4 || ls[0].Iface != "eth0" || ls[0].Weight != 10 || ls[1].Weight != 5 || ls[2].SourceIP != "192.168.8.2" || ls[3].Iface != "usb0" {
		t.Fatalf("%+v", ls)
	}
	r, err := ResolveLinks([]WANLink{{Iface: "lo"}, {SourceIP: "127.0.0.2"}})
	if err != nil || r[0].SourceIP != "127.0.0.1" || r[1].SourceIP != "127.0.0.2" {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := ResolveLinks([]WANLink{{Iface: "does-not-exist0"}}); err == nil {
		t.Fatal("expected error")
	}
}

func TestDefaultsAreUltraLowLatency(t *testing.T) {
	c := &Config{Stream: "cam", Role: "sender"}
	c.Relay.Host = "relay"
	c.Defaults()
	if c.SRT.Profile != "ultra_low_latency" || c.SRT.LatencyMs != 120 || !strings.Contains(c.SRT.FEC, "arq:always") {
		t.Fatalf("%+v", c.SRT)
	}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	c.WAN.Mode = "broadcast"
	if err := c.Validate(); err == nil {
		t.Fatal("broadcast with <2 links accepted")
	}
}

func TestSDIEncodeArgsLowLatency(t *testing.T) {
	c := &Config{}
	c.Input.SDI.Device, c.Input.SDI.DeckLink = "decklink", "DeckLink Mini Recorder"
	c.Defaults()
	a := strings.Join(SDIEncodeArgs(c, 8000), " ")
	for _, want := range []string{"-f decklink -i DeckLink Mini Recorder", "-tune zerolatency", "-bf 0", "-g 30", "-keyint_min 30", "-sc_threshold 0",
		"-b:v 8000k", "-maxrate 8000k", "-bufsize 4000k", "-muxdelay 0", "-flush_packets 1"} {
		if !strings.Contains(a, want) {
			t.Errorf("missing %q in %s", want, a)
		}
	}
	c.Input.SDI.Codec, c.Input.SDI.HWAccel = "hevc", "nvenc"
	a = strings.Join(SDIEncodeArgs(c, 6000), " ")
	if !strings.Contains(a, "hevc_nvenc") || !strings.Contains(a, "-zerolatency 1") || !strings.Contains(a, "-bf 0") {
		t.Fatal(a)
	}
}

func TestZCamRemuxIsPassThrough(t *testing.T) {
	a := strings.Join(ZCamRemuxArgs("rtsp://10.0.0.5/live_stream"), " ")
	if !strings.Contains(a, "-c copy") || !strings.Contains(a, "-rtsp_transport tcp") || !strings.Contains(a, "-fflags nobuffer") || strings.Contains(a, "libx26") {
		t.Fatal(a)
	}
}

func TestSRTLAIPsFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x", "ips")
	if err := WriteIPsFile(p, []WANLink{{SourceIP: "10.0.0.2"}, {SourceIP: "192.168.8.100"}}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	if string(b) != "10.0.0.2\n192.168.8.100\n" {
		t.Fatalf("%q", b)
	}
	c := &Config{}
	c.Relay.Host = "relay.example.com"
	c.WAN.SRTLA.IPsFile = p
	c.Defaults()
	if got := strings.Join(SRTLAArgs(c), " "); got != "6000 relay.example.com 5000 "+p {
		t.Fatal(got)
	}
}
