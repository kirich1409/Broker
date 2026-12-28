package coordinator

import (
	"database/sql"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"resourcebroker/internal/config"
	"resourcebroker/internal/executor"
	"resourcebroker/internal/job"
	"resourcebroker/internal/scheduler"
	"resourcebroker/internal/store"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "_exec" {
		os.Exit(executor.Gate(os.Args[2:]))
	}
	os.Exit(m.Run())
}

// Tests that assert exact observations must not depend on host load or WAL
// latency. Test the production deadline separately with a zero budget.
func setForecastBudget(t *testing.T, c *Coordinator, budget time.Duration) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.forecastBudget != 25*time.Millisecond {
		t.Fatalf("unexpected production forecast budget: %s", c.forecastBudget)
	}
	c.forecastBudget = budget
}

func TestShadowDoesNotChangeConcurrency(t *testing.T) {
	for _, mode := range []string{"enabled", "disabled", "broken", "expired"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			dir, root, other := t.TempDir(), t.TempDir(), t.TempDir()
			cfg, err := config.Read(dir)
			if err != nil || !cfg.Telemetry.Memory {
				t.Fatal(cfg, err)
			}
			cfg.Telemetry.Memory = mode != "disabled"
			if _, err = config.Replace(dir, cfg); err != nil {
				t.Fatal(err)
			}
			c, err := Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if mode == "expired" {
				setForecastBudget(t, c, 0)
			} else {
				setForecastBudget(t, c, 5*time.Second)
			}
			if mode == "broken" {
				db, err := sql.Open("sqlite3", filepath.Join(dir, "broker.sqlite"))
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				if _, err = db.Exec(`CREATE TRIGGER broken BEFORE INSERT ON memory_forecasts BEGIN SELECT RAISE(FAIL,'forecast'); END`); err != nil {
					t.Fatal(err)
				}
			}
			submit := func(name, root string, args ...string) job.Receipt {
				t.Helper()
				r, err := c.Submit(job.SubmitRequest{RequestID: name, Root: root, CWD: ".", Workload: "build", Argv: args, Timeout: "8s"})
				if err != nil {
					t.Fatal(err)
				}
				return r
			}
			status := func(id string) job.Job {
				t.Helper()
				j, err := c.Status(id)
				if err != nil {
					t.Fatal(err)
				}
				return j
			}
			// Hold the only slot until both wait reasons and their initial
			// observations are visible, including on slow test machines.
			a := submit("a", root, "/bin/sh", "-c", "while [ ! -e permit ]; do /bin/sleep .1; done")
			b := submit("b", root, "/bin/sleep", ".7")
			d := submit("d", other, "/usr/bin/true")
			if a.State != job.Starting || b.Reason != "workspace_busy" || d.Reason != "pool_full" {
				t.Fatal(a, b, d)
			}
			waiting := status(b.ID)
			if mode == "enabled" {
				if waiting.Shadow == nil || waiting.Shadow.Launch != nil || waiting.Shadow.Blocked == nil || waiting.Shadow.Blocked.BlockedBy != b.Reason || waiting.Shadow.Blocked.Outcome != "unknown" {
					t.Fatal(waiting)
				}
				if sh := status(d.ID).Shadow; sh == nil || sh.Blocked == nil || sh.Blocked.BlockedBy != d.Reason {
					t.Fatal(sh)
				}
			} else if waiting.Shadow != nil || status(d.ID).Shadow != nil {
				t.Fatal("unexpected blocked forecast", mode)
			}
			if err = os.WriteFile(filepath.Join(root, "permit"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			var last int64
			for i, r := range []job.Receipt{a, b, d} {
				j, err := c.Wait(t.Context(), r.ID, 7*time.Second)
				if err != nil || j.State != job.Succeeded || j.Started == nil || j.Finished == nil || *j.Started < last || j.PeakRSS == nil {
					t.Fatal(i, j, err)
				}
				last = *j.Finished
				if (j.GroupMemory == nil) != (mode == "disabled") {
					t.Fatal(mode, j.GroupMemory)
				}
				if mode != "enabled" {
					if j.Shadow != nil {
						t.Fatal(j.Shadow)
					}
					continue
				}
				if j.Shadow == nil || j.Shadow.Launch == nil || j.Shadow.Launch.At > *j.Started || j.Shadow.Launch.Decision != "insufficient" || j.Shadow.Launch.Growth != nil {
					t.Fatal(j.Shadow)
				}
				if i == 1 && !reflect.DeepEqual(j.Shadow.Blocked, waiting.Shadow.Blocked) {
					t.Fatal("blocked prediction changed")
				}
			}
			m, err := c.Metrics(t.Context(), store.Filter{})
			wantBlocked := 0
			if mode == "enabled" {
				wantBlocked = 2
			}
			if err != nil || m.Runs != 3 || m.Shadow == nil || m.Shadow.Blocked != wantBlocked {
				t.Fatal(mode, m, err)
			}
		})
	}
}

func TestShadowWaitStillRuns(t *testing.T) {
	c, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	setForecastBudget(t, c, 5*time.Second)
	require := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	req := job.SubmitRequest{Workload: "build", Root: t.TempDir(), CWD: ".", Argv: []string{"/usr/bin/true"}}
	// Three synthetic samples that cannot fit on a test Mac. They exercise
	// the real forecast path without allocating any additional memory.
	for i := range 3 {
		req.RequestID = job.ID("baseline")
		digest, err := req.Normalize()
		require(err)
		resolved, w, err := req.Resolve()
		require(err)
		r, err := c.db.Enqueue(resolved, digest, scheduler.Claim{Pool: "compute", Root: w.Root}, time.Minute)
		require(err)
		require(c.db.Reserve(r.ID, 1))
		c.db.Forecast(t.Context(), r.ID, "", w, req, 0, false)
		saved, err := c.Status(r.ID)
		require(err)
		if saved.Shadow == nil || saved.Shadow.Launch == nil || saved.Shadow.Launch.Samples == nil || *saved.Shadow.Launch.Samples != i {
			t.Fatalf("missing forecast or history at synthetic launch %d", i+1)
		}
		require(c.db.Start(r.ID, job.ProcessIdentity{PID: 25, PGID: 25, StartUS: 1}))
		code, ms, at, peak := 0, int64(700), time.Now().UnixMilli(), int64(1<<50)
		m := &job.GroupMemory{PeakFootprint: &peak, PeakAt: &at, Processes: 1, Samples: 2, Quality: "sampled", Shared: "unknown"}
		require(c.db.Finish(r.ID, job.Succeeded, job.Outcome{ExitCode: &code, DurationMS: &ms, GroupMemory: m}, nil, time.Hour))
		require(c.db.Release(r.ID))
	}
	req.RequestID = "real"
	r, err := c.Submit(req)
	require(err)
	if r.State != job.Starting {
		t.Fatal(r)
	}
	j, err := c.Wait(t.Context(), r.ID, 7*time.Second)
	require(err)
	if j.State != job.Succeeded || j.Shadow == nil || j.Shadow.Launch == nil {
		t.Fatal(j)
	}
	f := j.Shadow.Launch
	if f.Samples == nil || *f.Samples != 3 || f.Growth == nil || *f.Growth != 1<<50 || f.Outcome != "unknown" || f.Error != nil {
		t.Fatal(f)
	}
	if f.Decision != "wait" && f.Reason != "host_unavailable" {
		t.Fatal(f)
	}
}
