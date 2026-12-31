package coordinator

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"resourcebroker/internal/disk"
	"resourcebroker/internal/job"
	"resourcebroker/internal/leases"
)

func TestDiskResume(t *testing.T) {
	c, _ := guardProfile(t)
	var free, calls atomic.Int64
	c.mu.Lock()
	c.space = disk.NewGuardWithProbe(func(string) (int64, int64, error) { calls.Add(1); return free.Load(), 1_000_000_000, nil })
	c.mu.Unlock()
	req := command(t, "/bin/sh", "-c", "echo run >> runs")
	r, err := c.Submit(req)
	if err != nil || r.Reason != "disk_low" {
		t.Fatal(r, err)
	}
	if again, err := c.Submit(req); err != nil || again.ID != r.ID {
		t.Fatal(again, err)
	}
	j, err := c.Wait(t.Context(), r.ID, time.Millisecond)
	if err != nil || j.Disk == nil || j.Disk.Minimum != 50_000_000 || j.Disk.Volume != "state" || j.Queue.Used != 0 || j.Queue.Estimate.Reason != "disk_low" {
		t.Fatal(j, err)
	}
	free.Store(j.Disk.Minimum)
	if j, err = c.Wait(t.Context(), r.ID, 8*time.Second); err != nil || j.State != job.Succeeded || j.Disk != nil {
		t.Fatal(j, err)
	}
	data, err := os.ReadFile(filepath.Join(req.Root, "runs"))
	if err != nil || string(data) != "run\n" {
		t.Fatal(string(data), err)
	}
	free.Store(0)
	r, err = c.Submit(command(t, "/usr/bin/true"))
	if err != nil || r.State != job.Queued {
		t.Fatal(r, err)
	}
	if j, err = c.Cancel(r.ID); err != nil || j.State != job.Cancelled {
		t.Fatal(j, err)
	}
	n := calls.Load()
	time.Sleep(disk.Interval + 100*time.Millisecond)
	if calls.Load() != n {
		t.Fatal("idle probe")
	}
}

func TestDiskConfirm(t *testing.T) {
	c, _ := guardProfile(t)
	if _, err := c.Leases.Register("right", "ready"); err != nil {
		t.Fatal(err)
	}
	phone := leases.Need{Type: "phone", Provider: "right", Tags: []string{"ready"}}
	q, err := c.Leases.Acquire(leases.Request{RequestID: job.ID("req"), Needs: []leases.Need{{Type: "phone", Provider: "left"}, phone}})
	if err != nil || q.State != "offered" {
		t.Fatal(q, err)
	}
	cfg := c.profile
	cfg.Admission.DiskMinimum = &disk.Threshold{Bytes: 1 << 60}
	c.Leases.Configure(cfg)
	g, err := c.Leases.Confirm(q.ID)
	if err != nil || g.State != "queued" || g.Disk == nil || g.LeaseID != "" || g.ConfirmBy != 0 {
		t.Fatal(g.Status, err)
	}
	other, err := c.Leases.Acquire(leases.Request{RequestID: job.ID("req"), Needs: []leases.Need{phone}})
	if err != nil || other.State != "offered" {
		t.Fatal(other, err)
	}
	if _, err = c.Leases.Cancel(other.ID); err != nil {
		t.Fatal(err)
	}
	c.Leases.Configure(c.profile)
	s, err := c.WaitLease(t.Context(), q.ID, 7*time.Second)
	if err != nil || s.State != "offered" || s.ID != q.ID || s.Disk != nil {
		t.Fatal(s, err)
	}
}
