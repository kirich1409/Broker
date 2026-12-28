package main

import (
	"encoding/json"
	"math"
	"strings"
	"sync"
	"testing"

	mb "resourcebroker/internal/memorybudget"
)

func TestBalancedSeries(t *testing.T) {
	for trial := 0; trial <= 10; trial++ {
		var positions [4]map[string]bool
		pairs := map[[2]string]bool{}
		for i := range positions {
			positions[i] = map[string]bool{}
		}
		for series := 1; series <= 4; series++ {
			order := rotation(series, trial)
			for i, b := range order {
				positions[i][b] = true
				if i > 0 {
					if b == order[i-1] {
						t.Fatal(order)
					}
					pairs[[2]string{order[i-1], b}] = true
				}
			}
		}
		for _, p := range positions {
			if len(p) != 4 {
				t.Fatal(p)
			}
		}
		if len(pairs) != 12 {
			t.Fatal(pairs)
		}
	}
}

func TestAdmissionStream(t *testing.T) {
	s := &stream{peak: [2]int64{180 * mib, 181 * mib}}
	a, b := "job_privateA", "job_privateB"
	node := "mac"
	at := int64(10000)
	pressure := int32(1)
	free, measured := int64(999999999), int64(52*mib)
	sampleA := sample{T: 220, at: at, free: &free, Pressure: &pressure, Measured: [2]*int64{&measured, nil}}
	s.latest.Store(&sampleA)
	if f := s.read(mb.Probe{ID: a}); *f.CommandPeak != s.peak[0] {
		t.Fatal(f)
	}
	s.ids[0].Store(&a)
	active := mb.Consumer{Key: mb.Key{Node: node, Kind: "group", Run: a}, Peak: s.peak[0], Started: at - 200}
	p := mb.Probe{ID: b, Active: []mb.Consumer{active}}
	checkDecision := func(config mb.Config, now int64, state, reason string) {
		t.Helper()
		f := s.read(p)
		if f.CommandPeak == nil || *f.CommandPeak != s.peak[1] || f.At != f.Measured[active.Key].At {
			t.Fatal(f)
		}
		got := mb.Evaluate(config, p, f, mb.Checkpoint{}, now)
		if got.State != state || reason != "" && got.Reason != reason {
			t.Fatal(got.Decision)
		}
	}
	c := mb.Config{Node: node, Limit: ceiling}
	checkDecision(c, at, "wait", "low_headroom")
	s.ids[1].Store(&b)
	checkDecision(mb.Config{Node: node}, at, "start", "")
	checkDecision(c, at+mb.FreshMS+1, "wait", "host_unknown")
	s.latest.Store(&sample{T: 250, at: at + 30, free: &free, Pressure: &pressure})
	checkDecision(c, at+30, "wait", "usage_unknown")
	if f := s.read(mb.Probe{ID: a}); *f.CommandPeak != s.peak[0] {
		t.Fatal("A retry used B estimate")
	}
	data, err := json.Marshal([]any{sampleA, s.prior[1].Load()})
	if err != nil || strings.Contains(string(data), "private") || strings.Contains(string(data), "999999999") || s.prior[1].Load().Peak != s.peak[0] {
		t.Fatal(string(data), err)
	}
	// All values in a read are from a single publication.
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 100 {
			s.latest.Store(&sampleA)
			s.latest.Store(&sample{at: at + 5, free: &measured, Pressure: &pressure})
		}
	})
	for range 100 {
		f := s.read(p)
		if f.At == at+5 && (f.Measured[active.Key].Bytes != nil || *f.Free != measured) {
			t.Fatal("mixed samples")
		}
	}
	wg.Wait()
}

func TestTrafficAndCost(t *testing.T) {
	r := result{}
	r.cost(counters{in: 4, out: 2, page: 4096, cpu: 1}, counters{in: 3, out: 5, page: 4096, cpu: 8})
	if r.SwapIn != nil || *r.SwapOut != 12288 || *r.CPU != 7 {
		t.Fatal(r)
	}
	r = result{}
	r.cost(counters{page: 4096}, counters{page: 16384, cpu: -1})
	if r.SwapIn != nil || r.SwapOut != nil || r.CPU != nil || delta(0, math.MaxUint64, 4096) != nil {
		t.Fatal(r)
	}
}

func TestColdPolicies(t *testing.T) {
	// An unknown peak never implicitly authorizes a trial run in #31.
	node := "mac"
	p := mb.Probe{ID: "first"}
	c := mb.Config{Node: node, Limit: 128 * mib}
	f := mb.Frame{Snapshot: mb.Snapshot{At: 10000, Pressure: 1}}
	for _, tc := range []struct {
		peak          int64
		state, reason string
	}{
		{0, "wait", "forecast_unknown"}, {306 * mib, "rejected", "too_large"}, {64 * mib, "start", ""},
	} {
		if tc.peak > 0 {
			f.CommandPeak = &tc.peak
		}
		u := mb.Evaluate(c, p, f, mb.Checkpoint{}, 10000)
		if u.State != tc.state || tc.reason != "" && u.Reason != tc.reason || (u.State == "start") != (len(u.Reserve) == 1) {
			t.Fatal(u.Decision)
		}
	}
}
