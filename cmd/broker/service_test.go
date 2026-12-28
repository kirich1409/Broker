package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"resourcebroker/internal/api"
	"resourcebroker/internal/job"
	"resourcebroker/internal/service"
	"resourcebroker/internal/store"
)

func TestServiceManual(t *testing.T) {
	dir := stateDir(t, twoSlots)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", dir)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	// Never enable a real agent. This empty HOME has no plist or marker.
	call := func(action string, success bool) service.Status {
		t.Helper()
		cmd := exec.Command(os.Args[0], "service", action, "--state-dir", dir, "--json")
		data, err := cmd.CombinedOutput()
		if (err == nil) != success {
			t.Fatalf("%s: %v %s", action, err, data)
		}
		var s service.Status
		if success && json.Unmarshal(data, &s) != nil {
			t.Fatalf("%s: %s", action, data)
		}
		return s
	}
	t.Cleanup(func() { _ = exec.Command(os.Args[0], "service", "stop", "--state-dir", dir).Run() })
	if s := call("status", true); s.Running || s.Schema != 0 || s.Supported != store.SchemaVersion {
		t.Fatal(s)
	}
	s := call("start", true)
	if !s.Running || s.Enabled || s.Loaded || s.PID == 0 || s.Version == "" || s.Schema != s.Supported || s != call("start", true) {
		t.Fatal(s)
	}
	call("disable", false)
	c := connect(t, dir)
	rpcError(t, c, "v1.shutdown", map[string]bool{"force": true}, "invalid_params")
	a := submit(t, c, command(dir, "sleep 9"))
	waitFor(t, c, a.ID, func(j job.Job) bool { return j.State == job.Running })
	b := submit(t, c, command(dir, "true"))
	if b.State != job.Queued {
		t.Fatal(b)
	}
	call("stop", false)
	rpcError(t, c, "v1.shutdown", struct{}{}, "busy")
	if now := call("status", true); now.PID != s.PID || now.Jobs != 2 {
		t.Fatal(now)
	}
	var j job.Job
	if err := c.Call("v1.cancel", api.StatusParams{ID: a.ID}, &j); err != nil {
		t.Fatal(err)
	}
	if j = waitFor(t, c, b.ID, finished); j.State != job.Succeeded {
		t.Fatal(j)
	}
	if stopped := call("stop", true); stopped.Running || stopped.Schema != s.Schema || stopped.Jobs != 0 || stopped != call("stop", true) {
		t.Fatal(stopped)
	}
	if !call("start", true).Running {
		t.Fatal("restart")
	}
	if j = waitFor(t, connect(t, dir), b.ID, finished); j.State != job.Succeeded {
		t.Fatal("lost history", j)
	}
	call("stop", true)
	data, err := os.ReadFile(filepath.Join(dir, "broker.toml"))
	if err != nil || string(data) != twoSlots {
		t.Fatal("profile changed")
	}
}
