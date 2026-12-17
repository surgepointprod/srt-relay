package main

import (
	"testing"

	"github.com/surgepointprod/srt-relay/internal/control"
)

func TestBroadcastClearsConfigFEC(t *testing.T) {
	fec := "fec,cols:8,rows:4,layout:staircase,arq:always"
	// Startup: config file says broadcast + FEC (the ULL profile default has FEC).
	c := &Config{Stream: "cam", Role: "sender"}
	c.Relay.Host = "relay"
	c.Defaults()
	c.SRT.FEC = fec
	c.WAN.Mode = "broadcast"
	if got := normalizeBroadcastFEC(c.Tunable(0)); got.FEC != "" || got.MultiWAN != "broadcast" {
		t.Errorf("startup broadcast: config.fec = %q, multi_wan %q", got.FEC, got.MultiWAN)
	}
	for _, mode := range []string{"single", "backup", "srtla"} {
		c.WAN.Mode = mode
		if got := normalizeBroadcastFEC(c.Tunable(0)); got.FEC != fec {
			t.Errorf("%s: config.fec = %q, want %q", mode, got.FEC, fec)
		}
	}
	// Remote apply: a pushed config that leaves the edge in broadcast reports no FEC.
	if got := normalizeBroadcastFEC(control.EdgeConfig{Version: 3, FEC: fec, MultiWAN: "broadcast"}); got.FEC != "" || got.Version != 3 {
		t.Errorf("apply broadcast: %+v", got)
	}
	if got := normalizeBroadcastFEC(control.EdgeConfig{Version: 4, FEC: fec, MultiWAN: "backup"}); got.FEC != fec {
		t.Errorf("apply backup: %+v", got)
	}
}
