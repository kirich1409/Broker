package disk

import (
	"errors"
	"testing"
	"time"
)

func TestVolumes(t *testing.T) {
	now := time.Now()
	calls := 0
	var free int64 = 64 << 20
	var fault error
	g := NewGuardWithProbe(func(path string) (int64, error) {
		calls++
		if path == "state" {
			return 64 << 20, nil
		}
		return free, fault
	})
	g.now = func() time.Time { return now }
	g.device = func(path string) (int32, error) {
		if path == "work" {
			return 2, nil
		}
		return 1, nil
	}
	state := Target{"state", "state"}
	targets := []Target{state, {"artifacts", "store"}, {"workspace", "work"}}
	if w := g.Check(64<<20, targets...); w != nil || calls != 2 {
		t.Fatal(w, calls)
	}
	free = 63 << 20
	for range 100 {
		w := g.Check(64<<20, targets...)
		if w == nil || w.Volume != "workspace" || w.Reason != "disk_low" || *w.Available != 63<<20 {
			t.Fatal(w)
		}
	}
	if calls != 4 || g.Check(64<<20, state) != nil {
		t.Fatal(calls)
	}
	for i, reason := range []string{"disk_unavailable", "disk_recovering", "disk_low", "disk_recovering", ""} {
		now = now.Add(Interval)
		free = 64 << 20
		fault = nil
		if i == 0 {
			fault = errors.New("private path")
		}
		if i == 2 {
			free = 63 << 20
		}
		w := g.Check(64<<20, targets...)
		if reason == "" {
			if w != nil {
				t.Fatal(w)
			}
		} else if w == nil || w.Reason != reason || (w.Available == nil) != (fault != nil) {
			t.Fatal(i, w)
		}
	}
}

func TestMarginTrace(t *testing.T) {
	// External bursts in units of one pair of capped log streams.
	for _, minMiB := range []int64{16, 32, 64, 128} {
		var unsafe, held int
		for _, free := range []int64{16, 32, 48, 64, 80, 96, 112, 128} {
			if free < minMiB {
				held++
				continue
			}
			if free-3*16 < Reserve>>20 {
				unsafe++
			}
		}
		t.Logf("minimum=%d MiB held=%d admitted below reserve after burst=%d", minMiB, held, unsafe)
		if minMiB == 64 && (unsafe != 0 || held != 3) {
			t.Fatal(held, unsafe)
		}
	}
}

func TestUnknownAliasAndExternalWrite(t *testing.T) {
	now := time.Now()
	free := int64(100)
	calls := 0
	g := NewGuardWithProbe(func(string) (int64, error) { calls++; return free, nil })
	g.now = func() time.Time { return now }
	broken := true
	g.device = func(path string) (int32, error) {
		if broken && path == "second" {
			return 0, errors.New("private path")
		}
		return 1, nil
	}
	targets := []Target{{"state", "first"}, {"workspace", "second"}}
	if w := g.Check(64, targets...); w == nil || w.Reason != "disk_unavailable" || w.Available != nil {
		t.Fatal(w)
	}
	broken = false
	now = now.Add(Interval)
	if w := g.Check(64, targets...); w == nil || w.Good != 1 || *w.Available != 100 {
		t.Fatal(w)
	}
	now = now.Add(Interval)
	if w := g.Check(64, targets...); w != nil || calls != 2 {
		t.Fatal(w, calls)
	}
	free = 0
	if w := g.Check(64, targets...); w == nil || w.Reason != "disk_low" || calls != 3 {
		t.Fatal(w, calls)
	}
}
