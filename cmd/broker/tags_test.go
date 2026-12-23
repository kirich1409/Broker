package main

import (
	"fmt"
	"path/filepath"
	"resourcebroker/internal/api"
	"resourcebroker/internal/leases"
	"testing"
)

func TestResourceTagFilters(t *testing.T) {
	driver, err := filepath.Abs("../../examples/providers/phone.py")
	if err != nil {
		t.Fatal(err)
	}
	dir := stateDir(t, twoSlots+fmt.Sprintf(`
[providers.phone]
command="python3"
args=[%q]
tags=["lab","demo"]
[providers.phone.resource-tags]
one=["internal","low-end"]
two=["fast"]
`, driver))
	startServer(t, dir)
	c := connect(t, dir)
	var reg leases.StatusRegistration
	if err := c.Call("v1.register-existing", api.RegisterParams{Provider: "phone", Address: "two"}, &reg); err != nil {
		t.Fatal(err)
	}
	var caps leases.Snapshot
	if err := c.Call("v1.capabilities", struct{}{}, &caps); err != nil || len(caps.Resources) != 2 {
		t.Fatal(err, caps)
	}
	for _, r := range caps.Resources {
		if got := fmt.Sprint(r.Tags); got != "[demo internal lab low-end one]" && got != "[demo fast lab two]" {
			t.Fatal(got)
		}
	}
	// Required tags must all belong to a single resource.
	if q := acq(t, c, leases.Need{Type: "phone", Tags: []string{"fast", "internal"}}); q.State != "queued" {
		t.Fatal(q)
	}
	need := leases.Need{Type: "phone", Tags: []string{"demo", "lab", "low-end", "internal"}}
	q := acq(t, c, need)
	g := confirm(t, c, q.ID)
	if g.Targets[0].ID != "one" {
		t.Fatal(g.Status)
	}
	pending := acq(t, c, need)
	if pending.State != "queued" {
		t.Fatal(pending)
	}
	release(t, c, g)
	waitLease(t, c, pending.ID, "offered")
	release(t, c, confirm(t, c, pending.ID))
	both := acq(t, c, leases.Need{Type: "phone", Count: 2})
	release(t, c, confirm(t, c, both.ID))
}
