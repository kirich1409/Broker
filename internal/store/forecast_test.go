package store

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"math"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"resourcebroker/internal/job"
	"resourcebroker/internal/providers"
	"resourcebroker/internal/scheduler"
)

func TestForecastCohort(t *testing.T) {
	w := job.Workspace{Root: "root", CWD: "cwd"}
	base := job.SubmitRequest{Workload: "build", Temperature: "cold", Argv: []string{"tool", "full"}, Env: map[string]string{"MODE": "private"}}
	key := forecastKey(w, base)
	other := base
	other.TaskID, other.RequestID = "task", "request"
	if len(key) != 32 || !bytes.Equal(key, forecastKey(w, other)) {
		t.Fatal("wrong grouping")
	}
	for _, change := range []func(*job.Workspace, *job.SubmitRequest){
		func(w *job.Workspace, _ *job.SubmitRequest) { w.Root = "new" },
		func(w *job.Workspace, _ *job.SubmitRequest) { w.CWD = "new" },
		func(_ *job.Workspace, r *job.SubmitRequest) { r.Workload = "test" },
		func(_ *job.Workspace, r *job.SubmitRequest) { r.Temperature = "hot" },
		func(_ *job.Workspace, r *job.SubmitRequest) { r.Argv = []string{"tool", "incremental"} },
		func(_ *job.Workspace, r *job.SubmitRequest) { r.Env = nil },
		func(_ *job.Workspace, r *job.SubmitRequest) { r.LeaseID = "sensitive" },
	} {
		dir, req := w, base
		change(&dir, &req)
		if bytes.Equal(key, forecastKey(dir, req)) {
			t.Fatal("mixed different commands")
		}
	}
	for _, args := range [][]string{{"./gradlew", "clean"}, {"/bin/sh", "-c", "cd sub && ./gradlew build"}, {"/usr/bin/env", "gradle", "--no-daemon"}, {"java", "-jar", "x"}, {"wrapper", "--daemon"}} {
		if !sharedJVM(args) {
			t.Error(args)
		}
	}
	for _, args := range [][]string{{"rg", "gradle", "."}, {"/tmp/gradle-samples/tool", "work"}} {
		if sharedJVM(args) {
			t.Error(args)
		}
	}
}

func TestForecastEstimate(t *testing.T) {
	free, reserve, delta, pressure := int64(100), int64(10), int64(25), int32(1)
	host := job.MemorySnapshot{Free: &free, Reserve: reserve, InstanceGrowth: &delta, Pressure: &pressure}
	check := func(reason string, peak int64, peaks ...int64) {
		t.Helper()
		f := job.MemoryForecast{Host: host}
		recommend(&f, peaks)
		decision := "insufficient"
		switch reason {
		case "fits_estimate":
			decision = "start"
		case "low_headroom", "memory_pressure":
			decision = "wait"
		}
		if f.Decision != decision {
			t.Fatalf("want %s, got %s", decision, f.Decision)
		}
		if f.Reason != reason || f.Samples == nil || *f.Samples != len(peaks) || (peak == 0) != (f.Growth == nil) || (peak > 0 && (*f.Growth != peak || *f.Peak != peak)) {
			t.Fatal(f)
		}
	}
	check("history_short", 0, 10, 20)
	check("fits_estimate", 65, 65, 1, math.MaxInt64)
	check("low_headroom", 66, 80, 65, 67, 2)
	check("low_headroom", math.MaxInt64, 1, math.MaxInt64, math.MaxInt64)
	pressure = 2
	check("memory_pressure", 10, 10, 10, 10)
	host.OtherJobs = 1
	check("active_growth_unknown", 10, 10, 10, 10)
	host.InstanceGrowth = nil
	check("instance_growth_unknown", 10, 10, 10, 10)
	host.Free = nil
	check("host_unavailable", 10, 10, 10, 10)
}

func TestForecastInstances(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	at := time.Now().UnixMilli()
	fact, peak := int64(73), int64(100)
	save := func(node string, synthetic bool) {
		t.Helper()
		m := &providers.Memory{Node: node, RunID: "run", At: at, Footprint: &fact, Forecast: &peak, Synthetic: synthetic}
		if err := s.ObserveCatalog(node, []providers.Resource{{State: "free", ID: "one", Memory: m}, {State: "free", ID: "two", Memory: m}}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want int64) {
		t.Helper()
		got := s.instanceGrowth(t.Context(), at)
		if (want < 0) != (got == nil) || (got != nil && *got != want) {
			t.Fatalf("expected %d, got %v", want, got)
		}
	}
	check(0)
	save("local", false)
	check(27)
	save("external", false) // separate launch, only its local footprint
	check(54)
	at += 61000
	check(-1)
	at -= 61000
	save("simulation", true)
	check(-1)
}

func TestForecastBeforeStartAndScore(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite3", filepath.Join(dir, "broker.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(schema + queueSchema + leaseSchema + leaseEventsSchema + groupMemorySchema + resourceMemorySchema); err != nil {
		t.Fatal(err)
	}
	db.Close()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	var version int
	if err = s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != currentVersion {
		t.Fatal(version, err)
	}
	w := job.Workspace{Root: "R", CWD: "C"}
	r := job.SubmitRequest{Root: dir, CWD: dir, Workload: "build", Argv: []string{"tool", "secret-command"}, Env: map[string]string{"TOKEN": "secret-env"}}
	require := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	add := func(id string, peak int64, quality string) job.Job {
		t.Helper()
		r.RequestID = id
		digest, err := r.Normalize()
		require(err)
		a, err := s.Enqueue(r, digest, scheduler.Claim{Pool: "compute"}, time.Minute)
		require(err)
		if id == "held" {
			s.Forecast(t.Context(), a.ID, "pool_full", w, r, 1, false)
		}
		require(s.Reserve(a.ID, 1))
		s.Forecast(t.Context(), a.ID, "", w, r, 0, false)
		pending, err := s.Status(a.ID)
		require(err)
		if pending.Started != nil || pending.Shadow == nil || pending.Shadow.Launch == nil || pending.Shadow.Launch.Outcome != "pending" {
			t.Fatal(pending)
		}
		require(s.Start(a.ID, job.ProcessIdentity{PID: 25, PGID: 25, StartUS: 1}))
		code, ms, at, pressure := 0, int64(700), time.Now().UnixMilli(), int32(1)
		mem := &job.GroupMemory{PeakFootprint: &peak, PeakAt: &at, Processes: 1, Samples: 2, Quality: "sampled", Shared: "unknown", MaxPressure: &pressure}
		switch quality {
		case "partial":
			mem.Quality, mem.Missed = "partial", 1
		case "shared":
			mem.Shared = "ambiguous"
		case "short":
			ms, mem.Samples = 251, 1
		case "pressure":
			pressure = 2
		}
		require(s.Finish(a.ID, job.Succeeded, job.Outcome{ExitCode: &code, DurationMS: &ms, GroupMemory: mem}, nil, time.Hour))
		require(s.Release(a.ID))
		j, err := s.Status(a.ID)
		require(err)
		if j.Shadow == nil || j.Shadow.Launch == nil || j.Shadow.Launch.At > *j.Started {
			t.Fatal(j)
		}
		return j
	}
	for _, kind := range []string{"partial", "shared", "short"} {
		add(kind, 9000, kind)
	}
	for i, peak := range []int64{100, 300, 200} {
		j := add(job.ID("baseline"), peak, "")
		if f := j.Shadow.Launch; f.Samples == nil || *f.Samples != i || f.Growth != nil || f.Outcome != "no_forecast" || f.Decision != "insufficient" {
			t.Fatal(f)
		}
	}
	held := add("held", 500, "pressure")
	f, b := held.Shadow.Launch, held.Shadow.Blocked
	if b == nil || b.Growth == nil || *b.Growth != 200 || b.Outcome != "unknown" || b.Error != nil || b.Observed != nil {
		t.Fatal(b)
	}
	if f.Outcome != "scored" || *f.Samples != 3 || *f.Growth != 200 || *f.Observed != 500 || *f.Error != 300 || *f.Underestimate != 300 {
		t.Fatal(f)
	}
	j := add("over", 150, "")
	if f := j.Shadow.Launch; f.Outcome != "scored" || *f.Growth != 250 || *f.Error != -100 || *f.Underestimate != 0 {
		t.Fatal(f)
	}
	j = add("gap", 1000, "partial")
	if f := j.Shadow.Launch; f.Outcome != "unknown" || f.Error != nil || f.Observed != nil {
		t.Fatal(f)
	}
	s.Close()
	s, err = Open(dir)
	require(err)
	s.Forecast(t.Context(), held.ID, "", w, r, 0, false)
	s.Forecast(t.Context(), held.ID, "workspace_busy", w, r, 1, false)
	page, err := s.Jobs(t.Context(), Filter{})
	require(err)
	if len(page.Jobs) != 9 || !reflect.DeepEqual(page.Jobs[2].Shadow, held.Shadow) {
		t.Fatal(page)
	}
	data, _ := json.Marshal(page)
	if strings.Contains(string(data), "secret-") || strings.Contains(string(data), "cohort") {
		t.Fatal("private grouping data leaked")
	}
	m, err := s.Metrics(t.Context(), Filter{})
	require(err)
	if z := m.Shadow; z == nil || z.Blocked != 1 || z.Scored != 2 || z.Unknown != 1 || z.Forecasted != 3 || z.Underestimated != 1 || *z.MeanAbsolute != 200 || *z.MeanUnderestimate != 300 || *z.Coverage != 1.0/3 || z.Pressure != 1 || z.PressureMeasured != 9 {
		t.Fatal(z)
	}
	_, err = s.db.Exec("UPDATE jobs SET finished_at_ms=? WHERE job_id=?", time.Now().Add(time.Hour).UnixMilli(), held.ID)
	require(err)
	peaks, err := s.training(t.Context(), forecastKey(w, r), time.Now().UnixMilli())
	require(err)
	if len(peaks) != 4 {
		t.Fatal(peaks)
	}
	_, err = s.db.Exec("UPDATE memory_forecasts SET forecast='[]' WHERE job_id=?", held.ID)
	require(err)
	invalid, err := s.Status(held.ID)
	if err != nil || invalid.Shadow != nil || invalid.State != job.Succeeded {
		t.Fatal(invalid, err)
	}
	// The range is bounded before filtering unusable observations.
	key := forecastKey(w, r)
	at := time.Now().UnixMilli()
	peaks, err = s.training(t.Context(), key, at+historyWindow.Milliseconds()+1)
	require(err)
	if len(peaks) != 0 {
		t.Fatal("expired measurements entered the cohort")
	}
	for range sampleLimit + 1 {
		add(job.ID("gap"), 9000, "partial")
	}
	peaks, err = s.training(t.Context(), key, time.Now().UnixMilli())
	require(err)
	if len(peaks) != 0 {
		t.Fatal("searched past the last 20 launches")
	}
	_, err = s.db.Exec("DROP VIEW memory_results")
	require(err)
	j, err = s.Status(held.ID)
	require(err)
	page, err = s.Jobs(t.Context(), Filter{})
	require(err)
	m, err = s.Metrics(t.Context(), Filter{})
	require(err)
	if j.Shadow != nil || j.State != job.Succeeded || len(page.Jobs) == 0 || m.Shadow != nil || m.Runs != sampleLimit+10 {
		t.Fatal("broken telemetry affected primary records")
	}
}
