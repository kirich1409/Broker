package memorybudget

import (
	"testing"
	"time"
)

func TestLeasePhases(t *testing.T) {
	cfg := Config{Node: "mac"}
	r := Resource{Generation: "a", Cold: true}
	p := Probe{ID: "lease", Resources: []Resource{r}}
	f := Frame{Snapshot: host(10, 8), Instances: map[Key]Instance{warm: {Peak: value(8)}}, Bindings: map[string]Key{"a": warm}}
	d := Evaluate(cfg, p, f, Checkpoint{}, 10)
	expect(t, d.Decision, "start", "fits")
	if len(d.Reserve) != 1 || *d.Growth != 8 {
		t.Fatal(d)
	}
	p.Active = d.Reserve
	p.Resources = []Resource{{Generation: "b"}, {Generation: "c"}}
	f.Bindings = map[string]Key{"b": warm, "c": warm}
	f.Free = value(2)
	for _, row := range []struct{ m, remaining int64 }{{6, 0}, {9, 2}} {
		f.Measured[warm] = Reading{10, value(row.m)}
		d = Evaluate(cfg, p, f, d.Checkpoint, 10)
		expect(t, d.Decision, "start", "fits")
		if len(d.Reserve) != 1 || *d.Remaining != row.remaining {
			t.Fatal(d)
		}
	}
	// Rejected replacement must not lower an existing forecast.
	f.Instances[warm] = Instance{Peak: value(20)}
	d = Evaluate(cfg, p, f, d.Checkpoint, 10)
	expect(t, d.Decision, "wait", "low_headroom")
	if len(d.Observe) != 0 || len(d.Reserve) != 0 {
		t.Fatal(d)
	}
	// The first observation of a warm process also requires M.
	p.Active = nil
	f.Instances[warm] = Instance{Peak: value(8)}
	delete(f.Measured, warm)
	d = Evaluate(cfg, p, f, d.Checkpoint, 10)
	expect(t, d.Decision, "wait", "usage_unknown")
	f.Measured[warm] = Reading{10, value(6)}
	d = Evaluate(cfg, p, f, d.Checkpoint, 11)
	expect(t, d.Decision, "start", "fits")
	if *d.Growth != 2 {
		t.Fatal(d)
	}
}

func TestBoundedRead(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	s := NewReader(Config{Read: func(Probe) Frame { <-block; return Frame{Snapshot: host(1, 1)} }})
	start := time.Now()
	for range 10 {
		if s.Sample(Probe{}).At != 0 {
			t.Fatal("late source")
		}
	}
	if time.Since(start) > time.Second {
		t.Fatal("unbounded source")
	}
}
