package abr

import (
	"testing"
	"time"
)

func TestStepsDownFastAndUpSlowly(t *testing.T) {
	c := New(Config{Enabled: true, MinKbps: 2000, MaxKbps: 10000}, 10000)
	t0 := time.Unix(0, 0)
	clean := Input{RTTMs: 40, LatencyMs: 800, SendMbps: 10}
	for i := 0; i < 5; i++ {
		if d := c.Step(clean, t0.Add(time.Duration(i)*time.Second)); d.Changed {
			t.Fatal("changed on clean link")
		}
	}
	// Loss burst -> immediate 25% step down.
	d := c.Step(Input{RTTMs: 45, LossPct: 4, LatencyMs: 800}, t0.Add(5*time.Second))
	if !d.Changed || d.Kbps != 7500 || d.State != "stepping_down" {
		t.Fatalf("%+v", d)
	}
	// Within cooldown: no second step.
	if d = c.Step(Input{RTTMs: 45, LossPct: 4, LatencyMs: 800}, t0.Add(6*time.Second)); d.Changed {
		t.Fatalf("stepped inside cooldown %+v", d)
	}
	// Severe (drops) after cooldown -> 50%.
	if d = c.Step(Input{RTTMs: 45, Drops: 3, LatencyMs: 800}, t0.Add(8*time.Second)); d.Kbps != 3750 {
		t.Fatalf("%+v", d)
	}
	// Severe again -> clamps at min.
	if d = c.Step(Input{RTTMs: 45, LossPct: 20, LatencyMs: 800}, t0.Add(10*time.Second)); d.Kbps != 2000 {
		t.Fatalf("%+v", d)
	}
	// Clean: holds for StableFor (10 s) before first up step.
	now := t0.Add(11 * time.Second)
	for i := 0; i < 9; i++ {
		if d = c.Step(clean, now.Add(time.Duration(i)*time.Second)); d.Changed {
			t.Fatalf("ramped too early at %d: %+v", i, d)
		}
	}
	d = c.Step(clean, now.Add(10*time.Second))
	if !d.Changed || d.Kbps != 2200 {
		t.Fatalf("expected first up step to 2200: %+v", d)
	}
	// Next up only after UpInterval (4 s).
	if d = c.Step(clean, now.Add(12*time.Second)); d.Changed {
		t.Fatal("up step inside interval")
	}
	if d = c.Step(clean, now.Add(14*time.Second)); !d.Changed || d.Kbps != 2420 {
		t.Fatalf("%+v", d)
	}
	st := c.Status()
	if st.StepsDown != 3 || st.StepsUp != 2 {
		t.Fatalf("%+v", st)
	}
}

func TestRTTSpikeAndBufferTriggers(t *testing.T) {
	c := New(Config{Enabled: true, MinKbps: 1000, MaxKbps: 8000}, 8000)
	t0 := time.Unix(0, 0)
	c.Step(Input{RTTMs: 40, LatencyMs: 1000}, t0)
	if d := c.Step(Input{RTTMs: 200, LatencyMs: 1000}, t0.Add(3*time.Second)); !d.Changed || d.Kbps != 6000 {
		t.Fatalf("rtt spike: %+v", d)
	}
	if d := c.Step(Input{RTTMs: 40, SndBufMs: 600, LatencyMs: 1000}, t0.Add(6*time.Second)); !d.Changed || d.Kbps != 4500 {
		t.Fatalf("buffer: %+v", d)
	}
	if d := c.Step(Input{RTTMs: 40, SndBufMs: 900, LatencyMs: 1000}, t0.Add(9*time.Second)); d.Kbps != 2250 {
		t.Fatalf("severe buffer: %+v", d)
	}
}

func TestDisabledAndSetConfig(t *testing.T) {
	c := New(Config{Enabled: false, MinKbps: 1000, MaxKbps: 8000}, 6000)
	if d := c.Step(Input{LossPct: 50}, time.Unix(10, 0)); d.Changed || d.State != "disabled" {
		t.Fatalf("%+v", d)
	}
	if n, changed := c.SetConfig(Config{Enabled: true, MinKbps: 1000, MaxKbps: 4000}); !changed || n != 4000 {
		t.Fatal(n, changed)
	}
}
