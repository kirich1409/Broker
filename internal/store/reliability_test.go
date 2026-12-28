package store

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"

	"resourcebroker/internal/job"
	"resourcebroker/internal/leases"
	"resourcebroker/internal/scheduler"
)

func TestSQLitePageCache(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for name, db := range map[string]*sql.DB{"writer": s.db, "reader": s.reader} {
		var size int
		if err := db.QueryRow("PRAGMA cache_size").Scan(&size); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if size != -1024 {
			t.Errorf("%s cache_size = %d, want -1024 (1 MiB)", name, size)
		}
	}
}

func TestUpgradePreservesOriginal(t *testing.T) {
	dir := t.TempDir()
	original, err := sql.Open("sqlite3", filepath.Join(dir, "broker.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = original.Exec(schema); err != nil {
		t.Fatal(err)
	}
	if _, err = original.Exec(`INSERT INTO jobs(job_id,request_id,request_digest,workload,pool,tool,root_path,cwd,state,reason,accepted_at_ms,finished_at_ms,released_at_ms)
 VALUES('old','req',zeroblob(32),'build','compute','gradle','/app','/app','failed','spawn_failed',12,13,13)`); err != nil {
		t.Fatal(err)
	}
	if err = original.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	j, err := db.Status("old")
	if err != nil || j.ID != "old" || j.State != job.Failed {
		t.Fatal(j, err)
	}
	backups, err := filepath.Glob(filepath.Join(dir, "broker.v1.*.sqlite.bak"))
	if err != nil || len(backups) != 1 {
		t.Fatal(backups, err)
	}
	backup, err := sql.Open("sqlite3", backups[0])
	if err != nil {
		t.Fatal(err)
	}
	defer backup.Close()
	var version, count int
	if err = backup.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 1 {
		t.Fatal(err, version)
	}
	if err = backup.QueryRow("SELECT count(*) FROM jobs WHERE job_id='old'").Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
}

func TestFullDatabaseIsFailClosed(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	r := leases.Record{Status: leases.Status{ID: "acq-a", State: "granted"}, Request: leases.Request{RequestID: "req-a"},
		Held: []leases.Assignment{{Key: leases.Key{Provider: "demo", ID: "test"}, Generation: "first"}}}
	if err = db.SaveLease(r); err != nil {
		t.Fatal(err)
	}
	duplicate := r
	duplicate.ID = "acq-b"
	duplicate.Request.RequestID = "req-b"
	if err = db.SaveLease(duplicate); err == nil {
		t.Fatal("duplicate device reservation")
	}
	var pages int
	if err = db.db.QueryRow("PRAGMA page_count").Scan(&pages); err != nil {
		t.Fatal(err)
	}
	if _, err = db.db.Exec(fmt.Sprintf("PRAGMA max_page_count=%d", pages)); err != nil {
		t.Fatal(err)
	}
	full := strings.Repeat("x", 128<<10)
	failFull := func(err error) {
		t.Helper()
		var cause sqlite3.Error
		if !errors.As(err, &cause) || cause.Code != sqlite3.ErrFull {
			t.Fatalf("expected SQLITE_FULL, got %v", err)
		}
	}
	// Only this isolated DB has a page limit. No disk filling is required.
	req := job.SubmitRequest{RequestID: "no-space", Workload: "build", Root: "/" + full, CWD: dir, Argv: []string{"true"}}
	_, err = db.Enqueue(req, make([]byte, 32), scheduler.Claim{Pool: "compute"}, time.Second)
	failFull(err)
	if saved, err := db.Replay(req.RequestID, make([]byte, 32)); err != nil || saved.Replayed {
		t.Fatal("partial job", err)
	}
	r.Held = nil
	r.State = "released"
	r.Reason = full
	failFull(db.SaveLease(r))
	restored, err := db.LeaseByID(r.ID)
	if err != nil || restored.State != "granted" || len(restored.Held) != 1 {
		t.Fatal(err, restored.Status)
	}
	if err = db.SaveLease(duplicate); err == nil {
		t.Fatal("failed release cleared a reservation")
	}
}

func TestFilteredMetricsAndCursor(t *testing.T) {
	db, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.db.Exec(`INSERT INTO jobs(job_id,task_id,request_id,request_digest,workload,pool,tool,root_path,cwd,state,reason,
 accepted_at_ms,started_at_ms,finished_at_ms,released_at_ms,pid,pgid,process_start_us,exit_code,duration_ms,peak_rss_bytes)
 VALUES
 ('a','t','aa',zeroblob(32),'build','compute','x','/r','/r','succeeded',NULL,100,110,210,210,1,1,1,0,100,8192),
 ('b','t','bb',zeroblob(32),'build','compute','x','/r','/r','failed','nonzero_exit',200,230,530,530,2,2,2,1,300,NULL),
 ('c','t','cc',zeroblob(32),'video','compute','x','/r','/r','succeeded',NULL,200,201,240,240,3,3,3,0,39,65536),
 ('d','t','dd',zeroblob(32),'build','compute','x','/r','/r','succeeded',NULL,300,301,302,302,1,1,1,0,1,65536)`)
	if err != nil {
		t.Fatal(err)
	}
	f := Filter{From: 100, To: 300, Workload: "build", Pool: "compute", Task: "t", Limit: 1}
	m, err := db.Metrics(t.Context(), f)
	if err != nil || m.Total != 2 || m.Runs != 2 || m.States["failed"] != 1 || m.Measured != 1 || *m.MaxRSS != 8192 ||
		*m.MeanDuration != 200 || *m.MeanWait != 20 || m.Buckets[0].Success != 1 || m.Buckets[12].Failed != 1 {
		t.Fatal(m, err)
	}
	page, err := db.Jobs(t.Context(), f)
	if err != nil || len(page.Jobs) != 1 || page.Next == 0 || page.Jobs[0].ID != "b" || page.Jobs[0].PeakRSS != nil {
		t.Fatal(page, err)
	}
	f.Before = page.Next
	page, err = db.Jobs(t.Context(), f)
	if err != nil || len(page.Jobs) != 1 || page.Next != 0 || page.Jobs[0].ID != "a" {
		t.Fatal(page, err)
	}
	f.Task = "no-match"
	m, err = db.Metrics(t.Context(), f)
	if err != nil || m.Total != 0 || m.MaxRSS != nil || m.MeanDuration != nil {
		t.Fatal(m, err)
	}
}
