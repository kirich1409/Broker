package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"resourcebroker/internal/coordinator"
	"resourcebroker/internal/job"
	mb "resourcebroker/internal/memorybudget"
)

// Unlike the original #12 screening experiment, both jobs are submitted
// on readiness. Only the coordinator admits, queues and retries them.
const (
	margin    = 128 * mib
	ceiling   = 320 * mib
	threshold = 80 * mib
)

var branches = [4]string{"base", "host", "control", "limit"}

type branch struct {
	c       *coordinator.Coordinator
	current atomic.Pointer[stream]
}

func (b *branch) read(p mb.Probe) mb.Frame {
	if s := b.current.Load(); s != nil {
		return s.read(p)
	}
	return mb.Frame{}
}

func openBranch(parent, cfg, name string, reserve int64) *branch {
	dir, err := os.MkdirTemp(parent, "profile")
	check(err == nil && os.WriteFile(filepath.Join(dir, "broker.toml"), []byte(cfg), 0600) == nil, "profile")
	b := new(branch)
	switch name {
	case "host", "limit":
		c := mb.Config{Node: "mac", Reserve: reserve, Read: b.read}
		if name == "limit" {
			c.Limit = ceiling
		}
		b.c, err = coordinator.OpenExperimental(dir, c)
	default:
		b.c, err = coordinator.Open(dir)
	}
	check(err == nil, "coordinator")
	return b
}

type outcome struct {
	Role          string      `json:"role"`
	Ready         int64       `json:"ready"`
	Accepted      *int64      `json:"accepted"`
	Start         *int64      `json:"start"`
	Wait          *int64      `json:"wait_ms"`
	Loaded        *int64      `json:"loaded"`
	Done          *int64      `json:"done"`
	End           *int64      `json:"end"`
	State         string      `json:"state"`
	InitialReason string      `json:"initial_reason"`
	Reason        string      `json:"reason"`
	Verified      bool        `json:"verified"`
	Peak          *int64      `json:"peak"`
	Quality       string      `json:"quality"`
	Samples       int         `json:"samples"`
	Pressure      *int32      `json:"pressure_max"`
	Probes        int64       `json:"probes"`
	Prior         *commitment `json:"prior"`
}

type result struct {
	Phase   string    `json:"phase"`
	Branch  string    `json:"branch"`
	Trial   int       `json:"trial"`
	Error   string    `json:"error,omitempty"`
	Tasks   []outcome `json:"tasks"`
	Elapsed int64     `json:"elapsed"`
	Trace   []sample  `json:"trace"`
	CPU     *int64    `json:"cpu_us"`
	RSS     *int64    `json:"rss"`
	SwapIn  *uint64   `json:"swap_in"`
	SwapOut *uint64   `json:"swap_out"`
}

func offset(t, origin int64) *int64 { v := t - origin; return &v }

func (o *outcome) finish(j job.Job, root string, origin int64) {
	o.Accepted = offset(j.Accepted, origin)
	o.State = string(j.State)
	if j.Reason != nil {
		o.Reason = *j.Reason
	}
	if j.Finished != nil {
		o.End = offset(*j.Finished, origin)
	}
	if j.Started == nil {
		return
	}
	o.Start, o.Wait = offset(*j.Started, origin), j.WaitMS
	if m := j.GroupMemory; m != nil {
		o.Peak, o.Quality, o.Samples, o.Pressure = m.PeakFootprint, m.Quality, m.Samples, m.MaxPressure
	}
	if j.State != job.Succeeded || j.ExitCode == nil || *j.ExitCode != 0 || o.End == nil || o.Wait == nil {
		return
	}
	data, err := os.ReadFile(filepath.Join(root, "done"))
	var done int64
	_, loaded := footprint(root)
	if _, e := fmt.Sscan(string(data), &done); err != nil || e != nil || loaded <= 0 {
		return
	}
	o.Done, o.Loaded = offset(done, origin), offset(loaded, origin)
	buf, _ := hex.DecodeString(proof)
	o.Verified = len(j.Artifacts) == 1 && j.Artifacts[0].SHA256 == fmt.Sprintf("%x", sha256.Sum256(buf)) &&
		o.Ready <= *o.Accepted && *o.Accepted <= *o.Start && *o.Wait == *o.Start-*o.Accepted && *o.Start <= *o.Loaded && *o.Loaded < *o.Done && *o.Done <= *o.End
}

func (l *lab) compare(b *branch, name, phase string, trial int, skip bool, indices ...int) result {
	p := result{Branch: name, Phase: phase, Trial: trial}
	for i, slot := range indices {
		p.Tasks = append(p.Tasks, outcome{Role: []string{"A", "B"}[slot], Ready: int64(i) * 250, State: "skipped"})
	}
	if skip {
		p.Error = "previous_failure"
		return p
	}
	for _, root := range l.roots {
		for _, file := range []string{"loaded", "done", "proof"} {
			err := os.Remove(filepath.Join(root, file))
			check(err == nil || os.IsNotExist(err), "fixture reset")
		}
		check(marked(root, os.Getpid()), "unexpected worker files")
	}
	s := &stream{peak: [2]int64{l.median[0] + margin, l.median[1] + margin}}
	b.current.Store(s)
	defer b.current.Store(nil)
	before := readCounters()
	start := time.Now()
	stop := s.observe(l.roots, start, &p)
	for i, slot := range indices {
		o := &p.Tasks[i]
		time.Sleep(time.Until(start.Add(time.Duration(o.Ready) * time.Millisecond)))
		if s.unsafe.Load() {
			break
		}
		receipt, err := b.c.Submit(job.SubmitRequest{RequestID: job.ID("lab"), Root: l.roots[slot], CWD: ".", Workload: "build", Argv: []string{l.worker, "worker"}, Timeout: "10s", Artifacts: []string{"proof"}})
		if err != nil {
			p.Error = "submit"
			break
		}
		s.ids[slot].Store(&receipt.ID)
		o.InitialReason = receipt.Reason
	}
	for i, slot := range indices {
		id := s.ids[slot].Load()
		if id == nil {
			continue
		}
		for {
			j, err := b.c.Wait(context.Background(), *id, 250*time.Millisecond)
			if err != nil || time.Since(start) > 30*time.Second {
				p.Error = "wait"
				break
			}
			if j.Finished != nil && !j.CleanupPending {
				p.Tasks[i].finish(j, l.roots[slot], start.UnixMilli())
				if !p.Tasks[i].Verified {
					p.Error = "worker"
				}
				if p.Tasks[i].Pressure != nil && *p.Tasks[i].Pressure > 1 {
					s.unsafe.Store(true)
				}
				break
			}
			if j.State == job.Queued && s.unsafe.Load() {
				_, _ = b.c.Cancel(*id)
			}
			if j.Finished != nil {
				time.Sleep(time.Millisecond)
			}
		}
	}
	stop()
	for i, slot := range indices {
		p.Tasks[i].Probes = s.probes[slot].Load()
		p.Tasks[i].Prior = s.prior[slot].Load()
	}
	p.cost(before, readCounters())
	p.Elapsed = p.Trace[len(p.Trace)-1].T
	if s.unsafe.Load() {
		p.Error = "unsafe_or_unknown_host"
	}
	return p
}

func rotation(series, round int) [4]string {
	var order [4]string
	// A balanced Latin square. Across four series each branch occurs
	// once in each position and once after each of the other branches.
	for i, shift := range [...]int{0, 1, 3, 2} {
		order[i] = branches[(series-1+round+shift)%len(order)]
	}
	return order
}

func (l *lab) acceptance(dir, cfg string, series int, pilot bool, emit func(any)) bool {
	seconds, trials := 30, 10
	if pilot {
		seconds, trials = 3, 1
	}
	background := calibrate(seconds)
	emit(map[string]any{"phase": "protocol", "pilot": pilot, "series": series, "trials": trials, "calibration": background, "limit": ceiling, "threshold": threshold, "margin": margin})
	ok := true
	train := openBranch(dir, cfg, "train", 0)
	for i := range l.roots {
		var peaks []int64
		for trial := 1; trial <= 4; trial++ {
			p := l.compare(train, "train", "train", trial, !ok, i)
			emit(p)
			ok = ok && p.Error == ""
			o := p.Tasks[0]
			if o.Verified && o.Quality == "sampled" && o.Samples >= 2 && o.Peak != nil && *o.Peak > 0 {
				peaks = append(peaks, *o.Peak)
			}
		}
		if len(peaks) >= 3 {
			l.median[i] = median(peaks)
		}
	}
	train.c.Close()
	var model [2]*int64
	for i, v := range l.median {
		if v > 0 && v <= 128*mib {
			model[i] = &v
		} else {
			ok = false
		}
	}
	emit(map[string]any{"phase": "model", "median": model})
	group := map[string]*branch{}
	if ok {
		for _, name := range branches {
			b := openBranch(dir, cfg, name, background.Reserve)
			defer b.c.Close()
			group[name] = b
		}
	}
	for trial := 0; trial <= trials; trial++ {
		phase := "test"
		if trial == 0 {
			phase = "warm"
		}
		for _, name := range rotation(series, trial) {
			p := l.compare(group[name], name, phase, trial, !ok, 0, 1)
			emit(p)
			ok = ok && p.Error == ""
		}
	}
	return ok
}
