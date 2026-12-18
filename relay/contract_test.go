package main

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/surgepointprod/srt-relay/internal/control"
)

func TestABRValidationEnabledVsDisabled(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	reg := NewEdgeRegistry(store)
	reg.Heartbeat(control.Heartbeat{ID: "edge-1", Stream: "cam-a", Config: control.EdgeConfig{Version: 1}}, "127.0.0.1", time.Now())

	cases := []struct {
		name    string
		abr     control.ABR
		wantErr string
	}{
		{"disabled with min 0", control.ABR{Enabled: false, MinKbps: 0, MaxKbps: 0}, ""},
		{"disabled with min below 100", control.ABR{Enabled: false, MinKbps: 50, MaxKbps: 0}, ""},
		{"disabled with negative min", control.ABR{Enabled: false, MinKbps: -1, MaxKbps: 0}, "0-200000"},
		{"enabled valid", control.ABR{Enabled: true, MinKbps: 3000, MaxKbps: 10000}, ""},
		{"enabled min below 100", control.ABR{Enabled: true, MinKbps: 0, MaxKbps: 10000}, "100 <= min"},
		{"enabled min 99", control.ABR{Enabled: true, MinKbps: 99, MaxKbps: 10000}, "100 <= min"},
		{"enabled max below min", control.ABR{Enabled: true, MinKbps: 5000, MaxKbps: 4000}, "100 <= min"},
		{"enabled max above 200000", control.ABR{Enabled: true, MinKbps: 3000, MaxKbps: 200001}, "100 <= min"},
	}
	for _, c := range cases {
		abr := c.abr
		got, err := reg.Apply("edge-1", ConfigPatch{ABR: &abr})
		if c.wantErr == "" {
			if err != nil {
				t.Errorf("%s: unexpected error %v", c.name, err)
			} else if got.ABR != abr {
				t.Errorf("%s: ABR = %+v, want %+v", c.name, got.ABR, abr)
			}
		} else if err == nil || !strings.Contains(err.Error(), c.wantErr) {
			t.Errorf("%s: err = %v, want containing %q", c.name, err, c.wantErr)
		}
	}
}

func TestInfoFixedPortRange(t *testing.T) {
	h := newTestHub(t)
	api := NewAPI(h, h.cfg)
	srv := httptest.NewServer(api.Routes())
	defer srv.Close()
	resp, err := srv.Client().Get(srv.URL + "/api/info")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var info map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		t.Fatal(err)
	}
	if info["fixed_port_min"] != float64(1024) || info["fixed_port_max"] != float64(65535) {
		t.Fatalf("fixed port range = %v-%v", info["fixed_port_min"], info["fixed_port_max"])
	}
	// The advertised bounds match what CreateStream enforces.
	if _, err := h.CreateStream(StreamDef{Name: "lo", PublishPort: FixedPortMin - 1}); err == nil {
		t.Error("port below fixed_port_min accepted")
	}
	if _, err := h.CreateStream(StreamDef{Name: "hi", PublishPort: FixedPortMax + 1}); err == nil {
		t.Error("port above fixed_port_max accepted")
	}
	if _, err := h.CreateStream(StreamDef{Name: "shared", PublishPort: h.cfg.SRTPort}); err == nil {
		t.Error("shared SRT port accepted as fixed port")
	}
	if _, err := h.CreateStream(StreamDef{Name: "ok", PublishPort: 9051, PlayPort: 9052}); err != nil {
		t.Errorf("valid fixed ports rejected: %v", err)
	}
}
