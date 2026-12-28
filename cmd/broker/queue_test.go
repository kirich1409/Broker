package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"resourcebroker/internal/api"
	"resourcebroker/internal/job"
)

const twoSlots = `[admission]
policy = "concurrency"
queue-limit = 2
[pools.compute]
capacity = 2
[workloads.build]
pool = "compute"
[workloads.video]
pool = "compute"
[timeouts]
max-execution = "10s"
`

func stateDir(t *testing.T, profile string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "rbt-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	if err = os.WriteFile(filepath.Join(dir, "broker.toml"), []byte(profile), 0600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func submit(t *testing.T, c *api.Client, r job.SubmitRequest) job.Receipt {
	t.Helper()
	var reply job.Receipt
	if err := c.Call("v1.submit", r, &reply); err != nil {
		t.Fatal(err)
	}
	return reply
}

func rpcError(t *testing.T, c *api.Client, method string, params any, want string) {
	t.Helper()
	var result any
	var rpc *api.RPCError
	err := c.Call(method, params, &result)
	if !errors.As(err, &rpc) || rpc.Data.Reason != want {
		t.Fatalf("%s expected %s, got %v (%v)", method, want, err, result)
	}
}

func command(root, script string) job.SubmitRequest {
	return job.SubmitRequest{RequestID: job.ID("req"), Root: root, CWD: ".", Workload: "build", Argv: []string{"/bin/sh", "-c", script}}
}

func finished(j job.Job) bool { return j.Finished != nil && !j.CleanupPending }

func TestBestEffortFIFO(t *testing.T) {
	dir := stateDir(t, twoSlots)
	startServer(t, dir)
	c := connect(t, dir)
	a := t.TempDir()
	b := t.TempDir()
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(a, alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(a, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	holder := command(a, "sleep 9")
	holder.TaskID = "holder\t\x1b[31m<script>"
	holder.Env = map[string]string{"HIDDEN": "private-value"}
	start := submit(t, c, holder)
	waitFor(t, c, start.ID, func(j job.Job) bool { return j.State == job.Running })
	r := command(alias, "cat ../source")
	r.Timeout = "300ms"
	r.CWD = "sub"
	client := connect(t, dir)
	second := submit(t, client, r)
	client.Close()
	if second.State != job.Queued || second.Reason != "workspace_busy" {
		t.Fatal(second)
	}
	queued := waitFor(t, c, second.ID, func(j job.Job) bool { return j.State == job.Queued })
	if q := queued.Queue; q == nil || q.Position != 1 || q.PoolPosition != 1 || q.WorkspaceID == "" ||
		q.Used != 1 || q.Capacity != 2 || strings.Join(q.Reasons, ",") != "workspace_busy" ||
		len(q.Holders) != 1 || q.Holders[0].ID != start.ID || q.Holders[0].TaskID != holder.TaskID ||
		!q.Holders[0].Workspace || q.Estimate == nil || q.Estimate.Status != "insufficient" || q.Estimate.RemainingMS != nil {
		t.Fatal(q)
	}
	third := submit(t, c, command(b, "sleep 9"))
	waitFor(t, c, third.ID, func(j job.Job) bool { return j.State == job.Running })
	other := command(a, "true")
	other.Workload = "video"
	fourth := submit(t, c, other)
	if fourth.State != job.Queued || fourth.Reason != "pool_full" {
		t.Fatal(fourth)
	}
	rpcError(t, c, "v1.submit", command(b, "true"), "queue_full")
	if got := submit(t, c, r); got.ID != second.ID || !got.Replayed {
		t.Fatal(got)
	}
	var j job.Job
	if err := c.Call("v1.wait", api.WaitParams{ID: second.ID, TimeoutMS: 350}, &j); err != nil || j.State != job.Queued {
		t.Fatal(err, j)
	}
	q := j.Queue
	if q == nil || q.WorkspaceID != queued.Queue.WorkspaceID || q.ElapsedMS < 300 ||
		strings.Join(q.Reasons, ",") != "workspace_busy,pool_full" || j.Reason == nil || *j.Reason != "workspace_busy" ||
		len(q.Holders) != 2 || q.Holders[0].ID != start.ID || q.Holders[1].ID != third.ID || q.Holders[1].Workspace {
		t.Fatal(q)
	}
	data, err := json.Marshal(q)
	if err != nil || strings.Contains(string(data), a) || strings.Contains(string(data), alias) ||
		strings.Contains(string(data), "private-value") || strings.Contains(string(data), "sleep 9") {
		t.Fatal("private workspace or request data in queue")
	}
	var text strings.Builder
	printQueue(&text, j.Pool, q)
	if strings.ContainsAny(text.String(), "\x1b\t") || !strings.Contains(text.String(), `holder\t\x1b[31m`) {
		t.Fatal("unescaped task ID")
	}
	later := waitFor(t, c, fourth.ID, func(j job.Job) bool { return j.State == job.Queued })
	if q := later.Queue; q == nil || q.Position != 2 || q.PoolPosition != 2 || q.WorkspaceID != "" ||
		strings.Join(q.Reasons, ",") != "pool_full" || q.Estimate.Reason != "earlier_jobs" {
		t.Fatal(q)
	}
	if err := os.WriteFile(filepath.Join(a, "source"), []byte("live"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{fourth.ID, start.ID, third.ID} {
		if err := c.Call("v1.cancel", api.StatusParams{ID: id}, &j); err != nil {
			t.Fatal(err)
		}
		if got := waitFor(t, c, id, finished); got.State != job.Cancelled {
			t.Fatal(got)
		}
	}
	j = waitFor(t, c, second.ID, finished)
	if j.State != job.Succeeded || j.Queue != nil || j.WaitMS == nil || *j.WaitMS < 300 {
		t.Fatal(j)
	}
	var out job.LogChunk
	if err := c.Call("v1.logs", api.LogParams{ID: j.ID, Stream: "stdout", Limit: 512}, &out); err != nil || string(out.Data) != "live" {
		t.Fatal(err, out)
	}
	if err := c.Call("v1.cancel", api.StatusParams{ID: j.ID}, &j); err != nil || j.State != job.Succeeded {
		t.Fatal(err, j)
	}
}

func TestTimeoutAndChangedWorkspace(t *testing.T) {
	dir := stateDir(t, twoSlots)
	startServer(t, dir)
	c := connect(t, dir)
	root := t.TempDir()
	r := command(root, "sleep 9 & wait")
	r.Timeout = "11s"
	rpcError(t, c, "v1.submit", r, "invalid_params")
	r.Timeout = "500ms"
	id := submit(t, c, r).ID
	if err := os.Mkdir(filepath.Join(root, "cwd"), 0700); err != nil {
		t.Fatal(err)
	}
	other := command(root, "touch should-not-exist")
	other.CWD = "cwd"
	pending := submit(t, c, other)
	if err := os.Rename(filepath.Join(root, "cwd"), filepath.Join(root, "old")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "cwd"), 0700); err != nil {
		t.Fatal(err)
	}
	if j := waitFor(t, c, id, finished); j.State != job.TimedOut || j.Signal == nil {
		t.Fatal(j)
	}
	if j := waitFor(t, c, pending.ID, finished); j.State != job.Failed || j.Reason == nil || *j.Reason != "workspace_changed" {
		t.Fatal(j)
	}
}

func TestBundlePublication(t *testing.T) {
	dir := stateDir(t, twoSlots+`[artifacts]
retention = "1500ms"
quota-bytes = 8
`)
	startServer(t, dir)
	c := connect(t, dir)
	root := t.TempDir()
	build := command(root, "printf app >app.apk; printf test >test.apk")
	build.Artifacts = []string{"app.apk", "test.apk"}
	j := waitFor(t, c, submit(t, c, build).ID, finished)
	if j.State != job.Succeeded || len(j.Artifacts) != 2 {
		t.Fatal(j)
	}
	for _, test := range []struct{ script, reason string }{
		{"printf old >app.apk; printf new >test.apk", "artifact_quota_exceeded"},
		{"rm test.apk", "artifact_missing"},
		{"ln -s /etc/hosts test.apk", "artifact_missing"},
	} {
		r := command(root, test.script)
		r.Artifacts = build.Artifacts
		failed := waitFor(t, c, submit(t, c, r).ID, finished)
		if failed.State != job.Failed || failed.ExitCode == nil || *failed.ExitCode != 0 || failed.Reason == nil || *failed.Reason != test.reason || len(failed.Artifacts) > 0 {
			t.Fatal(failed)
		}
	}
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if r := submit(t, c, build); !r.Replayed || r.ID != j.ID {
		t.Fatal(r)
	}
	dest := t.TempDir()
	for i, a := range j.Artifacts {
		p := api.ArtifactParams{ID: a.ID, Destination: filepath.Join(dest, a.Name)}
		var reply job.Artifact
		if err := c.Call("v1.artifact", p, &reply); err != nil || reply != a {
			t.Fatal(err, reply)
		}
		bytes, err := os.ReadFile(p.Destination)
		if err != nil || string(bytes) != []string{"app", "test"}[i] {
			t.Fatal(err, string(bytes))
		}
		rpcError(t, c, "v1.artifact", p, "invalid_params")
	}
	time.Sleep(time.Until(time.UnixMilli(j.Artifacts[0].ExpiresAt)) + 10*time.Millisecond)
	rpcError(t, c, "v1.artifact", api.ArtifactParams{ID: j.Artifacts[0].ID, Destination: filepath.Join(dest, "late")}, "artifact_expired")
	build.RequestID = "after-expiry"
	build.Root = dest
	if j = waitFor(t, c, submit(t, c, build).ID, finished); j.State != job.Succeeded {
		t.Fatal(j)
	}
}

// Race two distinct agents for one remaining slot, then race cancellation
// against the child's normal exit. Neither outcome may free the slot twice.
func TestLastSlotAndCancellation(t *testing.T) {
	dir := stateDir(t, twoSlots)
	startServer(t, dir)
	c := connect(t, dir)
	fixed := submit(t, c, command(dir, "sleep 9"))
	waitFor(t, c, fixed.ID, func(j job.Job) bool { return j.State == job.Running })
	start := make(chan struct{})
	type response struct {
		job.Receipt
		root string
		err  error
	}
	out := make(chan response, 2)
	for range 2 {
		client := connect(t, dir)
		root := t.TempDir()
		req := command(root, "while [ ! -f finish ]; do sleep 0.01; done")
		go func() {
			var r response
			r.root = root
			<-start
			r.err = client.Call("v1.submit", req, &r.Receipt)
			out <- r
		}()
	}
	close(start)
	a, b := <-out, <-out
	if a.State == job.Queued {
		a, b = b, a
	}
	if a.err != nil || b.err != nil || a.ID == b.ID || a.State == job.Queued || b.State != job.Queued || b.Reason != "pool_full" {
		t.Fatalf("competing submissions: %+v %+v", a, b)
	}
	waitFor(t, c, a.ID, func(j job.Job) bool { return j.State == job.Running })
	last := submit(t, c, command(t.TempDir(), "true"))
	cancel := connect(t, dir)
	done := make(chan error, 1)
	go func() { done <- cancel.Call("v1.cancel", api.StatusParams{ID: a.ID}, new(job.Job)) }()
	if err := os.WriteFile(filepath.Join(a.root, "finish"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	terminal := waitFor(t, c, a.ID, finished)
	if terminal.State != job.Succeeded && terminal.State != job.Cancelled {
		t.Fatal(terminal)
	}
	var again job.Job
	if err := c.Call("v1.cancel", api.StatusParams{ID: a.ID}, &again); err != nil || again.State != terminal.State {
		t.Fatal(err, again)
	}
	waitFor(t, c, b.ID, func(j job.Job) bool { return j.State == job.Running })
	var queued job.Job
	if err := c.Call("v1.status", api.StatusParams{ID: last.ID}, &queued); err != nil || queued.State != job.Queued {
		t.Fatal(err, queued)
	}
	if err := os.WriteFile(filepath.Join(b.root, "finish"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if j := waitFor(t, c, last.ID, finished); j.State != job.Succeeded {
		t.Fatal(j)
	}
}

func TestReserveUntilLastProcessExits(t *testing.T) {
	dir := stateDir(t, twoSlots)
	startServer(t, dir)
	c := connect(t, dir)
	root := t.TempDir()
	first := submit(t, c, command(root, "sleep 3 </dev/null >/dev/null 2>&1 &"))
	j := waitFor(t, c, first.ID, func(j job.Job) bool { return j.Finished != nil })
	if !j.CleanupPending || j.State != job.Failed || j.Reason == nil || *j.Reason != "process_cleanup_pending" {
		t.Fatal(j)
	}
	next := submit(t, c, command(root, "true"))
	if next.State != job.Queued || next.Reason != "workspace_busy" {
		t.Fatal(next)
	}
	waitFor(t, c, first.ID, finished)
	if j := waitFor(t, c, next.ID, finished); j.State != job.Succeeded {
		t.Fatal(j)
	}
}

func TestQueuePayloadBudget(t *testing.T) {
	dir := stateDir(t, strings.Replace(twoSlots, "queue-limit = 2", "queue-limit = 64", 1))
	startServer(t, dir)
	c := connect(t, dir)
	blocker := submit(t, c, command(dir, "sleep 9"))
	waitFor(t, c, blocker.ID, func(j job.Job) bool { return j.State == job.Running })
	large := command(dir, "true")
	large.Env = map[string]string{"DEMO_PAYLOAD": strings.Repeat("x", 200<<10)}
	var pending []job.Receipt
	for range 20 {
		large.RequestID = job.ID("req")
		r := submit(t, c, large)
		if r.State != job.Queued {
			t.Fatal(r)
		}
		pending = append(pending, r)
	}
	large.RequestID = job.ID("req")
	rpcError(t, c, "v1.submit", large, "queue_full")
	if err := c.Call("v1.cancel", api.StatusParams{ID: pending[0].ID}, new(job.Job)); err != nil {
		t.Fatal(err)
	}
	if r := submit(t, c, large); r.State != job.Queued {
		t.Fatal(r)
	}
}

func TestExtendedClientWait(t *testing.T) {
	dir := stateDir(t, "[pools.compute]\ncapacity=1\n[workloads.build]\npool='compute'\n")
	startServer(t, dir)
	c := connect(t, dir)
	r := submit(t, c, command(dir, "sleep 9"))
	for _, p := range []api.WaitParams{{ID: r.ID, TimeoutMS: 45001}, {ID: r.ID, TimeoutMS: 0}, {ID: r.ID, AcquireID: "other", TimeoutMS: 100}} {
		if _, err := c.WaitJob(p); err == nil {
			t.Fatal("accepted invalid wait", p)
		}
	}
	raw, err := c.WaitJob(api.WaitParams{ID: r.ID, TimeoutMS: 20000})
	if err != nil {
		t.Fatal(err)
	}
	var result job.Job
	if err := json.Unmarshal(raw, &result); err != nil || result.State != job.Succeeded || result.ID != r.ID {
		t.Fatal(err, result)
	}
}
