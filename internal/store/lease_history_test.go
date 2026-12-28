package store

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"resourcebroker/internal/job"
)

func TestLeaseHistoryProjection(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := t.Context()
	insert := func(stmt string, args ...any) {
		t.Helper()
		if _, err := s.db.Exec(stmt, args...); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := func(id string, at int64) {
		insert(`INSERT INTO leases(acquire_id,request_id,state,record)
 VALUES(?,?,'released',json_object('accepted-at-ms',?,'task-id','<public>','lease-id','private-token',
 'reason','private-reason','hash','private-hash','connection','private-connection'))`, id, "private-"+id, at)
	}
	snapshot("acq_old", 1001)
	snapshot("acq_none", 0)
	snapshot("acq_current", 1001)
	event := func(id string, at int, kind, state, reason string) {
		insert(`INSERT INTO lease_events(acquire_id,at_ms,kind,state,reason,resources,jobs)
 VALUES(?,?,?,?,?,'[{"provider":"private-provider","id":"private-id"}]','["private-a","private-b"]')`, id, at, kind, state, reason)
	}
	event("acq_none", 1199, "renewed", "granted", "")
	event("acq_current", 1000, "state", "queued", "device_unavailable")
	event("acq_current", 1100, "state", "offered", "")
	event("acq_current", 1200, "state", "granted", "")
	event("acq_current", 1200, "jobs", "granted", "private-reason")
	event("acq_current", 1220, "renewed", "granted", "")
	event("acq_current", 1300, "state", "releasing", "ttl_expired")
	event("acq_current", 1420, "state", "released", "ttl_expired")
	f := LeaseFilter{From: 1000, To: 1100, Limit: 1}
	p, err := s.LeaseHistory(ctx, f)
	if err != nil || len(p.Leases) != 1 || p.Next == 0 {
		t.Fatal(p, err)
	}
	l := p.Leases[0]
	if l.Acquire != "acq_current" || l.Events != 7 || l.Task != "<public>" || l.Reason != "ttl_expired" ||
		*l.Accepted != 1001 || *l.Wait != 100 || *l.Lease != 100 || *l.Reserved != 320 || *l.Cleanup != 120 {
		t.Fatal(l)
	}
	// Adding a new request between pages cannot shift the next page.
	snapshot("acq_new", 1005)
	f.Before = p.Next
	p, err = s.LeaseHistory(ctx, f)
	if err != nil || len(p.Leases) != 1 || p.Next != 0 || p.Leases[0].Acquire != "acq_old" || p.Leases[0].Wait != nil || p.Leases[0].Events != 0 {
		t.Fatal(p, err)
	}
	p, err = s.LeaseHistory(ctx, LeaseFilter{Undated: true})
	if err != nil || len(p.Leases) != 1 || p.Leases[0].Accepted != nil || p.Leases[0].Lease != nil || p.Leases[0].Acquire != "acq_none" {
		t.Fatal(p, err)
	}
	p, err = s.LeaseHistory(ctx, LeaseFilter{Acquire: l.Acquire, From: 980, To: 1001})
	if err != nil || len(p.Leases) != 0 {
		t.Fatal(p, err)
	}
	for _, state := range []string{"failed", "cancelled", "interrupted"} {
		id := "acq_" + state
		snapshot(id, 0)
		event(id, 1000, "state", "queued", "")
		event(id, 1010, "state", "offered", "")
		event(id, 1070, "state", "releasing", "")
		event(id, 1090, "state", state, "")
		insert("UPDATE leases SET state=? WHERE acquire_id=?", state, id)
		d, err := s.LeaseEvents(ctx, TimelineFilter{Acquire: id})
		if err != nil || *d.Lease.Cleanup != 20 || *d.Lease.Reserved != 80 || *d.Lease.Accepted != 1000 || d.Lease.Lease != nil {
			t.Fatal(d, err)
		}
	}
	var seq int64
	seen := 0
	for {
		d, err := s.LeaseEvents(ctx, TimelineFilter{Acquire: l.Acquire, After: seq, Limit: 3})
		if err != nil || d.Lease.Events != 7 || len(d.Events) > 3 {
			t.Fatal(d, err)
		}
		data, _ := json.Marshal(d)
		if strings.Contains(string(data), "private") {
			t.Fatal("private fields in timeline")
		}
		for _, e := range d.Events {
			if e.Sequence <= seq || e.Resources != 1 || e.Jobs != 2 {
				t.Fatal(e)
			}
			seq = e.Sequence
			seen++
		}
		if d.Next == 0 {
			break
		}
		if seq != d.Next {
			t.Fatal(seq, d.Next)
		}
	}
	if seen != 7 {
		t.Fatal(seen)
	}
	for _, f := range []LeaseFilter{{From: 1100, To: 1100}, {Undated: true, To: 100}, {Limit: 101}, {Before: -1}, {Acquire: "private/bad"}} {
		if _, err := s.LeaseHistory(ctx, f); !errors.Is(err, job.ErrInvalid) {
			t.Fatal(f, err)
		}
	}
	if _, err = s.LeaseEvents(ctx, TimelineFilter{Acquire: "acq_unknown"}); !errors.Is(err, job.ErrNotFound) {
		t.Fatal(err)
	}
}

func TestLeaseRequeuedOffer(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, err = s.db.Exec(`INSERT INTO leases(acquire_id,request_id,state,record) VALUES('acq_pause','req_pause','released','{}');
	INSERT INTO lease_events(acquire_id,at_ms,kind,state,reason,resources,jobs) VALUES
	('acq_pause',1000,'state','queued','device_unavailable','[]','[]'),
	('acq_pause',1010,'state','offered','','[]','[]'),
	('acq_pause',1020,'state','queued','memory_pressure','[]','[]'),
	('acq_pause',1025,'state','queued','device_unavailable','[]','[]'),
	('acq_pause',1050,'state','offered','','[]','[]'),
	('acq_pause',1060,'state','queued','swap_activity','[]','[]'),
	('acq_pause',1100,'state','offered','','[]','[]'),
	('acq_pause',1150,'state','released','released','[]','[]')`)
	if err != nil {
		t.Fatal(err)
	}
	d, err := s.LeaseEvents(t.Context(), TimelineFilter{Acquire: "acq_pause"})
	if err != nil || d.Lease.Wait == nil || *d.Lease.Wait != 80 || d.Lease.Reserved == nil || *d.Lease.Reserved != 70 || d.Events[2].Reason != "memory_pressure" || d.Events[5].Reason != "swap_activity" {
		t.Fatal(d, err)
	}
}
