package main

/*
#include <mach/mach.h>
static int pages(uint64_t *in, uint64_t *out, uint64_t *bytes) {
 vm_statistics64_data_t vm;
 mach_msg_type_number_t count = HOST_VM_INFO64_COUNT;
 host_t h = mach_host_self();
 kern_return_t result = host_statistics64(h, HOST_VM_INFO64, (host_info64_t)&vm, &count);
 mach_port_deallocate(mach_task_self(), h);
 if (result != KERN_SUCCESS || count < HOST_VM_INFO64_COUNT) return -1;
 *in = vm.swapins;
 *out = vm.swapouts;
 *bytes = vm_page_size;
 return 0;
}
*/
import "C"

import (
	"math"
	"sync/atomic"
	"syscall"
	"time"

	"resourcebroker/internal/executor"
	"resourcebroker/internal/host"
	mb "resourcebroker/internal/memorybudget"
)

type counters struct {
	in, out, page uint64
	cpu           int64
}

func readCounters() counters {
	var in, out, size C.uint64_t
	var usage syscall.Rusage
	c := counters{cpu: -1}
	if syscall.Getrusage(syscall.RUSAGE_SELF, &usage) == nil {
		c.cpu = (usage.Utime.Nano() + usage.Stime.Nano()) / 1000
	}
	if C.pages(&in, &out, &size) == 0 {
		c.in, c.out, c.page = uint64(in), uint64(out), uint64(size)
	}
	return c
}

func delta(start, end, page uint64) *uint64 {
	if end < start || page == 0 || end-start > math.MaxUint64/page {
		return nil
	}
	v := (end - start) * page
	return &v
}

func (p *result) cost(a, b counters) {
	if a.cpu >= 0 && b.cpu >= a.cpu {
		d := b.cpu - a.cpu
		p.CPU = &d
	}
	if a.page == b.page {
		p.SwapIn = delta(a.in, b.in, a.page)
		p.SwapOut = delta(a.out, b.out, a.page)
	}
}

// Each immutable frame describes a single short round. Never serialize
// absolute time, free pages, process identifiers or the source job IDs.
type sample struct {
	T        int64     `json:"t"`
	Pressure *int32    `json:"p"`
	Measured [2]*int64 `json:"m"`
	at       int64
	free     *int64
}

type stream struct {
	peak   [2]int64
	latest atomic.Pointer[sample]
	ids    [2]atomic.Pointer[string]
	probes [2]atomic.Int64
	prior  [2]atomic.Pointer[commitment]
	unsafe atomic.Bool
}

// A probe can see at most the other command in this isolated profile.
// Record its first observed commitment, never its job ID or host H.
type commitment struct {
	T    int64  `json:"t"`
	Peak int64  `json:"reserved"`
	M    *int64 `json:"measured"`
}

// Submit runs synchronously. Until it returns the first unknown id is A,
// and the next distinct one is B. Retries are bound by their original id.
// This callback performs no I/O and never enters the coordinator.
func (s *stream) read(p mb.Probe) mb.Frame {
	r := s.latest.Load()
	if r == nil || s.unsafe.Load() {
		return mb.Frame{}
	}
	f := mb.Frame{Snapshot: mb.Snapshot{At: r.at, Free: r.free, Measured: make(map[mb.Key]mb.Reading)}}
	if r.Pressure != nil {
		f.Pressure = *r.Pressure
	}
	idx := 0
	if first := s.ids[0].Load(); first != nil && p.ID != *first {
		idx = 1
	}
	if current := s.ids[idx].Load(); current != nil && p.ID != *current {
		return mb.Frame{}
	}
	s.probes[idx].Add(1)
	f.CommandPeak = &s.peak[idx]
	for _, active := range p.Active {
		for i := range s.ids {
			if id := s.ids[i].Load(); id != nil && *id == active.Run && active.Kind == "group" {
				f.Measured[active.Key] = mb.Reading{At: r.at, Bytes: r.Measured[i]}
				s.prior[idx].CompareAndSwap(nil, &commitment{r.T, active.Peak, r.Measured[i]})
			}
		}
	}
	return f
}

// Capture outside the scheduler. Read all active footprints before H.
// Unsafe host conditions stop further submissions in every branch.
func (s *stream) capture(roots [2]string, origin time.Time, p *result) {
	start := time.Now()
	r := sample{}
	for i, root := range roots {
		r.Measured[i], _ = footprint(root)
	}
	r.free = host.FreeBytes()
	r.Pressure = host.Pressure()
	now := time.Now()
	r.at = now.UnixMilli()
	r.T = now.Sub(origin).Milliseconds()
	if now.Sub(start) > 100*time.Millisecond || r.at-origin.UnixMilli()-r.T > 5 || r.at-origin.UnixMilli()-r.T < -5 {
		r = sample{T: r.T}
	}
	if r.Pressure == nil || *r.Pressure != 1 || r.free == nil {
		s.unsafe.Store(true)
	}
	s.latest.Store(&r)
	p.Trace = append(p.Trace, r)
	if rss := executor.CurrentRSS(); rss > 0 && (p.RSS == nil || rss > *p.RSS) {
		p.RSS = &rss
	}
}

func (s *stream) observe(roots [2]string, origin time.Time, p *result) func() {
	s.capture(roots, origin, p)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		timer := time.NewTicker(50 * time.Millisecond)
		defer timer.Stop()
		for {
			select {
			case <-stop:
				s.capture(roots, origin, p)
				return
			case <-timer.C:
				s.capture(roots, origin, p)
			}
		}
	}()
	return func() { close(stop); <-done }
}
