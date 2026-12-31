package main

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"resourcebroker/internal/api"
	"resourcebroker/internal/config"
	"resourcebroker/internal/coordinator"
	"resourcebroker/internal/job"
	"resourcebroker/internal/leases"
)

func TestSettingsAndRedaction(t *testing.T) {
	dir := stateDir(t, twoSlots+`[providers.unavailable]
command = "never-run-this-command"
args = ["hidden-provider-argument"]
`)
	startServer(t, dir)
	c := connect(t, dir)
	a := command(dir, "sleep 8 # hidden-argument")
	a.Env = map[string]string{"ENV_VAR": "hidden-value"}
	b := command(t.TempDir(), "sleep 8")
	first := submit(t, c, a)
	second := submit(t, c, b)
	for _, r := range []job.Receipt{first, second} {
		waitFor(t, c, r.ID, func(j job.Job) bool { return j.State == job.Running })
	}
	for _, m := range []string{"overview", "jobs", "settings", "metrics", "status"} {
		var raw json.RawMessage
		var params any = struct{}{}
		if m == "status" {
			params = api.StatusParams{ID: first.ID}
		}
		if err := c.Call("v1."+m, params, &raw); err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{"never-run-this-command", "hidden-provider-argument", "hidden-argument", "hidden-value", "ENV_VAR", dir} {
			if strings.Contains(string(raw), secret) {
				t.Fatalf("exposed %s via %s", secret, m)
			}
		}
	}
	var view coordinator.Settings
	if err := c.Call("v1.settings", struct{}{}, &view); err != nil {
		t.Fatal(err)
	}
	version := view.Config.Version
	rpcError(t, c, "v1.apply", config.Patch{Version: version, Pools: map[string]config.Pool{}}, "invalid_params")
	rpcError(t, c, "v1.apply", config.Patch{Version: version, Workloads: map[string]config.Workload{}}, "invalid_params")
	patch := config.Patch{Version: version, Preview: true, Pools: map[string]config.Pool{"compute": {Capacity: 1}}}
	if err := c.Call("v1.apply", patch, &view); err != nil || view.Config.Version != version || view.Pools[0].Used != 2 {
		t.Fatal(err, view)
	}
	read, err := config.Read(dir)
	if err != nil || read.Pools["compute"].Capacity != 2 {
		t.Fatal(err, "preview applied")
	}
	patch.Preview = false
	if err = c.Call("v1.apply", patch, &view); err != nil || view.Config.Version == version {
		t.Fatal(err, view)
	}
	rpcError(t, c, "v1.apply", patch, "config_conflict")
	read, err = config.Read(dir)
	if err != nil || read.Providers["unavailable"].Args[0] != "hidden-provider-argument" || read.Pools["compute"].Capacity != 1 {
		t.Fatal(err)
	}
	third := submit(t, c, command(t.TempDir(), "true"))
	if third.State != job.Queued {
		t.Fatal(third)
	}
	cancel := func(id string) {
		var j job.Job
		if err := c.Call("v1.cancel", api.StatusParams{ID: id}, &j); err != nil {
			t.Fatal(err)
		}
		waitFor(t, c, id, finished)
	}
	cancel(first.ID)
	if got := waitFor(t, c, third.ID, func(j job.Job) bool { return j.State == job.Queued }); got.Reason == nil || *got.Reason != "pool_full" {
		t.Fatal(got)
	}
	cancel(second.ID)
	if j := waitFor(t, c, third.ID, finished); j.State != job.Succeeded {
		t.Fatal(j)
	}
	patch.Version = view.Config.Version
	patch.Pools["compute"] = config.Pool{Capacity: 0}
	rpcError(t, c, "v1.apply", patch, "invalid_params")
	if err = os.WriteFile(filepath.Join(dir, "broker.toml"), []byte("broken = ["), 0600); err != nil {
		t.Fatal(err)
	}
	rpcError(t, c, "v1.apply", patch, "config_conflict")
	if err = c.Call("v1.settings", struct{}{}, &view); err != nil || view.Problem != "invalid_toml" || view.Config.Pools["compute"].Capacity != 1 {
		t.Fatal(err, view)
	}
}

func TestIncompatibleAndSlowClient(t *testing.T) {
	dir, _, c := leaseBroker(t, "15s", "3s", "3s")
	conn, err := net.Dial("unix", filepath.Join(dir, "broker.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(4 * time.Second))
	enc, dec := json.NewEncoder(conn), json.NewDecoder(conn)
	send := func(method string, params any) {
		if err := enc.Encode(map[string]any{"jsonrpc": "2.0", "id": 9, "method": method, "params": params}); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(reason string) {
		var resp api.Reply
		if err := dec.Decode(&resp); err != nil || resp.Error == nil || resp.Error.Data.Reason != reason {
			t.Fatal(err, resp.Error)
		}
	}
	send("v1.hello", map[string]int{"version": 99})
	expect("incompatible_version")
	send("v1.submit", command(dir, "touch forbidden"))
	expect("hello_required")
	if _, err = os.Stat(filepath.Join(dir, "forbidden")); !os.IsNotExist(err) {
		t.Fatal("unnegotiated request executed")
	}
	g := confirm(t, c, acq(t, c, leases.Need{Type: "phone"}).ID)
	r := submit(t, c, command(dir, "dd if=/dev/zero bs=65536 count=30 2>/dev/null"))
	waitFor(t, c, r.ID, finished)
	active := submit(t, c, command(dir, "sleep 9"))
	waitFor(t, c, active.ID, func(j job.Job) bool { return j.State == job.Running })
	queued := submit(t, c, command(dir, "true"))
	second := submit(t, c, command(dir, "true"))
	rpcError(t, c, "v1.submit", command(dir, "true"), "queue_full")
	send("v1.hello", struct{}{})
	// Stop consuming responses. A second connection still owns its own deadlines.
	for i := 0; i < 10; i++ {
		send("v1.logs", api.LogParams{ID: r.ID, Stream: "stdout", Limit: 65536})
	}
	if got := waitFor(t, c, r.ID, finished); got.State != job.Succeeded {
		t.Fatal(got)
	}

	var renewed leases.Status
	if err := c.Call("v1.renew", api.RenewParams{RequestID: "under-load", LeaseID: g.LeaseID}, &renewed); err != nil || renewed.ExpiresAt <= g.ExpiresAt {
		t.Fatal(err, renewed)
	}
	for _, j := range []job.Receipt{queued, second, active} {
		if err := c.Call("v1.cancel", api.StatusParams{ID: j.ID}, new(job.Job)); err != nil {
			t.Fatal(err)
		}
		if state := waitFor(t, c, j.ID, finished); state.State != job.Cancelled {
			t.Fatal(state)
		}
	}
	release(t, c, g)
}

func TestDiskSettings(t *testing.T) {
	dir := stateDir(t, twoSlots)
	startServer(t, dir)
	c := connect(t, dir)
	var view coordinator.Settings
	if err := c.Call("v1.settings", struct{}{}, &view); err != nil || view.Config.Admission.Threshold().BasisPoints != 500 {
		t.Fatal(view.Config.Admission, err)
	}
	patch := map[string]any{"version": view.Config.Version, "preview": true, "disk-minimum": "12.5GB"}
	for _, preview := range []bool{true, false} {
		patch["preview"] = preview
		if err := c.Call("v1.apply", patch, &view); err != nil || view.Config.Admission.Threshold().Bytes != 12_500_000_000 {
			t.Fatal(view.Config.Admission, err)
		}
		saved, err := config.Read(dir)
		if err != nil {
			t.Fatal(err)
		}
		if preview && saved.Admission.Threshold().BasisPoints != 500 || !preview && saved.Admission.Threshold().Bytes != 12_500_000_000 {
			t.Fatal(saved.Admission)
		}
	}
}
