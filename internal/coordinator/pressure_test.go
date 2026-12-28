package coordinator

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"resourcebroker/internal/host"
	"resourcebroker/internal/job"
	"resourcebroker/internal/leases"
)

const guardPolicy = `
[pressure-guard]
enabled=true
enter="5s"
resume="10s"
fallback="10s"
swap-high-bytes-per-second=1048576
swap-low-bytes-per-second=262144
`

func guardProfile(t *testing.T) (*Coordinator, func()) {
	t.Helper()
	dir := profile(t, "2m", "30s")
	path := filepath.Join(dir, "broker.toml")
	p, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, append(p, guardPolicy...), 0600); err != nil {
		t.Fatal(err)
	}
	input := make(chan func(*host.Sample), 1)
	c, err := OpenWithObserver(dir, func(done <-chan struct{}, enabled func() bool, publish func(*host.Sample)) {
		if !enabled() {
			t.Error("guard not enabled")
		}
		input <- publish
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	publish := <-input
	return c, func() {
		now := time.Now().UnixMilli()
		for _, at := range []int64{now - 9400, now - 4300} {
			level := int32(4)
			var pages uint64
			publish(&host.Sample{At: at, Pressure: &level, SwapIns: &pages, SwapOuts: &pages, PageSize: 4096})
		}
	}
}

func TestPressureGuardMixed(t *testing.T) {
	c, pause := guardProfile(t)
	if s, err := c.Leases.Register("right", "ready"); err != nil || s.State != "free" {
		t.Fatal(s.State, err)
	}
	ready := leases.Need{Type: "phone", Provider: "right", Tags: []string{"ready"}}
	mixed := leases.Request{RequestID: job.ID("req"), Needs: []leases.Need{{Type: "phone", Provider: "left"}, ready}}
	q, err := c.Leases.Acquire(mixed)
	if err != nil || q.State != "offered" {
		t.Fatal(q, err)
	}
	running, err := c.Submit(command(t, "/bin/sleep", "0.3"))
	if err != nil || running.State == job.Queued {
		t.Fatal(running, err)
	}
	pause()
	if s, err := c.Leases.Status(q.ID); err != nil || s.ConfirmBy != q.ConfirmBy || s.Guard.Blocker() != "memory_pressure" {
		t.Fatal(s, err)
	}
	for range 2 {
		g, err := c.Leases.Confirm(q.ID)
		if err != nil || g.State != "queued" || g.Reason != "memory_pressure" || g.LeaseID != "" || len(g.Targets) != 0 || g.ConfirmBy != 0 {
			t.Fatal(g.Status, err)
		}
	}
	if r, err := c.Leases.Acquire(mixed); err != nil || r.ID != q.ID || r.Accepted != q.Accepted || r.State != "queued" {
		t.Fatal(r, err)
	}
	if r, err := c.WaitLease(t.Context(), q.ID, time.Millisecond); err != nil || r.Reason != "memory_pressure" || r.Guard.Blocker() != r.Reason {
		t.Fatal(r, err)
	}
	fresh, err := c.Leases.Acquire(leases.Request{RequestID: job.ID("req"), Needs: []leases.Need{ready}})
	if err != nil || fresh.State != "offered" {
		t.Fatal(fresh, err)
	}
	grant, err := c.Leases.Confirm(fresh.ID)
	if err != nil || grant.State != "granted" {
		t.Fatal(grant.Status, err)
	}
	if _, err = c.Leases.Renew(grant.LeaseID, job.ID("req")); err != nil {
		t.Fatal(err)
	}
	req := command(t, "/usr/bin/true")
	req.LeaseID = grant.LeaseID
	linked, err := c.Submit(req)
	if err != nil || linked.State != job.Queued {
		t.Fatal(linked, err)
	}
	if _, err = c.Leases.Release(grant.LeaseID); err != nil {
		t.Fatal(err)
	}
	awaitLease(t, c, fresh.ID, "released")
	if j, err := c.Wait(t.Context(), linked.ID, 2*time.Second); err != nil || j.Reason == nil || *j.Reason != "lease_inactive" {
		t.Fatal(j, err)
	}
	if j, err := c.Wait(t.Context(), running.ID, 2*time.Second); err != nil || j.State != job.Succeeded {
		t.Fatal(j, err)
	}
	r, err := c.Submit(command(t, "/usr/bin/true"))
	if err != nil || r.State != job.Queued || r.Reason != "memory_pressure" {
		t.Fatal(r, err)
	}
	if j, err := c.Wait(t.Context(), r.ID, time.Millisecond); err != nil || j.Guard.Blocker() != r.Reason || j.Queue == nil || j.Queue.Estimate.Reason != r.Reason || j.Started != nil {
		t.Fatal(j, err)
	}
	// Block both transitions on disk. Disabling the guard still needs to
	// retry both queues, even if no further observer event is published.
	db := ramDB(t, c.dir)
	if _, err = db.Exec(`CREATE TRIGGER paused_job BEFORE UPDATE OF state ON jobs WHEN new.state='starting' BEGIN SELECT raise(abort,'synth'); END;
 CREATE TRIGGER paused_offer BEFORE UPDATE OF state ON leases WHEN new.state='offered' BEGIN SELECT raise(abort,'synth'); END;`); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(c.dir, "broker.toml")
	p, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, []byte(strings.Replace(string(p), "enabled=true", "enabled=false", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if cfg, err := c.Settings(); err != nil || cfg.Config.Guard.Enabled {
		t.Fatal(err)
	}
	time.Sleep(140 * time.Millisecond)
	if _, err = db.Exec("DROP TRIGGER paused_job; DROP TRIGGER paused_offer"); err != nil {
		t.Fatal(err)
	}
	if j, err := c.Wait(t.Context(), r.ID, 5*time.Second); err != nil || j.Guard != nil || j.State != job.Succeeded {
		t.Fatal(j, err)
	}
	awaitLease(t, c, q.ID, "offered")
	if g, err := c.Leases.Confirm(q.ID); err != nil || g.State != "granted" || len(g.Targets) != 2 {
		t.Fatal(g.Status, err)
	} else if _, err = c.Leases.Release(g.LeaseID); err != nil {
		t.Fatal(err)
	}
	awaitLease(t, c, q.ID, "released")
}

func TestPressureGuardStoppedObserver(t *testing.T) {
	c, pause := guardProfile(t)
	pause()
	q, err := c.Leases.Acquire(leases.Request{RequestID: job.ID("req"), Needs: []leases.Need{{Type: "phone"}}})
	if err != nil || q.State != "queued" || q.Reason != "memory_pressure" {
		t.Fatal(q, err)
	}
	j, err := c.Submit(command(t, "/usr/bin/true"))
	if err != nil || j.State != job.Queued {
		t.Fatal(j, err)
	}
	done, err := c.Wait(t.Context(), j.ID, 8*time.Second)
	if err != nil || done.State != job.Succeeded || done.Guard == nil || done.Guard.State != "fallback" || !done.Guard.Degraded {
		t.Fatal(done, err)
	}
	awaitLease(t, c, q.ID, "offered")
}

func TestPressureGuardReadyWithdrawn(t *testing.T) {
	c, pause := guardProfile(t)
	if _, err := c.Leases.Register("left", "ready"); err != nil {
		t.Fatal(err)
	}
	q, err := c.Leases.Acquire(leases.Request{RequestID: job.ID("req"), Needs: []leases.Need{{Type: "phone", Provider: "left", Tags: []string{"ready"}}}})
	if err != nil || q.State != "offered" {
		t.Fatal(q, err)
	}
	pause()
	path := filepath.Join(c.dir, "providers", "left", "devices.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, []byte(strings.ReplaceAll(string(data), `"free"`, `"cold"`)), 0600); err != nil {
		t.Fatal(err)
	}
	// Registering a second ready instance refreshes both catalogues.
	if _, err = c.Leases.Register("right", "other"); err != nil {
		t.Fatal(err)
	}
	if g, err := c.Leases.Confirm(q.ID); err != nil || g.State != "queued" || g.Reason != "memory_pressure" || g.LeaseID != "" {
		t.Fatal(g.Status, err)
	}
	if r, err := c.Leases.Cancel(q.ID); err != nil || r.State != "cancelled" {
		t.Fatal(r, err)
	}
}
