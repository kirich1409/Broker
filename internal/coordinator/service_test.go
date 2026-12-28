package coordinator

import (
	"errors"
	"testing"

	"resourcebroker/internal/job"
	"resourcebroker/internal/leases"
)

func TestServiceInterlocks(t *testing.T) {
	c, pause := guardProfile(t)
	q := offerRAM(t, c, "left")
	busy := func() {
		t.Helper()
		if _, pending, err := c.Service(true); pending != 1 || !errors.Is(err, job.ErrBusy) {
			t.Fatal(pending, err)
		}
	}
	busy()
	g, err := c.Leases.Confirm(q.ID)
	if err != nil || g.State != "granted" {
		t.Fatal(g.Status, err)
	}
	busy()
	if _, err = c.Leases.Release(g.LeaseID); err != nil {
		t.Fatal(err)
	}
	awaitLease(t, c, q.ID, "released")
	pause()
	r, err := c.Submit(command(t, "/usr/bin/true"))
	if err != nil || r.State != job.Queued {
		t.Fatal(r, err)
	}
	if jobs, pending, err := c.Service(true); jobs != 1 || pending != 0 || !errors.Is(err, job.ErrBusy) {
		t.Fatal(jobs, pending, err)
	}
	if _, err = c.Cancel(r.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err = c.Service(true); err != nil {
		t.Fatal(err)
	}
	if _, err = c.Submit(command(t, "/usr/bin/true")); !errors.Is(err, job.ErrBusy) {
		t.Fatal(err)
	}
	if _, err = c.Leases.Acquire(leases.Request{RequestID: "late", Needs: []leases.Need{{Type: "phone"}}}); !errors.Is(err, job.ErrBusy) {
		t.Fatal(err)
	}
}

func TestServiceAdmissionRace(t *testing.T) {
	c, pause := guardProfile(t)
	// Keep accepted jobs queued so successful admission cannot finish
	// before the competing stop reaches its linearization point.
	pause()
	req := command(t, "/usr/bin/true")
	acq := leases.Request{RequestID: "raced", Needs: []leases.Need{{Type: "unavailable"}}}
	start := make(chan struct{})
	admitted := make(chan error, 2)
	go func() { <-start; _, err := c.Submit(req); admitted <- err }()
	go func() { <-start; _, err := c.Leases.Acquire(acq); admitted <- err }()
	close(start)
	_, _, stop := c.Service(true)
	for range 2 {
		err := <-admitted
		if !(stop == nil && errors.Is(err, job.ErrBusy) || errors.Is(stop, job.ErrBusy) && err == nil) {
			t.Fatalf("shutdown %v admission %v", stop, err)
		}
	}
}
