package host

import (
	"testing"
	"time"
)

func TestSamples(t *testing.T) {
	now := time.Now()
	var level int32 = 1
	var used, zero uint64 = 100, 0
	a := reading{now, &ticks{10, 10}, &level, &used, &zero}
	b := reading{now.Add(Interval), &ticks{11, 13}, &level, &zero, &zero}
	first := summarize(reading{}, a)
	if first.Quality != "partial" || first.Window != 0 || first.CPU != nil || first.Delta != nil {
		t.Fatal(first)
	}
	s := summarize(a, b)
	if s.Quality != "complete" || s.At != b.at.UnixMilli() || s.Window != 5000 || *s.CPU != 25 || *s.Delta != -100 || *s.Available != 0 {
		t.Fatal(s)
	}
	for _, bad := range []reading{{at: now}, {at: now.Add(-time.Minute), cpu: a.cpu, swap: a.swap}, b} {
		s = summarize(bad, b)
		if s.Quality != "partial" || s.CPU != nil || s.Delta != nil {
			t.Fatal(s)
		}
	}
	b.cpu = &ticks{0, 99}
	b.pressure = nil
	s = summarize(a, b)
	if s.CPU != nil || s.Pressure != nil || s.Delta == nil || s.Quality != "partial" {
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

func TestVolume(t *testing.T) {
	dir := t.TempDir()
	if read(dir).disk == nil || read(dir+"/missing").disk != nil {
		t.Fatal("expected data only for an existing directory")
	}
}
