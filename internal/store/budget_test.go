package store

import (
	"testing"
	"time"

	"resourcebroker/internal/job"
	"resourcebroker/internal/leases"
	mb "resourcebroker/internal/memorybudget"
	"resourcebroker/internal/scheduler"
)

// Advance the profile's clock between evaluation and the last pre-commit
// check. No real sleeps or global clock override.
func admissionClock(s *Store, at, elapsed int64) {
	now := time.UnixMilli(at)
	s.budget.now = func() time.Time {
		reading := now
		now = time.UnixMilli(at + elapsed)
		return reading
	}
}

func TestRAMCommandCommitBoundary(t *testing.T) {
	dir := t.TempDir()
	const at = 10000
	old := mb.Key{Node: "mac", Kind: "instance", Run: "old"}
	live := mb.Key{Node: "mac", Kind: "instance", Run: "live"}
	peak, free, used := int64(4), int64(10), int64(2)
	config := mb.Config{Node: "mac", Read: func(mb.Probe) mb.Frame {
		return mb.Frame{
			Snapshot:    mb.Snapshot{At: at, Free: &free, Pressure: 1, Measured: map[mb.Key]mb.Reading{live: {At: at, Bytes: &used}}},
			CommandPeak: &peak, Instances: map[mb.Key]mb.Instance{old: {Stopped: true}, live: {Peak: &peak}},
		}
	}}
	s, err := OpenExperimental(dir, config)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if s != nil {
			s.Close()
		}
	}()
	req := job.SubmitRequest{RequestID: "req", Workload: "build", Root: dir, CWD: dir, Argv: []string{"/usr/bin/true"}}
	r, err := s.Enqueue(req, make([]byte, 32), scheduler.Claim{Pool: "build", Root: "exclusive"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	pin := leases.Record{Status: leases.Status{ID: "lease", State: "granted"}, Request: leases.Request{RequestID: "acquire"}}
	if err = s.SaveLease(pin); err != nil {
		t.Fatal(err)
	}
	pin.InUse, pin.Jobs = true, []string{r.ID}
	check := func(db *Store, observed, admitted bool) {
		t.Helper()
		j, err := db.Status(r.ID)
		if err != nil || admitted && j.State != job.Starting || !admitted && j.State != job.Queued {
			t.Fatal(j, err)
		}
		l, err := db.LeaseByID(pin.ID)
		if err != nil || l.InUse != admitted || admitted && (len(l.Jobs) != 1 || l.Jobs[0] != r.ID) || !admitted && len(l.Jobs) != 0 {
			t.Fatal(l, err)
		}
		var checkpoint, stopped, active, groups, events bool
		err = db.db.QueryRow(`SELECT last=?,
 EXISTS(SELECT 1 FROM ram_reservations WHERE run='old' AND stopped_ms=?),
 EXISTS(SELECT 1 FROM ram_reservations WHERE run='live' AND peak_bytes=4 AND stopped_ms IS NULL),
 EXISTS(SELECT 1 FROM ram_reservations WHERE kind='group' AND run=?),
 EXISTS(SELECT 1 FROM lease_events WHERE kind='jobs') FROM ram_host`, at, at, r.ID).Scan(&checkpoint, &stopped, &active, &groups, &events)
		if err != nil || checkpoint != observed || stopped != observed || active != observed || groups != admitted || events != admitted {
			t.Fatal(checkpoint, stopped, active, groups, events, err)
		}
	}
	// Fail the last write, after slot, RAM, independent evidence and pin.
	if _, err = s.db.Exec(`CREATE TRIGGER refused BEFORE INSERT ON lease_events WHEN NEW.kind='jobs'
 BEGIN SELECT RAISE(FAIL,'denied'); END`); err != nil {
		t.Fatal(err)
	}
	deadline := time.UnixMilli(at + mb.TimeoutMS)
	admissionClock(s, at, 0)
	if d, err := s.AdmitCommand(r.ID, "build", 1, &pin, deadline); err == nil || d.State == "start" {
		t.Fatal(d, err)
	}
	check(s, false, false)
	if _, err = s.db.Exec("DROP TRIGGER refused"); err != nil {
		t.Fatal(err)
	}
	// A frame already too old at evaluation cannot establish even a stop.
	admissionClock(s, at+mb.FreshMS+1, 0)
	if d, err := s.AdmitCommand(r.ID, "build", 1, &pin, deadline); err != nil || d.State != "wait" || d.Reason != "host_unknown" {
		t.Fatal(d, err)
	}
	check(s, false, false)
	for _, tc := range []struct {
		elapsed       int64
		state, reason string
	}{
		{mb.FreshMS + 1, "wait", "host_unknown"},
		{-1, "wait", "host_unknown"},
		{mb.TimeoutMS, "unavailable", "timeout"},
		{mb.FreshMS, "start", "fits"},
	} {
		admissionClock(s, at, tc.elapsed)
		d, err := s.AdmitCommand(r.ID, "build", 1, &pin, deadline)
		if err != nil || d.State != tc.state || d.Reason != tc.reason {
			t.Fatal(tc, d, err)
		}
		check(s, true, tc.state == "start")
	}

	// Simulate an interruption with outstanding reservations. Ordinary
	// Open must refuse the profile before migration, recovery or cleanup.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = nil
	if bad, err := Open(dir); err == nil {
		bad.Close()
		t.Fatal("ordinary Open accepted an experimental database")
	}
	s, err = OpenExperimental(dir, config)
	if err != nil {
		t.Fatal(err)
	}
	check(s, true, true)
}

func TestRAMLeaseCommitBoundary(t *testing.T) {
	const at = 10000
	peak, free := int64(4), int64(10)
	s, err := OpenExperimental(t.TempDir(), mb.Config{Node: "mac", Read: func(p mb.Probe) mb.Frame {
		f := mb.Frame{Snapshot: mb.Snapshot{At: at, Free: &free, Pressure: 1}, Bindings: map[string]mb.Key{}, Instances: map[mb.Key]mb.Instance{}}
		for _, r := range p.Resources {
			k := mb.Key{Node: r.Provider, Kind: "instance", Run: r.ID}
			f.Bindings[r.Generation] = k
			f.Instances[k] = mb.Instance{Peak: &peak}
		}
		return f
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r := leases.Record{Status: leases.Status{ID: "offer", State: "offered"}, Request: leases.Request{RequestID: "acquire"},
		Held: []leases.Assignment{
			{Key: leases.Key{Provider: "mac", ID: "first"}, Generation: "a", Cold: true},
			{Key: leases.Key{Provider: "mac", ID: "second"}, Generation: "b", Cold: true},
		}}
	if err = s.SaveLease(r); err != nil {
		t.Fatal(err)
	}
	r.State = "preparing"
	deadline := time.UnixMilli(at + mb.TimeoutMS)
	for _, elapsed := range []int64{mb.FreshMS + 1, 0} {
		admissionClock(s, at, elapsed)
		d, err := s.BeginLease(r, deadline)
		if err != nil {
			t.Fatal(err)
		}
		want, state := 2, "preparing"
		if elapsed > mb.FreshMS {
			want, state = 0, "offered"
			if d.State != "wait" || d.Reason != "host_unknown" {
				t.Fatal(d)
			}
		} else if d.State != "start" {
			t.Fatal(d)
		}
		got, err := s.LeaseByID(r.ID)
		if err != nil || got.State != state || len(got.Held) != 2 {
			t.Fatal(got, err)
		}
		var links, reservations int
		if err := s.db.QueryRow("SELECT (SELECT count(*) FROM ram_bindings),count(*) FROM ram_reservations").Scan(&links, &reservations); err != nil || links != want || reservations != want {
			t.Fatal(links, reservations, err)
		}
	}
	r.ID, r.State, r.Request.RequestID = "remote", "offered", "remote"
	r.Held = []leases.Assignment{{Key: leases.Key{Provider: "external", ID: "remote"}, Generation: "c"}}
	if err := s.SaveLease(r); err != nil {
		t.Fatal(err)
	}
	r.State = "preparing"
	admissionClock(s, at, mb.FreshMS+1)
	if d, err := s.BeginLease(r, deadline); err != nil || d.State != "start" || d.Reason != "external" {
		t.Fatal(d, err)
	}
}
