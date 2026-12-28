package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"resourcebroker/internal/api"
	"resourcebroker/internal/job"
	"resourcebroker/internal/leases"
)

func mcpClient(t *testing.T, dir string, opts ...string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "fixture", Version: "1.0"}, nil)
	cmd := exec.Command(os.Args[0], append([]string{"mcp", "--state-dir", dir}, opts...)...)
	cmd.Stderr = os.Stderr
	session, err := client.Connect(t.Context(), &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}
func callTool(t *testing.T, c *mcp.ClientSession, name string, params, result any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	r, err := c.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: params})
	if err != nil {
		t.Fatal(name, err)
	}
	if r.IsError || r.StructuredContent == nil {
		t.Fatalf("%s failed: %+v", name, r.Content)
	}
	b, err := json.Marshal(r.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(b, result); err != nil {
		t.Fatal(err)
	}
}
func TestMCPAndCLISameCoordinator(t *testing.T) {
	dir, _, cli := leaseBroker(t, "30s", "3s", "3s")
	a, b := mcpClient(t, dir), mcpClient(t, dir, "--observe-only")
	tools, err := b.ListTools(t.Context(), nil)
	if err != nil || len(tools.Tools) != 3 {
		t.Fatal("unexpected observation surface", err)
	}
	var caps map[string]any
	callTool(t, b, "capabilities", struct{}{}, &caps)
	if len(caps["workloads"].([]any)) != 2 {
		t.Fatal(caps)
	}
	var offer leases.Status
	callTool(t, a, "acquire", leases.Request{RequestID: "mcp1", Needs: []leases.Need{{Type: "phone"}}}, &offer)
	var grant leases.Grant
	callTool(t, a, "confirm", api.AcquireID{ID: offer.ID}, &grant)
	if grant.LeaseID == "" {
		t.Fatal(grant.Status)
	}
	r := command(dir, "echo one >> executions")
	r.LeaseID = grant.LeaseID
	var receipt job.Receipt
	callTool(t, a, "submit", r, &receipt)
	// Feed the MCP token to an independent CLI via stdin. Neither argv nor
	// the public job status should contain this credential.
	invoke := func(out any, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), os.Args[0], args...)
		cmd.Stdin = strings.NewReader(grant.LeaseID)
		cmd.Stderr = os.Stderr
		data, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), grant.LeaseID) {
			t.Fatal("secret in CLI output")
		}
		if err = json.Unmarshal(data, out); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{"submit", "build", "--root", dir, "--state-dir", dir, "--json", "--lease-file", "-", "--request-id", r.RequestID, "--"}
	var retry job.Receipt
	invoke(&retry, append(args, r.Argv...)...)
	if retry.ID != receipt.ID || !retry.Replayed {
		t.Fatal(retry)
	}
	var outcome job.Job
	callTool(t, b, "wait", api.WaitParams{ID: receipt.ID, TimeoutMS: 1500}, &outcome)
	if outcome.State != job.Succeeded {
		t.Fatal(outcome)
	}
	text, err := os.ReadFile(dir + "/executions")
	if err != nil || string(text) != "one\n" {
		t.Fatal(err, string(text))
	}
	var fromCLI job.Job
	invoke(&fromCLI, "run", "build", "--root", dir, "--state-dir", dir, "--json", "--lease-file", "-", "--request-id", "from-cli", "--", "/bin/sh", "-c", `test -n "$BROKER_TARGETS"`)
	if fromCLI.State != job.Succeeded {
		t.Fatal(fromCLI)
	}
	var releasing leases.Status
	invoke(&releasing, "release", "--state-dir", dir, "--lease-file", "-")
	if releasing.ID != grant.ID || releasing.State != "releasing" {
		t.Fatal(releasing)
	}
	waitLease(t, cli, grant.ID, "released")
}

// A disconnected submitter, an explicit cancellation in the middle and a
// replay must not disturb FIFO order or duplicate a queued command.
func TestOneSlotMCPQueue(t *testing.T) {
	dir := stateDir(t, "[pools.compute]\ncapacity=1\n[workloads.build]\npool='compute'\n")
	startServer(t, dir)
	c := connect(t, dir)
	first := submit(t, c, command(dir, "while [ ! -f ready ]; do sleep .05; done"))
	waitFor(t, c, first.ID, func(j job.Job) bool { return j.State == job.Running })
	agent := mcpClient(t, dir)
	second := command(t.TempDir(), "echo second >> order")
	var receipt job.Receipt
	callTool(t, agent, "submit", second, &receipt)
	if receipt.State != job.Queued || receipt.Reason != "pool_full" {
		t.Fatal(receipt)
	}
	agent.Close()
	middle := submit(t, c, command(t.TempDir(), "exit 42"))
	last := submit(t, c, command(t.TempDir(), "true"))
	if retry := submit(t, c, second); !retry.Replayed || retry.ID != receipt.ID {
		t.Fatal(retry)
	}
	observer := mcpClient(t, dir)
	var before job.Job
	callTool(t, observer, "status", api.StatusParams{ID: last.ID}, &before)
	if before.Queue == nil || before.Queue.Position != 3 || len(before.Queue.Holders) != 1 || before.Queue.Holders[0].ID != first.ID {
		t.Fatal(before.Queue)
	}
	var cancelled job.Job
	callTool(t, observer, "cancel", api.StatusParams{ID: middle.ID}, &cancelled)
	if cancelled.State != job.Cancelled || cancelled.Started != nil {
		t.Fatal(cancelled)
	}
	var queued job.Job
	callTool(t, observer, "wait", api.WaitParams{ID: last.ID, TimeoutMS: 50}, &queued)
	if queued.State != job.Queued || queued.Queue == nil || queued.Queue.Position != 2 || queued.Queue.PoolPosition != 2 {
		t.Fatal(queued)
	}
	if err := os.WriteFile(dir+"/ready", nil, 0600); err != nil {
		t.Fatal(err)
	}
	var done job.Job
	callTool(t, observer, "wait", api.WaitParams{ID: last.ID, TimeoutMS: 45000}, &done)
	prev := waitFor(t, c, receipt.ID, finished)
	if prev.State != job.Succeeded || done.State != job.Succeeded || done.Started == nil || *done.Started < *prev.Finished {
		t.Fatal(prev, done)
	}
	if data, err := os.ReadFile(second.Root + "/order"); err != nil || string(data) != "second\n" {
		t.Fatal(string(data), err)
	}
}
