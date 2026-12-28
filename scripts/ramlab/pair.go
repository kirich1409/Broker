package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"resourcebroker/internal/coordinator"
	"resourcebroker/internal/host"
	"resourcebroker/internal/job"
	mb "resourcebroker/internal/memorybudget"
)

type lab struct {
	c       *coordinator.Coordinator
	worker  string
	roots   [2]string
	reserve int64
	median  [2]int64
}

type mode struct {
	Name   string `json:"mode"`
	Margin int64  `json:"margin"`
	Limit  int64  `json:"limit"`
}

var modes = []mode{
	{"concurrency", 0, 0}, {"host", 128 * mib, 0},
	{"limit64", 64 * mib, 320 * mib}, {"limit128", 128 * mib, 320 * mib}, {"limit160", 160 * mib, 320 * mib},
}

type point struct {
	mb.Decision
	At       int64  `json:"at"`
	Measured *int64 `json:"m"`
	Pressure int32  `json:"pressure"`
}

type task struct {
	key         mb.Key
	id          string
	root        string
	Ready       int64          `json:"ready"`
	First       *point         `json:"first"`
	Last        *point         `json:"last"`
	Reasons     map[string]int `json:"waits,omitempty"`
	Start       *int64         `json:"start"`
	Loaded      int64          `json:"loaded,omitempty"`
	Done        int64          `json:"done,omitempty"`
	End         int64          `json:"end,omitempty"`
	Peak        *int64         `json:"peak"`
	Quality     string         `json:"quality,omitempty"`
	Samples     int            `json:"samples,omitempty"`
	MaxPressure *int32         `json:"pressure_max"`
}

type pair struct {
	mode
	Trial           int     `json:"trial"`
	Tasks           []*task `json:"tasks"`
	Duration        int64   `json:"elapsed"`
	Overlap         *int64  `json:"overlap"`
	PressureMS      int64   `json:"pressure_ms"`
	UnknownMS       int64   `json:"unknown_ms"`
	PressureMax     int32   `json:"pressure_max"`
	PressureSamples int     `json:"pressure_samples"`
	Swap            *int64  `json:"swap_delta"`
}

func (l *lab) submit(t *task) {
	r, err := l.c.Submit(job.SubmitRequest{RequestID: job.ID("lab"), Root: t.root, CWD: ".", Workload: "build", Argv: []string{l.worker, "worker"}, Timeout: "10s", Artifacts: []string{"proof"}})
	check(err == nil && r.State == job.Starting, "unexpected admission")
	t.id = r.ID
}

func (l *lab) complete(t *task, origin int64) bool {
	j, err := l.c.Status(t.id)
	check(err == nil, "status")
	if j.Finished == nil || j.CleanupPending {
		return false
	}
	j, err = l.c.Wait(context.Background(), t.id, time.Second)
	b, _ := hex.DecodeString(proof)
	check(err == nil && j.State == job.Succeeded && j.ExitCode != nil && *j.ExitCode == 0 && j.Started != nil &&
		len(j.Artifacts) == 1 && j.Artifacts[0].SHA256 == fmt.Sprintf("%x", sha256.Sum256(b)), "worker or proof")
	_, loaded := footprint(t.root)
	data, err := os.ReadFile(filepath.Join(t.root, "done"))
	_, parse := fmt.Sscan(string(data), &t.Done)
	start := *j.Started - origin
	t.Start, t.End = &start, *j.Finished-origin
	t.Loaded, t.Done = loaded-origin, t.Done-origin
	check(err == nil && parse == nil && start >= t.Ready && start <= t.Loaded && t.Loaded < t.Done && t.Done <= t.End, "timing")
	if m := j.GroupMemory; m != nil {
		t.Quality, t.Peak, t.Samples, t.MaxPressure = m.Quality, m.PeakFootprint, m.Samples, m.MaxPressure
	}
	return true
}

func (p *pair) account(prev int32, ms int64) {
	switch {
	case ms > 250 || (prev != 1 && prev != 2 && prev != 4):
		p.UnknownMS += ms
	case prev > 1:
		p.PressureMS += ms
	}
}

func observe(tasks []*task) mb.Snapshot {
	s := mb.Snapshot{Measured: map[mb.Key]mb.Reading{}}
	start := time.Now()
	for _, t := range tasks {
		if t.id != "" && t.End == 0 {
			m, _ := footprint(t.root)
			s.Measured[t.key] = mb.Reading{Bytes: m}
		}
	}
	s.Free = host.FreeBytes()
	if level := host.Pressure(); level != nil {
		s.Pressure = *level
	}
	s.At = time.Now().UnixMilli()
	if time.Since(start) > 100*time.Millisecond {
		s.At = 0
	}
	for k, r := range s.Measured {
		r.At = s.At
		s.Measured[k] = r
	}
	return s
}

func (l *lab) run(m mode, trial int, indices ...int) pair {
	p := pair{mode: m, Trial: trial}
	g := mb.New("mac", l.reserve, m.Limit)
	for i, index := range indices {
		root := l.roots[index]
		for _, name := range []string{"loaded", "done", "proof"} {
			err := os.Remove(filepath.Join(root, name))
			check(err == nil || os.IsNotExist(err), "fixture reset")
		}
		k := mb.Key{Node: "mac", Kind: "group", Run: fmt.Sprint(index)}
		p.Tasks = append(p.Tasks, &task{key: k, root: root, Ready: int64(i) * 250, Reasons: map[string]int{}})
	}
	initial := swap()
	start := time.Now()
	var prev int32
	var last int64
	for pending := len(p.Tasks); pending > 0; {
		for _, t := range p.Tasks {
			if t.id != "" && t.End == 0 && l.complete(t, start.UnixMilli()) {
				g.Stopped(t.key)
				pending--
			}
		}
		s := observe(p.Tasks)
		at := time.Now()
		p.Duration = at.Sub(start).Milliseconds()
		check(p.Duration < 30000, "pair timeout")
		p.account(prev, p.Duration-last)
		prev, last = s.Pressure, p.Duration
		p.PressureMax = max(p.PressureMax, prev)
		p.PressureSamples++
		for i, t := range p.Tasks {
			if t.id != "" || t.Last != nil && t.Last.State != "wait" || p.Duration < t.Ready {
				continue
			}
			pnt := &point{At: p.Duration, Pressure: s.Pressure}
			for _, r := range s.Measured {
				pnt.Measured = r.Bytes
			}
			if m.Margin == 0 {
				pnt.State, pnt.Reason = "start", "concurrency"
			} else {
				peak := l.median[indices[i]] + m.Margin
				pnt.Decision = g.Try(at.UnixMilli(), s, t.key.Run, []mb.Need{{Key: t.key, Peak: &peak}})
			}
			if t.First == nil {
				t.First = pnt
			}
			t.Last = pnt
			switch pnt.State {
			case "wait":
				t.Reasons[pnt.Reason]++
			case "start":
				l.submit(t)
			default:
				pending--
			}
		}
		if pending > 0 {
			time.Sleep(50 * time.Millisecond)
		}
	}
	if final := swap(); initial != nil && final != nil {
		diff := *final - *initial
		p.Swap = &diff
	}
	if len(p.Tasks) == 2 {
		a, b := p.Tasks[0], p.Tasks[1]
		if a.Start != nil && b.Start != nil {
			ms := max(0, min(a.Done, b.Done)-max(a.Loaded, b.Loaded))
			p.Overlap = &ms
		}
	}
	return p
}
