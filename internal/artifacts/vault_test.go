package artifacts

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"resourcebroker/internal/job"
	"resourcebroker/internal/scheduler"
	"resourcebroker/internal/store"
)

func testVault(t *testing.T, limit int64) (*Vault, job.SubmitRequest, string) {
	t.Helper()
	dir, work := t.TempDir(), t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	v, err := Open(dir, db, limit)
	if err != nil {
		t.Fatal(err)
	}
	req := job.SubmitRequest{Workload: "build", Root: work, CWD: work, Argv: []string{"test"}, RequestID: "first", Artifacts: []string{"a", "b"}}
	for _, name := range req.Artifacts {
		if err = os.WriteFile(filepath.Join(work, name), []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	r, err := db.Enqueue(req, make([]byte, 32), scheduler.Claim{Pool: "p"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Reserve(r.ID, 1); err != nil {
		t.Fatal(err)
	}
	if err = db.Start(r.ID, job.ProcessIdentity{PID: 7, PGID: 7, StartUS: 1}); err != nil {
		t.Fatal(err)
	}
	return v, req, r.ID
}

// A controlled pause at the first Read lets us expire a reader and interrupt
// a multi-file copy without time-dependent assumptions about disk speed.
type pauseAtRead struct {
	context.Context
	once             sync.Once
	entered, proceed chan struct{}
}

func (p *pauseAtRead) Err() error {
	p.once.Do(func() { close(p.entered); <-p.proceed })
	return p.Context.Err()
}

func TestExpiryDuringRead(t *testing.T) {
	v, r, id := testVault(t, 8)
	b, err := v.Stage(t.Context(), id, r, 300*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = v.Stage(t.Context(), job.ID("job"), r, time.Minute); !errors.Is(err, ErrQuota) {
		t.Fatal(err)
	}
	if err = v.CheckQuota(7, true, func() error { return nil }); !errors.Is(err, ErrQuota) {
		t.Fatal(err)
	}
	zero := 0
	if err = v.Finish(id, job.Succeeded, job.Outcome{ExitCode: &zero}, b, time.Minute); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "copy")
	pause := &pauseAtRead{Context: t.Context(), entered: make(chan struct{}), proceed: make(chan struct{})}
	done := make(chan error, 1)
	go func() { _, err := v.Fetch(pause, b.Files[0].ID, dest); done <- err }()
	select {
	case <-pause.entered:
	case err := <-done:
		t.Fatalf("read ended early: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("reader did not start")
	}
	time.Sleep(time.Until(time.UnixMilli(b.Files[0].ExpiresAt)) + time.Millisecond)
	if err := v.Collect(); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Fetch(t.Context(), b.Files[1].ID, dest); !errors.Is(err, job.ErrExpired) {
		t.Fatalf("new read accepted: %v", err)
	}
	if _, err := v.Stage(t.Context(), job.ID("job"), r, time.Minute); !errors.Is(err, ErrQuota) {
		t.Fatalf("quota freed too early: %v", err)
	}
	close(pause.proceed)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(dest); err != nil || string(data) != "data" {
		t.Fatal(err)
	}
	b, err = v.Stage(t.Context(), job.ID("job"), r, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	b.discard()
}

type failSecond struct {
	context.Context
	firstPath string
}

func (c failSecond) Err() error {
	files, _ := os.ReadDir(c.firstPath)
	if len(files) >= 2 {
		return context.Canceled
	}
	return nil
}
func TestPartialBundleAndRecovery(t *testing.T) {
	v, r, id := testVault(t, 8)
	ctx := failSecond{t.Context(), filepath.Join(v.dir, ".staging-"+id)}
	if _, err := v.Stage(ctx, id, r, time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if rows, err := v.db.Artifacts(id); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	if v.reserved != 0 {
		t.Fatal("quota leak")
	}
	b, err := v.Stage(t.Context(), id, r, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate process death after rename but before the manifest transaction.
	if _, err = Open(filepath.Dir(v.dir), v.db, 8); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(b.path); !os.IsNotExist(err) {
		t.Fatal("staging survived restart")
	}
}
