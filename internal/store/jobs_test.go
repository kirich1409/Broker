package store

import (
	"bytes"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"resourcebroker/internal/job"
	"resourcebroker/internal/scheduler"
)

func TestReservationSurvivesInterruption(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	root := t.TempDir()
	submit := func(key, command string) (job.Receipt, error) {
		req := job.SubmitRequest{RequestID: key, Workload: "build", Root: root, CWD: ".", Argv: []string{command}}
		digest, err := req.Normalize()
		if err != nil {
			t.Fatal(err)
		}
		r, err := db.Replay(key, digest)
		if err != nil || r.Replayed {
			return r, err
		}
		req, ids, err := req.Resolve()
		if err != nil {
			return r, err
		}
		r, err = db.Enqueue(req, digest, scheduler.Claim{Pool: "compute", Root: ids.Root}, time.Hour)
		if err != nil {
			return r, err
		}
		return r, db.Reserve(r.ID, 1)
	}
	a, err := submit("first", "x")
	if err != nil {
		t.Fatal(err)
	}
	reason := "broker_restart"
	if err = db.Finish(a.ID, job.Interrupted, job.Outcome{Reason: &reason}, nil, time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err = submit("second", "x"); !errors.Is(err, job.ErrBusy) {
		t.Fatalf("expected busy, got %v", err)
	}
	if err = db.Release(a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = submit("second2", "x"); err != nil {
		t.Fatal(err)
	}
	if err = db.Release(a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = submit("third", "x"); !errors.Is(err, job.ErrBusy) {
		t.Fatal("duplicate release cleared another job")
	}
	if err = os.Remove(root); err != nil {
		t.Fatal(err)
	}
	r, err := submit("first", "x")
	if err != nil || !r.Replayed || r.ID != a.ID || r.State != job.Interrupted {
		t.Fatalf("bad replay: %+v %v", r, err)
	}
	if _, err = submit("first", "y"); !errors.Is(err, job.ErrConflict) {
		t.Fatalf("expected conflict, got %v", err)
	}
}

func TestMigrationRefusesNewerVersionAndRollsBack(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite3", filepath.Join(dir, "broker.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("PRAGMA user_version=99"); err != nil {
		t.Fatal(err)
	}
	if err = migrate(db); err == nil {
		t.Fatal("accepted future schema")
	}
	if _, err = db.Exec("PRAGMA user_version=0; CREATE TABLE jobs_single_slot (a INT)"); err != nil {
		t.Fatal(err)
	}
	if err = migrate(db); err == nil {
		t.Fatal("expected index name collision")
	}
	var count int
	if err = db.QueryRow("SELECT count(*) FROM sqlite_master WHERE name='jobs'").Scan(&count); err != nil || count != 0 {
		t.Fatalf("partial migration %d %v", count, err)
	}
}

func TestOpenFutureDatabaseIsReadOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "broker.sqlite")
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("PRAGMA journal_mode=DELETE; PRAGMA user_version=999; CREATE TABLE preserved(id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := Open(dir); err == nil {
		got.Close()
		t.Fatal("future schema allowed")
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("incompatible database was modified: %v", err)
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 {
		t.Fatalf("unexpected files: %v %v", files, err)
	}
}

func TestGroupMemoryUpgradeAndHistory(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite3", filepath.Join(dir, "broker.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(schema + queueSchema + leaseSchema + leaseEventsSchema + `
 INSERT INTO jobs(job_id,request_id,request_digest,workload,pool,tool,cwd,state,
 accepted_at_ms,started_at_ms,finished_at_ms,released_at_ms,pid,pgid,process_start_us,exit_code,peak_rss_bytes)
 VALUES('old','a',zeroblob(32),'video','compute','x','/r','succeeded',100,110,210,210,7,7,1,0,8192)`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	old, err := s.Status("old")
	if err != nil || old.GroupMemory != nil || old.PeakRSS == nil || *old.PeakRSS != 8192 || old.Scope != "process" {
		t.Fatal(old, err)
	}
	req := job.SubmitRequest{RequestID: "b", Workload: "video", Root: dir, CWD: dir, Argv: []string{"x"}}
	r, err := s.Enqueue(req, make([]byte, 32), scheduler.Claim{Pool: "compute"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Reserve(r.ID, 1); err != nil {
		t.Fatal(err)
	}
	if err = s.Start(r.ID, job.ProcessIdentity{PID: 7, PGID: 7, StartUS: 500}); err != nil {
		t.Fatal(err)
	}
	rss, peak, excluded, at := int64(400), int64(800), int64(100), time.Now().UnixMilli()
	memory := &job.GroupMemory{PeakFootprint: &peak, Processes: 2, PeakAt: &at, Samples: 3, Missed: 1,
		Quality: "partial", Shared: "ambiguous", Unattributed: &excluded, Excluded: 1}
	code := 0
	if err = s.Finish(r.ID, job.Succeeded, job.Outcome{ExitCode: &code, PeakRSS: &rss, GroupMemory: memory}, nil, time.Hour); err != nil {
		t.Fatal(err)
	}
	page, err := s.Jobs(t.Context(), Filter{})
	if err != nil || len(page.Jobs) != 1 {
		t.Fatal(page, err)
	}
	got := page.Jobs[0]
	if got.ID != r.ID || got.Scope != "process" || got.PeakRSS == nil || *got.PeakRSS != rss || !reflect.DeepEqual(got.GroupMemory, memory) {
		t.Fatal(got, got.GroupMemory)
	}
}
