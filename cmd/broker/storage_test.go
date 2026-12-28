package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"resourcebroker/internal/job"
)

func TestRecoverFinalWrite(t *testing.T) {
	for _, tc := range []struct {
		name, condition string
		lost            bool
	}{
		{"finish", "NEW.finished_at_ms IS NOT NULL AND OLD.finished_at_ms IS NULL", false},
		{"release", "NEW.released_at_ms IS NOT NULL AND OLD.released_at_ms IS NULL", false},
		{"lost_bundle", "NEW.finished_at_ms IS NOT NULL AND OLD.finished_at_ms IS NULL", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := stateDir(t, "[pools.compute]\ncapacity=1\n[workloads.build]\npool='compute'\n")
			startServer(t, dir)
			c := connect(t, dir)
			db, err := sql.Open("sqlite3", filepath.Join(dir, "broker.sqlite")+"?_busy_timeout=3000")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			exec := func(query string) {
				t.Helper()
				if _, err := db.Exec(query); err != nil {
					t.Fatal(err)
				}
			}
			exec("CREATE TRIGGER blocked BEFORE UPDATE ON jobs WHEN " + tc.condition + " BEGIN SELECT RAISE(ABORT,'injected'); END")
			r := command(dir, "echo run >> record")
			r.Artifacts = []string{"record"}
			id := submit(t, c, r).ID
			second := submit(t, c, command(t.TempDir(), "true"))
			if second.State != job.Queued {
				t.Fatal(second)
			}
			path := filepath.Join(dir, "artifacts", id)
			for deadline := time.Now().Add(5 * time.Second); ; {
				if _, err := os.Stat(path); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("missing staged bundle")
				}
				time.Sleep(10 * time.Millisecond)
			}
			time.Sleep(400 * time.Millisecond)
			if replay := submit(t, c, r); !replay.Replayed || replay.ID != id {
				t.Fatal(replay)
			}
			waiting := waitFor(t, c, second.ID, func(j job.Job) bool { return j.State == job.Queued })
			if q := waiting.Queue; q == nil || len(q.Holders) != 1 || q.Holders[0].ID != id ||
				tc.name == "release" && (!q.Holders[0].CleanupPending || q.Estimate.Reason != "cleanup_pending") {
				t.Fatal(q)
			}
			if tc.lost {
				if err := os.RemoveAll(path); err != nil {
					t.Fatal(err)
				}
			}
			exec("DROP TRIGGER blocked")
			j := waitFor(t, c, id, finished)
			if tc.lost {
				if j.State != job.Failed || len(j.Artifacts) != 0 {
					t.Fatal(j)
				}
			} else if j.State != job.Succeeded || len(j.Artifacts) != 1 {
				t.Fatal(j)
			}
			if next := waitFor(t, c, second.ID, finished); next.State != job.Succeeded {
				t.Fatal(next)
			}
			if data, err := os.ReadFile(filepath.Join(dir, "record")); err != nil || string(data) != "run\n" {
				t.Fatal(string(data), err)
			}
		})
	}
}
