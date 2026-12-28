package memorybudget

import (
	"fmt"
	"testing"
)

func TestPressureCadence(t *testing.T) {
	for _, delta := range []int64{0, 4999, 5000, 5001, 10000, 10001} {
		var l latch
		l.observe(1, 2, true)
		l.observe(1+delta, 2, true)
		if l.paused != (delta >= 5000 && delta <= 10000) {
			t.Fatalf("delta %d: %+v", delta, l)
		}
	}
	var l latch
	l.observe(1, 1, true)
	l.observe(1, 4, true) // conflicting duplicate must still stop new starts
	if !l.paused {
		t.Fatal(l)
	}
	for _, at := range []int64{5010, 5010, 10011} {
		l.observe(at, 1, true)
	}
	l.observe(15011, 1, false) // insufficient room for prior commitments
	l.observe(20011, 1, true)
	l.gap()
	for _, at := range []int64{25011, 30015, 30015, 35014} {
		l.observe(at, 1, true)
		if !l.paused {
			t.Fatal(l)
		}
	}
	l.observe(35016, 1, true)
	if l.paused {
		t.Fatal(l)
	}
}

func TestPressureWhileBlocked(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		g := New("mac", 0, 0)
		s := host(1, 20)
		s.Pressure = 4
		s.Blocked = blocked
		g.Try(1, s, "a", []Need{{Key: group}})
		expect(t, g.Try(2, host(2, 20), "remote", []Need{{Key: remote}}), "start", "external")
		for i, at := range []int64{1000, 5100, 5100} {
			expect(t, g.Try(at, host(at, 20), fmt.Sprint(i), []Need{need(group, 1)}), "wait", "pressure")
		}
		expect(t, g.Try(10101, host(10101, 20), "ok", []Need{need(group, 1)}), "start", "fits")
	}
}

func TestCoherence(t *testing.T) {
	g := New("mac", 0, 0)
	expect(t, g.Try(2, host(1, 20), "a", []Need{need(group, 10)}), "start", "fits")
	for i, pair := range [][2]int64{{1, 1}, {3, 5}, {6, 5}, {4, 4}} {
		s := host(pair[0], 20)
		s.Measured[group] = Reading{pair[1], value(10)}
		d := g.Try(7, s, fmt.Sprint(i), []Need{need(other, 15)})
		if d.State != "wait" || d.Growth != nil {
			t.Fatal(i, d)
		}
	}
	for i := range 50 {
		d := g.Try(7, host(7, 20), fmt.Sprint(i+10), []Need{{Key: other}, need(group, 1)})
		expect(t, d, "rejected", "lifetime_conflict")
	}
	s := host(8, 10)
	s.Measured[group] = Reading{8, value(10)}
	expect(t, g.Try(8, s, "b", []Need{need(other, 15)}), "wait", "low_headroom")
	expect(t, g.Try(8+TimeoutMS, host(8+TimeoutMS, 99), "b", []Need{need(other, 15)}), "unavailable", "low_headroom")
}
