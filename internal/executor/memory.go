package executor

import (
	"math"
	"sync/atomic"
	"time"

	"resourcebroker/internal/host"
	"resourcebroker/internal/job"
)

const (
	memoryInterval = 250 * time.Millisecond
	maxRound       = 50 * time.Millisecond
)

type member struct {
	job.ProcessIdentity
	parent int
}

type memoryRound struct {
	bytes, unattributed int64
	processes, excluded int
}

// Only count members whose current ancestry leads back to the recorded
// leader. A reparented worker or a child in a separate group may be shared.
func belongsTo(leader job.ProcessIdentity, members map[int]member, m member) bool {
	for range len(members) {
		if m.PGID != leader.PGID {
			return false
		}
		if m.PID == leader.PID {
			return m.ProcessIdentity == leader
		}
		parent, ok := members[m.parent]
		if !ok || parent.StartUS > m.StartUS {
			return false
		}
		m = parent
	}
	return false
}

// The discovery and verification passes bracket all footprint reads. Reject
// the whole round on PID reuse, reparenting, or any missing measurement.
func readRound(leader job.ProcessIdentity, members map[int]member, read func(int) int64, verify func(int) (member, error)) (memoryRound, bool) {
	var r memoryRound
	if leader.PID <= 1 || leader.PGID != leader.PID || leader.StartUS <= 0 || members[leader.PID].ProcessIdentity != leader {
		return r, false
	}
	for pid, m := range members {
		b := read(pid)
		if b <= 0 || m.PID != pid || m.StartUS < leader.StartUS || b > math.MaxInt64-r.bytes-r.unattributed {
			return memoryRound{}, false
		}
		if belongsTo(leader, members, m) {
			r.bytes += b
			r.processes++
		} else {
			r.unattributed += b
			r.excluded++
		}
	}
	for pid, m := range members {
		if current, err := verify(pid); err != nil || current != m {
			return memoryRound{}, false
		}
	}
	return r, true
}

func (r memoryRound) record(s *job.GroupMemory, start, end time.Time) {
	// Check wall time as well, since the monotonic clock can stop during sleep.
	ms := start.UnixMilli()
	if elapsed := end.UnixMilli() - ms; elapsed < 0 || elapsed > maxRound.Milliseconds() || end.Sub(start) > maxRound {
		return
	}
	s.Samples++
	if s.PeakFootprint == nil || r.bytes > *s.PeakFootprint {
		s.PeakFootprint, s.PeakAt, s.Processes = &r.bytes, &ms, r.processes
	}
	if r.excluded > 0 && (s.Unattributed == nil || r.unattributed > *s.Unattributed) {
		s.Unattributed, s.Excluded = &r.unattributed, r.excluded
	}
}

func summarizeMemory(s job.GroupMemory, elapsed time.Duration) *job.GroupMemory {
	s.Missed = max(0, int(elapsed/memoryInterval)-s.Samples)
	s.Shared = "unknown"
	if s.Excluded > 0 {
		s.Shared = "ambiguous"
	}
	switch {
	case s.Samples == 0:
		s.Quality = "unavailable"
	case s.Missed > 0 || s.Excluded > 0:
		s.Quality = "partial"
	default:
		s.Quality = "sampled"
	}
	return &s
}

// Each invocation belongs to one recorded job. Publish immutable summaries
// so command completion never waits for a libproc call or a pending tick.
func monitorMemory(leader job.ProcessIdentity) func() *job.GroupMemory {
	start := time.Now()
	ticker := time.NewTicker(memoryInterval)
	done := make(chan struct{})
	var latest atomic.Pointer[job.GroupMemory]
	go func() {
		var s job.GroupMemory
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				at := time.Now()
				members, ok := candidates(leader)
				if !ok {
					continue
				}
				if r, ok := readRound(leader, members, footprint, inspectMember); ok {
					r.record(&s, at, time.Now())
					if level := host.Pressure(); level != nil && (s.MaxPressure == nil || *level > *s.MaxPressure) {
						s.MaxPressure = level
					}
					snapshot := s
					latest.Store(&snapshot)
				}
			}
		}
	}()
	return func() *job.GroupMemory {
		ticker.Stop()
		close(done)
		var s job.GroupMemory
		if snapshot := latest.Load(); snapshot != nil {
			s = *snapshot
		}
		elapsed := max(time.Since(start), time.Duration(time.Now().UnixMilli()-start.UnixMilli())*time.Millisecond)
		return summarizeMemory(s, elapsed)
	}
}
