package host

import (
	"math"
	"testing"

	"resourcebroker/internal/config"
)

func testGuard() Guard {
	var g Guard
	g.Configure(&config.PressureGuard{Enabled: true, Enter: "5s", Resume: "10s", Fallback: "15s", High: 8192, Low: 4096}, 10000)
	return g
}

func point(at int64, level int32, in, out uint64) Sample {
	s := Sample{At: at, SwapIns: &in, SwapOuts: &out, PageSize: 4096}
	if level != 0 {
		s.Pressure = &level
	}
	return s
}

func TestGuardSwap(t *testing.T) {
	g := testGuard()
	for _, s := range []Sample{point(10000, 1, 1, 1), point(14000, 1, 5, 5), point(15000, 1, 6, 6)} {
		g.Update(s, s.At)
		if (g.View().Blocker() == "swap_activity") != (s.At == 15000) {
			t.Fatal(g.View())
		}
	}
	// A rate exactly equal to low is not a recovery. Only a full
	// interval of low traffic and normal pressure clears the pause.
	for _, s := range []Sample{point(20000, 1, 11, 6), point(25000, 1, 11, 6), point(30000, 2, 11, 6), point(35000, 1, 11, 6), point(44999, 1, 11, 6), point(45000, 1, 11, 6)} {
		g.Update(s, s.At)
		if (g.View().State == "monitoring") != (s.At == 45000) {
			t.Fatal(g.View())
		}
	}
	a, b := point(10000, 1, 1, 1), point(12000, 1, 3, 2)
	if r := rate(a, b); r == nil || *r != 6144 {
		t.Fatal(r)
	}
	for _, s := range []Sample{point(15000, 1, 0, 100), point(15000, 1, 100, 0), point(10000, 1, 2, 2), point(20001, 1, 2, 2), point(10001, 1, math.MaxUint64, math.MaxUint64), point(10001, 1, math.MaxUint64, 1), point(10001, 1, 1<<52, 1)} {
		if r := rate(a, s); r != nil {
			t.Fatalf("invalid rate %d", *r)
		}
	}
	b.PageSize = 16384
	if rate(a, b) != nil {
		t.Fatal("different page sizes")
	}
}

func TestGuardMissing(t *testing.T) {
	for _, source := range []string{"memory_pressure", "swap_activity"} {
		g := testGuard()
		for at := int64(10000); at <= 40000; at += 5000 {
			s := point(at, 0, uint64(at), 0)
			if source == "memory_pressure" {
				s = point(at, 4, 0, 0)
				s.SwapOuts = nil
			}
			g.Update(s, at)
			if !g.View().Degraded || at >= 15000 && g.View().Blocker() != source {
				t.Fatal(g.View())
			}
		}
		g.Update(Sample{At: 45000}, 45000)
		g.Tick(54999)
		if g.View().Blocker() != source || g.Deadline() != 55000 {
			t.Fatal(g.View(), g.Deadline())
		}
		g.Tick(55000)
		if g.View().State != "fallback" || g.Deadline() != 55001 || g.View().Rate != nil || g.View().Pressure != nil {
			t.Fatal(g.View())
		}
	}
	g := testGuard()
	g.Update(point(10000, 4, 0, 0), 10000)
	g.Update(point(14999, 4, 0, 0), 14999)
	g.Update(point(15000, 4, 0, 0), 14999) // future
	g.Update(point(10000, 1, 0, 0), 14999) // old
	if g.View().Blocker() != "" {
		t.Fatal(g.View())
	}
	g.Update(point(15000, 4, 0, 0), 15000)
	g.Tick(g.Deadline())
	if g.View().Blocker() != "memory_pressure" || g.View().Problem != "stale" || g.Deadline() != 30000 {
		t.Fatal(g.View(), g.Deadline())
	}
	g.Tick(g.Deadline())
	if g.View().State != "fallback" {
		t.Fatal(g.View())
	}
}

func TestGuardDiscontinuities(t *testing.T) {
	g := testGuard()
	g.Update(point(4000000, 4, 0, 0), 4000000)
	g.Update(point(4005000, 4, 0, 0), 4005000)
	cfg := g.policy
	cfg.High++
	g.Configure(&cfg, 4005000)
	if g.View().Blocker() != "memory_pressure" {
		t.Fatal(g.View())
	}
	for at := int64(4010000); at <= 4040000; at += 5000 {
		level := int32(1)
		if at%10000 == 0 {
			level = 0
		}
		g.Update(point(at, level, 0, 0), at)
	}
	if g.View().State != "fallback" {
		t.Fatal(g.View())
	}
	g.Tick(4060000)
	g.Update(point(10000, 4, 0, 0), 10000)
	g.Update(point(15000, 4, 0, 0), 15000)
	if g.View().Blocker() != "memory_pressure" {
		t.Fatal(g.View())
	}
	g.Configure(nil, 15000)
	if g.View() != nil || g.Deadline() != 0 {
		t.Fatal("disabled guard still active")
	}
}
