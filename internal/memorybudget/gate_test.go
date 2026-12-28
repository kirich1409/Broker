package memorybudget

import (
	"fmt"
	"math"
	"sync"
	"testing"
)

var (
	group  = Key{"mac", "group", "A"}
	warm   = Key{"mac", "instance", "A"}
	other  = Key{"mac", "group", "B"}
	remote = Key{"farm", "instance", "A"}
)

func need(k Key, p int64) Need { return Need{k, value(p), false} }
func host(at, h int64) Snapshot {
	return Snapshot{At: at, Free: value(h), Pressure: 1, Measured: map[Key]Reading{}}
}

func expect(t *testing.T, d Decision, state, reason string) {
	t.Helper()
	if d.State != state || d.Reason != reason {
		t.Fatalf("%+v, want %s/%s", d, state, reason)
	}
}

func TestSharedBudget(t *testing.T) {
	g := New("mac", 1, 0)
	s := host(1, 13)
	parts := []Need{need(group, 6), need(warm, 4), need(warm, 4), {Key: remote}}
	d := g.Try(1, s, "a", parts)
	expect(t, d, "start", "fits")
	if *d.Headroom != 12 || *d.Growth != 10 || *d.Remaining != 2 || len(g.active) != 2 {
		t.Fatal(d)
	}
	*d.Remaining = 999
	replay := g.Try(2, Snapshot{}, "a", parts)
	if !replay.Replay || *replay.Remaining != 2 {
		t.Fatal(replay)
	}
	expect(t, g.Try(2, s, "a", []Need{need(group, 5)}), "rejected", "invalid")
	b := []Need{need(other, 5)}
	for _, m := range []int64{0, 3} {
		s = host(3+m, 13-m)
		s.Measured[group] = Reading{s.At, value(m)}
		s.Measured[warm] = Reading{s.At, value(0)}
		d = g.Try(s.At, s, "b", b)
		expect(t, d, "wait", "low_headroom")
		if *d.Remaining != -3 || *d.Headroom != 12-m || *d.Growth != 15-m || len(g.active) != 2 {
			t.Fatal(d)
		}
	}
	s.Blocked = true
	expect(t, g.Try(7, s, "external", []Need{{Key: remote}}), "wait", "concurrency")
	expect(t, g.Try(7, Snapshot{}, "external", []Need{{Key: remote}}), "start", "external")
	g.Stopped(group)
	s.Blocked = false
	expect(t, g.Try(8, s, "b", b), "start", "fits")
	expect(t, g.Try(9, s, "reuse", []Need{need(group, 1)}), "rejected", "lifetime_conflict")
}

func TestWarmReplacementAndRollback(t *testing.T) {
	g := New("mac", 0, 0)
	expect(t, g.Try(1, host(1, 5), "prepare", []Need{need(warm, 4)}), "start", "fits")
	update := func(id string, at, m, p int64, extra ...Need) Decision {
		s := host(at, 5)
		s.Measured[warm] = Reading{at, value(m)}
		return g.Try(at, s, id, append([]Need{{warm, value(p), true}}, extra...))
	}
	expect(t, update("busy", 2, 3, 7, need(group, 2)), "wait", "low_headroom")
	if len(g.active) != 1 || g.active[warm] != 4 {
		t.Fatal(g.active)
	}
	for i, row := range [][3]int64{{3, 3, 0}, {3, 4, 1}, {5, 4, 0}, {2, 2, 0}} {
		d := update(fmt.Sprint(i), int64(i+3), row[0], row[1])
		expect(t, d, "start", "fits")
		if *d.Growth != row[2] || *d.Remaining != 5-row[2] || len(g.active) != 1 {
			t.Fatal(d)
		}
	}
	g.Stopped(warm)
	expect(t, update("stale", 8, 2, 3), "rejected", "lifetime_conflict")
}

func TestBoundedUnknown(t *testing.T) {
	for _, bad := range []string{"missing", "negative", "old", "future", "before_start", "pressure", "free", "old_host", "future_host", "forecast"} {
		t.Run(bad, func(t *testing.T) {
			g := New("mac", 0, 0)
			const now = 20000
			expect(t, g.Try(now-1, host(now-1, 10), "a", []Need{need(group, 4)}), "start", "fits")
			b := []Need{need(other, 5)}
			s := host(now, 10)
			r := Reading{now, value(4)}
			reason := "usage_unknown"
			switch bad {
			case "missing":
				r.Bytes = nil
			case "negative":
				r.Bytes = value(-1)
			case "old":
				r.At -= FreshMS + 1
			case "future":
				r.At++
			case "before_start":
				r.At -= 2
			case "pressure":
				s.Pressure = 0
				reason = "host_unknown"
			case "free":
				s.Free = nil
				reason = "host_unknown"
			case "old_host":
				s.At -= FreshMS + 1
				reason = "host_unknown"
			case "future_host":
				s.At++
				reason = "host_unknown"
			case "forecast":
				b[0].Peak = nil
				reason = "forecast_unknown"
			}
			s.Measured[group] = r
			d := g.Try(now, s, "b", b)
			expect(t, d, "wait", reason)
			if d.Growth != nil || d.Remaining != nil {
				t.Fatal(d)
			}
			expect(t, g.Try(now+TimeoutMS, s, "b", b), "unavailable", reason)
			if len(g.active) != 1 {
				t.Fatal(g.active)
			}
		})
	}
	g := New("mac", 0, 0)
	expect(t, g.Try(1, host(1, 10), "a", []Need{{Key: group}}), "wait", "forecast_unknown")
	expect(t, g.Try(2, host(2, 10), "a", []Need{need(group, 5)}), "start", "fits")
}

func TestInputLimits(t *testing.T) {
	g := New("mac", 0, 20)
	s := host(1, 0)
	expect(t, g.Try(1, s, "a", []Need{need(group, 11), need(warm, 10)}), "rejected", "too_large")
	expect(t, g.Try(1, s, "b", []Need{need(group, math.MaxInt64), need(warm, 1)}), "rejected", "overflow")
	expect(t, g.Try(1, s, "c", []Need{need(group, 1), need(group, 2)}), "rejected", "invalid")
	expect(t, g.Try(1, s, "d", []Need{need(group, -1)}), "rejected", "invalid")
	expect(t, g.Try(1, s, "e", []Need{need(group, 11)}), "start", "fits")
	s.Measured[group] = Reading{1, value(5)}
	d := g.Try(1, s, "f", []Need{need(warm, 10)})
	expect(t, d, "wait", "low_headroom")
	if *d.Remaining != -1 {
		t.Fatal(d)
	}
	s.Measured[group] = Reading{1, value(15)}
	expect(t, g.Try(2, s, "g", []Need{need(other, 5)}), "start", "fits")
}

func TestConcurrentReservations(t *testing.T) {
	for _, same := range []bool{false, true} {
		g := New("mac", 0, 0)
		s := host(1, 10)
		s.Measured[group] = Reading{1, value(0)}
		s.Measured[other] = Reading{1, value(0)}
		decisions := make(chan Decision, 32)
		var wg sync.WaitGroup
		for i := range cap(decisions) {
			wg.Go(func() {
				k := group
				id := "a"
				if i%2 == 1 && !same {
					k = other
					id = "b"
				}
				decisions <- g.Try(1, s, id, []Need{need(k, 6)})
			})
		}
		wg.Wait()
		close(decisions)
		starts := 0
		for d := range decisions {
			if d.State == "start" && !d.Replay {
				starts++
			}
			if d.State != "start" {
				expect(t, d, "wait", "low_headroom")
			}
		}
		if starts != 1 || len(g.active) != 1 {
			t.Fatal(starts, g.active)
		}
	}
}
