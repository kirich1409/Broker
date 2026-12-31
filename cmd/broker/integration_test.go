package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"resourcebroker/internal/api"
	"resourcebroker/internal/job"
)

// Re-exec the test binary through the production CLI entry point.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "version", "--version", "status", "doctor", "setup", "init", "service", "serve", "mcp", "_exec", "submit", "run", "release", "vm":
			main()
			return
		}
	}
	os.Exit(m.Run())
}

func startServer(t *testing.T, dir string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], "serve", "--state-dir", dir)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			cmd.Process.Signal(syscall.SIGTERM)
			cmd.Wait()
		}
	})
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		c, err := api.Connect(dir)
		if err == nil {
			c.Close()
			return cmd
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("broker did not start")
	return nil
}

func connect(t *testing.T, dir string) *api.Client {
	t.Helper()
	c, err := api.Connect(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func waitFor(t *testing.T, c *api.Client, id string, done func(job.Job) bool) job.Job {
	t.Helper()
	var status job.Job
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		status = job.Job{}
		if err := c.Call("v1.status", api.StatusParams{ID: id}, &status); err != nil {
			t.Fatal(err)
		}
		if done(status) {
			return status
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("last status: %+v", status)
	return status
}

func TestSharedBroker(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "rb-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	server := startServer(t, dir)
	second := exec.Command(os.Args[0], "serve", "--state-dir", dir)
	if err := second.Run(); err == nil {
		t.Fatal("second server accepted")
	}
	req := job.SubmitRequest{RequestID: "first", TaskID: "group", Workload: "build", Root: dir, CWD: ".", Argv: []string{"/bin/sleep", "12"}}
	var receipts [4]job.Receipt
	var wg sync.WaitGroup
	for i := range receipts {
		c := connect(t, dir)
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer c.Close()
			if err := c.Call("v1.submit", req, &receipts[i]); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	started := 0
	for _, r := range receipts {
		if r.ID == "" || r.ID != receipts[0].ID {
			t.Fatalf("duplicate jobs: %+v", receipts)
		}
		if !r.Replayed {
			started++
		}
	}
	if started != 1 {
		t.Fatalf("started %d", started)
	}
	id := receipts[0].ID
	c := connect(t, dir)
	waitFor(t, c, id, func(j job.Job) bool { return j.State == job.Running })
	other := req
	other.RequestID = "second"
	var receipt job.Receipt

	if err = c.Call("v1.submit", other, &receipt); err != nil || receipt.State != job.Queued || receipt.Reason != "workspace_busy" {
		t.Fatalf("expected queued: %v", err)
	}
	waiting := receipt.ID
	if err = server.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	server.Wait()
	startServer(t, dir)
	c = connect(t, dir)
	j := waitFor(t, c, id, func(j job.Job) bool { return j.State == job.Interrupted && !j.CleanupPending })
	waitFor(t, c, waiting, func(j job.Job) bool { return j.State == job.Interrupted && !j.CleanupPending })
	if j.TaskID != "group" {
		t.Fatalf("lost task: %+v", j)
	}
	if err = c.Call("v1.submit", req, &receipt); err != nil || !receipt.Replayed || receipt.ID != id {
		t.Fatalf("lost retry: %+v %v", receipt, err)
	}
	other.RequestID = "third"
	other.Argv = []string{"/bin/sh", "-c", `printf '%s' "$TEST_MSG"; printf err >&2; exit 7`}
	other.Env = map[string]string{"TEST_MSG": "hello"}
	if err = c.Call("v1.submit", other, &receipt); err != nil {
		t.Fatal(err)
	}
	c.Close()
	c = connect(t, dir)
	j = waitFor(t, c, receipt.ID, func(j job.Job) bool { return j.Finished != nil && !j.CleanupPending })
	if j.State != job.Failed || j.ExitCode == nil || *j.ExitCode != 7 || j.PeakRSS == nil {
		t.Fatalf("bad outcome %+v", j)
	}
	for stream, want := range map[string]string{"stdout": "hello", "stderr": "err"} {
		var chunk job.LogChunk
		if err = c.Call("v1.logs", api.LogParams{ID: j.ID, Stream: stream, Limit: 100}, &chunk); err != nil || string(chunk.Data) != want || !chunk.EOF {
			t.Fatalf("%s: %+v %v", stream, chunk, err)
		}
	}
	if _, err = os.Stat(filepath.Join(dir, "jobs", id)); err != nil {
		t.Fatal(err)
	}
}

// Both contenders begin with a missing socket. The loser must leave the
// winner's socket usable and must never start its own admission loop.
func TestConcurrentStartup(t *testing.T) {
	dir := stateDir(t, twoSlots)
	ctx, cancel := context.WithCancel(t.Context())
	start := make(chan struct{})
	exit := make(chan error, 2)
	var running sync.WaitGroup
	t.Cleanup(func() { cancel(); running.Wait() })
	for range 2 {
		running.Go(func() {
			proc := exec.CommandContext(ctx, os.Args[0], "serve", "--state-dir", dir)
			<-start
			exit <- proc.Run()
		})
	}
	close(start)
	select {
	case err := <-exit:
		if e, ok := err.(*exec.ExitError); !ok || e.ExitCode() != 125 {
			t.Fatalf("expected one contender to report conflict, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("two coordinators survived the race")
	}
	for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); {
		c, err := api.Connect(dir)
		if err != nil {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		defer c.Close()
		if j := waitFor(t, c, submit(t, c, command(dir, "true")).ID, finished); j.State != job.Succeeded {
			t.Fatal(j)
		}
		return
	}
	t.Fatal("no surviving coordinator")
}

func TestLocalVersion(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"version"}, "broker dev (unknown)\n"},
		{[]string{"--version"}, "broker dev (unknown)\n"},
		{[]string{"version", "--json"}, `{"version":"dev","commit":"unknown"}` + "\n"},
	} {
		cmd := exec.Command(os.Args[0], tc.args...)
		cmd.Env = []string{}
		out, err := cmd.Output()
		if err != nil || string(out) != tc.want {
			t.Fatal(tc.args, string(out), err)
		}
	}
	if _, err := cli([]string{"version", "bad"}); err == nil {
		t.Fatal("unexpected argument accepted")
	}
}
