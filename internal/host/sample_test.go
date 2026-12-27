package host

import (
	"testing"
	"time"
)

func TestSamples(t *testing.T) {
	now := time.Now()
	var level int32 = 1
	var used, zero uint64 = 100, 0
	a := reading{now, &level, &used}
	b := reading{now.Add(Interval), &level, &zero}
	first := summarize(reading{}, a)
	if first.Quality != "partial" || first.Window != 0 || first.Delta != nil {
		t.Fatal(first)
	}
	s := summarize(a, b)
	if s.Quality != "complete" || s.At != b.at.UnixMilli() || s.Window != 5000 || *s.Delta != -100 || *s.Swap != 0 {
		t.Fatal(s)
	}
	for _, bad := range []reading{{at: now}, {at: now.Add(-time.Minute), swap: a.swap}, b} {
		s = summarize(bad, b)
		if s.Quality != "partial" || s.Delta != nil {
			t.Fatal(s)
		}
	}
	b.pressure = nil
	s = summarize(a, b)
	if s.Pressure != nil || s.Delta == nil || s.Quality != "partial" {
		t.Fatal(s)
	}
}

func TestUnavailableDoesNotBlockShutdown(t *testing.T) {
	done := make(chan struct{})
	published := false
	observe(done, func() reading { return reading{at: time.Now()} }, func(s *Sample) {
		if s.Quality != "unavailable" || s.At == 0 {
			t.Fatal(s)
		}
		published = true
		close(done)
	})
	if !published {
		t.Fatal("missing initial sample")
	}
}

func TestMissingSwap(t *testing.T) {
	now := time.Now()
	var level int32 = 1
	var used uint64 = 100
	a := reading{now, &level, &used}
	b := reading{now.Add(Interval), &level, nil}
	s := summarize(a, b)
	if s.Quality != "partial" || s.Swap != nil || s.Delta != nil || s.Pressure == nil {
		t.Fatal(s)
	}
}
