package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"resourcebroker/internal/api"
	"resourcebroker/internal/job"
	"resourcebroker/internal/leases"
	"resourcebroker/internal/store"
)

func leaseBroker(t *testing.T, ttl, offer, prepare string) (string, *exec.Cmd, *api.Client) {
	t.Helper()
	for _, bin := range []string{"python3", "node"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("demo requires %s", bin)
		}
	}
	drivers, err := filepath.Abs("../../examples/providers")
	if err != nil {
		t.Fatal(err)
	}
	dir := stateDir(t, twoSlots+fmt.Sprintf(`[leases]
ttl = %q
offer = %q
prepare = %q
[providers.phone]
command = "python3"
args = [%q]
[providers.camera]
command = "node"
args = [%q]
`, ttl, offer, prepare, filepath.Join(drivers, "phone.py"), filepath.Join(drivers, "camera.mjs")))
	server := startServer(t, dir)
	return dir, server, connect(t, dir)
}

func acq(t *testing.T, c *api.Client, needs ...leases.Need) leases.Status {
	t.Helper()
	req := leases.Request{RequestID: job.ID("req"), TaskID: "group", Needs: needs}
	var s, again leases.Status
	if err := c.Call("v1.acquire", req, &s); err != nil {
		t.Fatal(err)
	}
	if err := c.Call("v1.acquire", req, &again); err != nil || s.ID != again.ID {
		t.Fatal(err, s, again)
	}
	return s
}

func confirm(t *testing.T, c *api.Client, id string) leases.Grant {
	t.Helper()
	var g leases.Grant
	if err := c.Call("v1.confirm", api.AcquireID{ID: id}, &g); err != nil || g.State != "granted" || g.LeaseID == "" || len(g.Targets) == 0 {
		t.Fatal(err, g.Status)
	}
	var replay leases.Grant
	if err := c.Call("v1.confirm", api.AcquireID{ID: id}, &replay); err != nil || replay.LeaseID != "" || len(replay.Targets) > 0 {
		t.Fatal("secret leaked on retry", err)
	}
	return g
}

func waitLease(t *testing.T, c *api.Client, id, state string) leases.Status {
	t.Helper()
	var status leases.Status
	for deadline := time.Now().Add(6 * time.Second); time.Now().Before(deadline); {
		status = leases.Status{}
		if err := c.Call("v1.wait", api.WaitParams{AcquireID: id, TimeoutMS: 200}, &status); err != nil {
			t.Fatal(err)
		}
		if status.State == state {
			return status
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("expected %s, got %+v", state, status)
	return status
}
func release(t *testing.T, c *api.Client, g leases.Grant) {
	t.Helper()
	var s leases.Status
	if err := c.Call("v1.release", api.TokenParams{LeaseID: g.LeaseID}, &s); err != nil {
		t.Fatal(err)
	}
	waitLease(t, c, g.ID, "released")
}

func TestOfferMatchAndIsolation(t *testing.T) {
	dir, _, c := leaseBroker(t, "5s", "400ms", "2s")
	phone := leases.Need{Type: "phone"}
	both := acq(t, c, leases.Need{Type: "phone", Count: 2})
	if both.State != "queued" {
		t.Fatal(both)
	}
	first := acq(t, c, phone)
	if first.State != "offered" {
		t.Fatal(first)
	}
	second := acq(t, c, phone)
	if second.State != "queued" {
		t.Fatal(second)
	}
	waitLease(t, c, first.ID, "expired")
	waitLease(t, c, second.ID, "offered")
	rpcError(t, c, "v1.confirm", api.AcquireID{ID: first.ID}, "resource_unavailable")
	dirs, _ := filepath.Glob(filepath.Join(dir, "providers", "phone", "gen_*"))
	if len(dirs) > 0 {
		t.Fatal("cold boot without confirm")
	}
	secondGrant := confirm(t, c, second.ID)
	release(t, c, secondGrant)
	var reg leases.StatusRegistration
	if err := c.Call("v1.register-existing", api.RegisterParams{Provider: "phone", Address: "two"}, &reg); err != nil {
		t.Fatal(err)
	}
	waitLease(t, c, both.ID, "offered")
	g := confirm(t, c, both.ID)
	if len(g.Targets) != 2 || g.Targets[0].ID == g.Targets[1].ID {
		t.Fatal(g.Status)
	}
	old := g.Targets[0].Connection["directory"]
	if err := os.WriteFile(filepath.Join(old, "private"), []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	candidate := acq(t, c, phone, leases.Need{Type: "phone", Tags: []string{"two"}}, leases.Need{Type: "camera"})
	if candidate.State != "queued" {
		t.Fatal(candidate)
	}
	release(t, c, g)
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("unclean session")
	}
	waitLease(t, c, candidate.ID, "offered")
	newer := confirm(t, c, candidate.ID)
	if len(newer.Targets) != 3 || newer.Targets[1].ID != "two" || newer.LeaseID == g.LeaseID {
		t.Fatal(newer.Status)
	}
	for _, method := range []string{"v1.release", "v1.access"} {
		rpcError(t, c, method, api.TokenParams{LeaseID: g.LeaseID}, "lease_inactive")
	}
	rpcError(t, c, "v1.renew", api.RenewParams{LeaseID: g.LeaseID, RequestID: "late"}, "lease_inactive")
	r := command(dir, "true")
	r.LeaseID = g.LeaseID
	rpcError(t, c, "v1.submit", r, "lease_inactive")
	release(t, c, newer)
}

func TestLeaseCommandTTL(t *testing.T) {
	dir, _, c := leaseBroker(t, "450ms", "2s", "2s")
	g := confirm(t, c, acq(t, c, leases.Need{Type: "phone"}).ID)
	r := command(dir, `test -n "$BROKER_TARGETS" && sleep 0.7`)
	r.LeaseID = g.LeaseID
	receipt := submit(t, c, r)
	waitFor(t, c, receipt.ID, func(j job.Job) bool { return j.State == job.Running })
	rpcError(t, c, "v1.release", api.TokenParams{LeaseID: g.LeaseID}, "busy")
	if j := waitFor(t, c, receipt.ID, finished); j.State != job.Succeeded {
		t.Fatal(j)
	}
	still := waitLease(t, c, g.ID, "granted")
	if still.ExpiresAt-g.ExpiresAt < 600 || still.InUse {
		t.Fatal(still)
	}
	r.RequestID = "next"
	r.Argv = []string{"/usr/bin/true"}
	if j := waitFor(t, c, submit(t, c, r).ID, finished); j.State != job.Succeeded {
		t.Fatal(j)
	}
	var a, b leases.Status
	params := api.RenewParams{LeaseID: g.LeaseID, RequestID: "same"}
	if err := c.Call("v1.renew", params, &a); err != nil {
		t.Fatal(err)
	}
	time.Sleep(75 * time.Millisecond)
	if err := c.Call("v1.renew", params, &b); err != nil || a.ExpiresAt != b.ExpiresAt {
		t.Fatal(err, a, b)
	}
	if s := waitLease(t, c, g.ID, "released"); s.Reason != "ttl_expired" {
		t.Fatal(s)
	}
	rpcError(t, c, "v1.access", api.TokenParams{LeaseID: g.LeaseID}, "lease_inactive")
}

func TestLeaseRecovery(t *testing.T) {
	dir, server, c := leaseBroker(t, "10s", "5s", "2s")
	g := confirm(t, c, acq(t, c, leases.Need{Type: "phone"}).ID)
	other := acq(t, c, leases.Need{Type: "phone"})
	offered := acq(t, c, leases.Need{Type: "camera"})
	if err := server.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	server.Wait()
	startServer(t, dir)
	c = connect(t, dir)
	waitLease(t, c, other.ID, "interrupted")
	waitLease(t, c, offered.ID, "interrupted")
	var restored leases.Grant
	if err := c.Call("v1.access", api.TokenParams{LeaseID: g.LeaseID}, &restored); err != nil || restored.ExpiresAt != g.ExpiresAt || restored.Targets[0].Connection["directory"] != g.Targets[0].Connection["directory"] {
		t.Fatal(err, restored.Status)
	}
	for _, f := range []string{"broker.sqlite", "broker.sqlite-wal"} {
		b, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil || bytes.Contains(b, []byte(g.LeaseID)) {
			t.Fatalf("storage %s: %v or plaintext token", f, err)
		}
	}
	release(t, c, g)
}

func TestQuarantinedInstanceAfterRestarts(t *testing.T) {
	dir, server, c := leaseBroker(t, "1m", "5s", "3s")
	g := confirm(t, c, acq(t, c, leases.Need{Type: "phone"}).ID)
	root := filepath.Join(dir, "providers", "phone")
	manifest := filepath.Join(root, "devices.json")
	raw, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	var devices map[string]map[string]any
	if err = json.Unmarshal(raw, &devices); err != nil {
		t.Fatal(err)
	}
	restart := func() {
		t.Helper()
		if err := server.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		server.Wait()
		data, err := json.Marshal(devices)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(manifest, data, 0600); err != nil {
			t.Fatal(err)
		}
		server = startServer(t, dir)
		c = connect(t, dir)
	}
	// Malformed optional measurements must not revoke a valid grant.
	device := devices["one"]
	device["memory"] = map[string]any{"node": "local", "local-footprint-bytes": "bad"}
	restart()
	if err := c.Call("v1.access", api.TokenParams{LeaseID: g.LeaseID}, new(leases.Grant)); err != nil {
		t.Fatal(err)
	}
	// The driver lost access to the target, but still sees the same process.
	device["state"] = "unavailable"
	delete(device, "connection")
	if err := os.WriteFile(filepath.Join(root, "fail-cleanup"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	var instance string
	for range 2 {
		device["memory"] = map[string]any{"node": "local", "run-id": "survivor", "synthetic": true,
			"at-ms": time.Now().UnixMilli(), "local-footprint-bytes": 300, "local-forecast-bytes": 800}
		restart()
		waitLease(t, c, g.ID, "quarantined")
		var view struct {
			Memory store.MemoryReport `json:"instance-memory"`
		}
		if err := c.Call("v1.overview", struct{}{}, &view); err != nil || len(view.Memory.Items) != 1 {
			t.Fatal(err, view.Memory)
		}
		i := view.Memory.Items[0]
		if i.Instance == "" || (instance != "" && i.Instance != instance) || i.Acquire != g.ID ||
			i.Measured == nil || *i.Measured != 300 || i.Growth == nil || *i.Growth != 500 {
			t.Fatal(i)
		}
		instance = i.Instance
	}
}

func TestFailedProviderIsolation(t *testing.T) {
	dir, _, c := leaseBroker(t, "10s", "3s", "1800ms")
	phone := leases.Need{Type: "phone"}
	s := acq(t, c, phone)
	marker := func(name string) string { return filepath.Join(dir, "providers", "phone", name) }
	if err := os.WriteFile(marker("stall"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { var st leases.Status; done <- c.Call("v1.confirm", api.AcquireID{ID: s.ID}, &st) }()
	parallel := connect(t, dir)
	waitLease(t, parallel, s.ID, "preparing")
	// The driver is deliberately hung. A command in an independent pool
	// must be admitted, even with another phone request queued.
	nextPhone := acq(t, parallel, phone)
	if nextPhone.State != "queued" {
		t.Fatal(nextPhone)
	}
	build := submit(t, parallel, command(dir, "true"))
	if j := waitFor(t, parallel, build.ID, finished); j.State != job.Succeeded {
		t.Fatal(j)
	}
	var preparing leases.Status
	if err := parallel.Call("v1.status", api.StatusParams{AcquireID: s.ID}, &preparing); err != nil || preparing.State != "preparing" {
		t.Fatal("command blocked on provider", err, preparing)
	}
	if err := parallel.Call("v1.cancel", api.StatusParams{AcquireID: nextPhone.ID}, new(leases.Status)); err != nil {
		t.Fatal(err)
	}
	camera := confirm(t, parallel, acq(t, parallel, leases.Need{Type: "camera"}).ID)
	release(t, parallel, camera)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	waitLease(t, c, s.ID, "failed")
	if err := os.Remove(marker("stall")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker("lose-reply"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	g := confirm(t, c, acq(t, c, phone).ID)
	if err := os.WriteFile(marker("fail-cleanup"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	var st leases.Status
	if err := c.Call("v1.release", api.TokenParams{LeaseID: g.LeaseID}, &st); err != nil {
		t.Fatal(err)
	}
	waitLease(t, c, g.ID, "quarantined")
	if next := acq(t, c, phone); next.State != "queued" {
		t.Fatal("quarantine bypass", next)
	}
}

// A provider can report another physical instance at the same address.
// The old generation must not continue working, even after a restart.
func TestLeaseIdentityChange(t *testing.T) {
	for _, mode := range []string{"live", "restart", "elapsed"} {
		t.Run(mode, func(t *testing.T) {
			ttl := "15s"
			if mode == "elapsed" {
				ttl = "300ms"
			}
			dir, server, c := leaseBroker(t, ttl, "1s", "2s")
			g := confirm(t, c, acq(t, c, leases.Need{Type: "phone"}).ID)
			var running job.Receipt
			if mode == "live" {
				r := command(dir, "sleep 9")
				r.LeaseID = g.LeaseID
				running = submit(t, c, r)
				waitFor(t, c, running.ID, func(j job.Job) bool { return j.State == job.Running })
				other := acq(t, c, leases.Need{Type: "phone"})
				if other.State != "queued" {
					t.Fatal(other)
				}
			} else {
				if err := server.Process.Kill(); err != nil {
					t.Fatal(err)
				}
				server.Wait()
			}
			if mode == "elapsed" {
				time.Sleep(time.Until(time.UnixMilli(g.ExpiresAt)) + 50*time.Millisecond)
			} else {
				file := filepath.Join(dir, "providers", "phone", "devices.json")
				old, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				var items map[string]map[string]any
				if err = json.Unmarshal(old, &items); err != nil {
					t.Fatal(err)
				}
				items["one"]["instance"] = "replacement"
				data, _ := json.Marshal(items)
				if err = os.WriteFile(file+".new", data, 0600); err != nil {
					t.Fatal(err)
				}
				if err = os.Rename(file+".new", file); err != nil {
					t.Fatal(err)
				}
			}
			if mode != "live" {
				startServer(t, dir)
				c = connect(t, dir)
			} else {
				j := waitFor(t, c, running.ID, finished)
				if j.State != job.Failed || j.Reason == nil || *j.Reason != "lease_lost" {
					t.Fatal("command survived lost provider", j)
				}
			}
			rpcError(t, c, "v1.access", api.TokenParams{LeaseID: g.LeaseID}, "lease_inactive")
			if mode == "elapsed" {
				waitLease(t, c, g.ID, "released")
			} else {
				waitLease(t, c, g.ID, "quarantined")
				if next := acq(t, c, leases.Need{Type: "phone"}); next.State != "queued" {
					t.Fatal(next)
				}
			}
		})
	}
}

func TestQueuedCommandDoesNotPinLease(t *testing.T) {
	dir, _, c := leaseBroker(t, "350ms", "1s", "2s")
	a := submit(t, c, command(dir, "sleep 7"))
	g := confirm(t, c, acq(t, c, leases.Need{Type: "phone"}).ID)
	r := command(dir, "touch should-not-start")
	r.LeaseID = g.LeaseID
	second := submit(t, c, r)
	if second.State != job.Queued {
		t.Fatal(second)
	}
	j := waitFor(t, c, second.ID, finished)
	if j.State != job.Failed || j.Reason == nil || *j.Reason != "lease_inactive" {
		t.Fatal(j)
	}
	var active job.Job
	if err := c.Call("v1.status", api.StatusParams{ID: a.ID}, &active); err != nil || active.State != job.Running {
		t.Fatal("lease expiry affected an unrelated reservation", err, active)
	}
	if err := c.Call("v1.cancel", api.StatusParams{ID: a.ID}, &j); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "should-not-start")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestShutdownDrainsRelease(t *testing.T) {
	dir, server, c := leaseBroker(t, "5m", "5s", "4s")
	s := acq(t, c, leases.Need{Type: "phone"})
	g := confirm(t, c, s.ID)
	session := g.Targets[0].Connection["directory"]
	if err := os.WriteFile(filepath.Join(dir, "providers", "phone", "slow-cleanup"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := c.Call("v1.release", api.TokenParams{LeaseID: g.LeaseID}, new(leases.Status)); err != nil {
		t.Fatal(err)
	}
	if err := server.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := server.Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(session); !os.IsNotExist(err) {
		t.Fatal("cleanup not drained before shutdown", err)
	}
	startServer(t, dir)
	after := connect(t, dir)
	var st leases.Status
	if err := after.Call("v1.status", api.StatusParams{AcquireID: s.ID}, &st); err != nil || st.State != "released" {
		t.Fatal(err, st)
	}
}

func TestRenewalDoesNotExtendExecutionTimeout(t *testing.T) {
	dir, _, c := leaseBroker(t, "2s", "3s", "3s")
	g := confirm(t, c, acq(t, c, leases.Need{Type: "phone"}).ID)
	r := command(dir, "sleep 7")
	r.LeaseID = g.LeaseID
	r.Timeout = "400ms"
	id := submit(t, c, r).ID
	waitFor(t, c, id, func(j job.Job) bool { return j.State == job.Running })
	if err := c.Call("v1.renew", api.RenewParams{RequestID: "during", LeaseID: g.LeaseID}, new(leases.Status)); err != nil {
		t.Fatal(err)
	}
	if j := waitFor(t, c, id, finished); j.State != job.TimedOut || j.Reason == nil || *j.Reason != "execution_timeout" {
		t.Fatal(j)
	}
	if err := c.Call("v1.access", api.TokenParams{LeaseID: g.LeaseID}, new(leases.Grant)); err != nil {
		t.Fatal(err)
	}
	release(t, c, g)
}
