package store

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"resourcebroker/internal/providers"
)

func TestMemoryRetentionUpgrade(t *testing.T) {
	dir := t.TempDir()
	require := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	db, err := sql.Open("sqlite3", filepath.Join(dir, "broker.sqlite"))
	require(err)
	defer db.Close()
	_, err = db.Exec(schema + queueSchema + leaseSchema + leaseEventsSchema + groupMemorySchema + resourceMemorySchema + forecastSchema + `
 INSERT INTO jobs(job_id,request_id,request_digest,workload,pool,tool,cwd,state,root_key,accepted_at_ms)
 VALUES('active','a',zeroblob(32),'video','compute','x','/r','starting','root',10);
 INSERT INTO jobs(job_id,request_id,request_digest,workload,pool,tool,cwd,state,
 accepted_at_ms,started_at_ms,finished_at_ms,released_at_ms,pid,pgid,process_start_us,exit_code,peak_rss_bytes,group_memory)
 VALUES('job','b',zeroblob(32),'video','compute','x','/r','succeeded',100,110,210,210,7,7,1,0,8192,'{"samples":4}');
 INSERT INTO memory_forecasts(job_id,phase,forecast)
 VALUES ('job','blocked','{"at-ms":100}'), ('job','launch','{"at-ms":110}');
 INSERT INTO leases(acquire_id,request_id,state,record) VALUES ('a','a','preparing','{}'),('b','b','released','{}');
 INSERT INTO lease_holds VALUES ('p','slot','live','a');
 INSERT INTO lease_events(acquire_id,at_ms,kind,state,reason,resources,jobs)
 VALUES ('a',1,'state','preparing','','[]','[]'), ('b',1,'state','released','','[]','[]');
 INSERT INTO instance_leases VALUES ('live','a',NULL),('past','b',NULL);
 INSERT INTO instance_observations(at_ms,generation,provider,node,source,phase,quality,measured_bytes,forecast_bytes)
 VALUES (1,'live','p','local','provider','preparing','complete',0,45),
        (1,'past','p','local','provider','offered','complete',0,0);`)
	require(err)
	old := &Store{db: db}
	now := time.Now()
	measured := int64(32)
	run := providers.Resource{ID: "test", State: "free", Memory: &providers.Memory{
		Node: "local", RunID: "run", At: now.UnixMilli(), Footprint: &measured,
	}}
	require(old.ObserveCatalog("provider", []providers.Resource{run}))
	require(old.ObserveCatalog("provider", nil)) // No confirmation of exit.
	stop := providers.Resource{ID: "test", State: "free", Memory: &providers.Memory{
		Node: "local", RunID: "stop", At: now.UnixMilli(), Stopped: true,
	}}
	require(old.ObserveCatalog("other", []providers.Resource{stop}))
	// Fresh sample_ms, but at_ms is the retention clock. Equality survives.
	_, err = db.Exec("UPDATE instance_observations SET at_ms=?-latest WHERE instance_id IS NOT NULL", now.Add(-30*24*time.Hour).UnixMilli())
	require(err)
	require(db.Close())

	s, err := Open(dir)
	require(err)
	defer s.Close()
	check := func(query string, want int) {
		t.Helper()
		var got int
		require(s.db.QueryRow(query).Scan(&got))
		if got != want {
			t.Fatalf("%s: got %d, want %d", query, got, want)
		}
	}
	check("PRAGMA user_version", 8)
	backups, err := filepath.Glob(filepath.Join(dir, "broker.v7.*.sqlite.bak"))
	require(err)
	if len(backups) != 1 {
		t.Fatal("missing v7 backup")
	}
	const total = "SELECT count(*) FROM instance_observations"
	check(total, 5)
	var cursor MemoryCursor
	require(s.PruneMemory(now, &cursor))
	check(total, 3)
	check("SELECT count(*) FROM instance_observations WHERE latest=0", 1)
	require(s.PruneMemory(now.Add(time.Millisecond), &cursor))
	check(total, 2)
	stop.Memory.Stopped = false
	stop.Memory.At++
	stop.Memory.Footprint = &measured
	require(s.ObserveCatalog("other", []providers.Resource{stop}))
	check(total, 2)
	check("SELECT count(*) FROM resource_instances WHERE stopped_ms IS NOT NULL", 1)
	check("SELECT count(*) FROM current_instance_memory WHERE phase='missing'", 1)
	check("SELECT count(*) FROM current_instance_memory WHERE phase='preparing' AND growth_bytes=45", 1)
	check("SELECT count(*) FROM instance_leases", 2)
	check("SELECT count(*) FROM lease_holds", 1)
	check("SELECT count(*) FROM lease_events", 2)
	check("SELECT count(*) FROM memory_forecasts", 2)
	check(`SELECT count(*) FROM jobs WHERE peak_rss_bytes=8192 AND group_memory='{"samples":4}'`, 1)
	usage, err := s.Usage()
	require(err)
	if usage.Pools["compute"] != 1 || !usage.Roots["root"] {
		t.Fatal(usage)
	}
}

func TestMemoryRetentionBoundedAndFair(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	// A full page of quarantines and another page of obsolete details
	// at the very same instant, plus one later obsolete row.
	exec(`INSERT INTO leases(acquire_id,request_id,state,record) VALUES ('q','q','quarantined','{}')`)
	exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
 INSERT INTO instance_leases SELECT 'g'||i,'q',NULL FROM n`, memoryBatch)
	exec(`INSERT INTO lease_holds SELECT 'p',generation,generation,'q' FROM instance_leases;
 INSERT INTO instance_observations(at_ms,generation,provider,node,source,phase,quality,latest)
 SELECT 10,generation,'p','local','provider','preparing','partial',1 FROM instance_leases;
 INSERT INTO instance_observations(at_ms,generation,provider,node,source,phase,quality,latest)
 SELECT 10,generation,'p','local','provider','offered','complete',0 FROM instance_leases;
 INSERT INTO instance_observations(at_ms,generation,provider,node,source,phase,quality,latest)
 VALUES (11,'g1','p','local','provider','offered','complete',0)`)
	var cursor MemoryCursor
	check := func(want int) {
		t.Helper()
		var count int
		if err := s.db.QueryRow("SELECT count(*) FROM instance_observations").Scan(&count); err != nil || count != want {
			t.Fatalf("got %d, want %d: %v", count, want, err)
		}
	}
	tick := func(want int) {
		t.Helper()
		if err := s.PruneMemory(time.Now(), &cursor); err != nil {
			t.Fatal(err)
		}
		check(want)
	}
	tick(2*memoryBatch + 1)
	exec(`CREATE TRIGGER broken BEFORE DELETE ON instance_observations
 WHEN old.generation='g2' BEGIN SELECT RAISE(FAIL,'blocked'); END`)
	if err := s.PruneMemory(time.Now(), &cursor); err == nil {
		t.Fatal("missed write error")
	}
	check(2*memoryBatch + 1)
	exec("DROP TRIGGER broken")
	tick(memoryBatch + 1)
	tick(memoryBatch)
	exec("DELETE FROM lease_holds WHERE generation='g1'")
	tick(memoryBatch - 1) // Wrap and revisit a released generation.
}
