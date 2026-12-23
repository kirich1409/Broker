package store

import (
	"database/sql"
	"path/filepath"
	"testing"

	"resourcebroker/internal/leases"
)

func TestLeaseTimeline(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r := leases.Record{Status: leases.Status{ID: "a", State: "queued"}, Request: leases.Request{RequestID: "req"}}
	save := func() {
		t.Helper()
		if err := s.SaveLease(r); err != nil {
			t.Fatal(err)
		}
	}
	save()
	r.State = "offered"
	r.Held = []leases.Assignment{{Key: leases.Key{Provider: "phone", ID: "slot"}, Generation: "gen", Connection: map[string]string{"address": "secret"}}}
	save()
	r.State = "granted"
	r.ExpiresAt = 100
	save()
	save()
	r.ExpiresAt = 200
	for range 2 {
		if _, err := s.RenewLease(r, "renew"); err != nil {
			t.Fatal(err)
		}
	}
	r.Jobs = []string{"j"}
	save()
	r.Jobs = nil
	r.State = "releasing"
	r.Reason = "expired"
	save()
	r.State = "released"
	r.Held = nil
	save()
	var timeline, keys string
	var holds int
	if err := s.reader.QueryRow(`SELECT group_concat(kind||':'||state,',' ORDER BY sequence),
 max(resources) FILTER (WHERE state='granted'),(SELECT count(*) FROM lease_holds) FROM lease_events`).Scan(&timeline, &keys, &holds); err != nil {
		t.Fatal(err)
	}
	if timeline != "state:queued,state:offered,state:granted,renewed:granted,jobs:granted,state:releasing,state:released" || keys != `[{"provider":"phone","id":"slot"}]` || holds != 0 {
		t.Fatal(timeline, keys, holds)
	}
	// A failed journal write must also roll back the updated lease and holds.
	if _, err = s.db.Exec("CREATE TRIGGER reject_event BEFORE INSERT ON lease_events BEGIN SELECT RAISE(ABORT,'fail'); END"); err != nil {
		t.Fatal(err)
	}
	r.ID = "b"
	r.Request.RequestID = "b"
	if s.SaveLease(r) == nil {
		t.Fatal("expected failure")
	}
	var n int
	if err = s.db.QueryRow("SELECT count(*) FROM leases").Scan(&n); err != nil || n != 1 {
		t.Fatal(err, n)
	}
}

func TestLeaseEventsUpgrade(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite3", filepath.Join(dir, "broker.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(schema + queueSchema + leaseSchema + `INSERT INTO leases(acquire_id,request_id,state,record) VALUES('a','req','released','{"acquire-id":"a","state":"released"}')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r, err := s.LeaseByID("a")
	if err != nil || r.State != "released" {
		t.Fatal(r, err)
	}
	var n int
	if err = s.db.QueryRow("SELECT count(*) FROM lease_events").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}
