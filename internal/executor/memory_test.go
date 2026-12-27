package executor

import (
	"testing"
	"time"

	"resourcebroker/internal/job"
)

func TestCommandGroupMemory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	r := Run(dir, "job_group", job.SubmitRequest{
		CWD: dir, Argv: []string{"/bin/sh", "-c", "/bin/sleep 1 & /bin/sleep 1 & wait"},
	}, func(job.ProcessIdentity) error { return nil })
	s := r.Outcome.GroupMemory
	if r.State != job.Succeeded || r.Outcome.PeakRSS == nil || s == nil || s.PeakFootprint == nil ||
		*s.PeakFootprint <= 0 || s.PeakAt == nil || s.Processes != 3 || s.Samples == 0 || s.Shared != "unknown" {
		t.Fatalf("unexpected result %+v, group %+v", r, s)
	}
}

func TestMemoryOutsideCommandGroup(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	r := Run(dir, "job_detached", job.SubmitRequest{
		CWD: dir, Argv: []string{"/usr/bin/python3", "-c",
			"import subprocess; subprocess.run(['/bin/sleep', '1'], start_new_session=True, check=True)"},
	}, func(job.ProcessIdentity) error { return nil })
	s := r.Outcome.GroupMemory
	if r.State != job.Succeeded || s == nil || s.Quality != "partial" || s.Shared != "ambiguous" ||
		s.Processes != 1 || s.Excluded != 1 || s.Unattributed == nil || *s.Unattributed <= 0 {
		t.Fatalf("unexpected result %+v, group %+v", r, s)
	}
}

func TestMissingGroupMemory(t *testing.T) {
	s := summarizeMemory(job.GroupMemory{}, 2*time.Second)
	if s.Quality != "unavailable" || s.Missed != 8 || s.PeakFootprint != nil || s.PeakAt != nil || s.Unattributed != nil {
		t.Fatal(s)
	}
}

func TestGroupPeakUsesOneRound(t *testing.T) {
	leader := job.ProcessIdentity{PID: 20, PGID: 20, StartUS: 100}
	members := map[int]member{
		20: {leader, 10},
		21: {job.ProcessIdentity{PID: 21, PGID: 20, StartUS: 105}, 20},
		22: {job.ProcessIdentity{PID: 22, PGID: 20, StartUS: 110}, 21},
	}
	var s job.GroupMemory
	at := time.Now()
	add := func(usage map[int]int64, duration time.Duration) {
		t.Helper()
		r, ok := readRound(leader, members, func(pid int) int64 { return usage[pid] },
			func(pid int) (member, error) { return members[pid], nil })
		if !ok {
			t.Fatal("round rejected")
		}
		r.record(&s, at, at.Add(duration))
		at = at.Add(memoryInterval)
	}
	first := at.UnixMilli()
	add(map[int]int64{20: 100, 21: 10, 22: 30}, time.Millisecond)
	add(map[int]int64{20: 20, 21: 80, 22: 10}, time.Millisecond)
	if s.PeakFootprint == nil || *s.PeakFootprint != 140 || *s.PeakAt != first || s.Processes != 3 ||
		summarizeMemory(s, 2*memoryInterval).Quality != "sampled" {
		t.Fatal(s)
	}
	add(map[int]int64{20: 500, 21: 500, 22: 500}, maxRound+time.Millisecond)
	if got := summarizeMemory(s, 3*memoryInterval); got.Quality != "partial" || got.Samples != 2 || got.Missed != 1 || *got.PeakFootprint != 140 {
		t.Fatal(got)
	}
	// The parent PID was reused by a younger process. Its old child's
	// ancestry is no longer provable. A new process group is also separate.
	members[21] = member{job.ProcessIdentity{PID: 21, PGID: 20, StartUS: 111}, 20}
	members[23] = member{job.ProcessIdentity{PID: 23, PGID: 23, StartUS: 115}, 20}
	add(map[int]int64{20: 50, 21: 20, 22: 300, 23: 200}, time.Millisecond)
	got := summarizeMemory(s, 4*memoryInterval)
	if got.Shared != "ambiguous" || got.Excluded != 2 || got.Unattributed == nil || *got.Unattributed != 500 ||
		*got.PeakFootprint != 140 || got.Samples != 3 || got.Quality != "partial" {
		t.Fatal(got)
	}
}

func TestRejectInvalidRound(t *testing.T) {
	leader := job.ProcessIdentity{PID: 20, PGID: 20, StartUS: 100}
	child := job.ProcessIdentity{PID: 21, PGID: 20, StartUS: 105}
	members := map[int]member{20: {leader, 10}, 21: {child, 20}}
	read := func(int) int64 { return 100 }
	verify := func(pid int) (member, error) { return members[pid], nil }
	stale := leader
	stale.StartUS--
	if _, ok := readRound(stale, members, read, verify); ok {
		t.Fatal("reused leader accepted")
	}
	if _, ok := readRound(leader, members, func(pid int) int64 {
		if pid == child.PID {
			return -1
		}
		return 100
	}, verify); ok {
		t.Fatal("missing footprint accepted")
	}
	for pid := range members {
		if _, ok := readRound(leader, members, read, func(id int) (member, error) {
			m := members[id]
			if id == pid {
				m.StartUS++
			}
			return m, nil
		}); ok {
			t.Fatal("PID reused during measurement", pid)
		}
	}
}
