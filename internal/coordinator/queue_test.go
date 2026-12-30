package coordinator

import (
	"slices"
	"testing"
	"time"

	"resourcebroker/internal/config"
	"resourcebroker/internal/job"
	"resourcebroker/internal/scheduler"
)

func TestWaitKey(t *testing.T) {
	item := pending{workspace: job.Workspace{Root: "root", CWD: "cwd"},
		claim:   scheduler.Claim{Pool: "shared"},
		request: job.SubmitRequest{Workload: "build", Root: "/original", CWD: ".", Argv: []string{"tool", "check"}}}
	want := waitKey(&item)
	item.request.TaskID, item.request.RequestID, item.request.Root = "other", "retry", "/alias"
	if waitKey(&item) != want {
		t.Fatal("aliases and user labels must not split comparable runs")
	}
	for _, change := range []func(*pending){
		func(p *pending) { p.workspace.Root = "replaced" },
		func(p *pending) { p.workspace.CWD = "subdir" },
		func(p *pending) { p.request.Temperature = "cold" },
		func(p *pending) { p.request.Artifacts = []string{"out"} },
		func(p *pending) { p.request.Env = map[string]string{"S": "value"} },
		func(p *pending) { p.request.Argv = []string{"tool", "publish"} },
		func(p *pending) { p.request.LeaseID = "private" },
		func(p *pending) { p.request.Workload = "video" },
		func(p *pending) { p.claim.Pool = "other" },
	} {
		copy := item
		change(&copy)
		if waitKey(&copy) == want {
			t.Fatal("unrelated cohort")
		}
	}
}

func TestWaitRetention(t *testing.T) {
	var w waitHistory
	w.init()
	p := &pending{id: "active", request: job.SubmitRequest{TaskID: "public"}}
	w.hold(p)
	w.release(p.id, false)
	w.release("missing", true)
	if len(w.samples) != 0 || len(w.holders) != 0 {
		t.Fatal("failed run recorded")
	}
	for i := range 515 {
		h := &reservation{since: time.Now().Add(-time.Second)}
		h.key[0], h.key[1] = byte(i), byte(i>>8)
		w.holders[p.id] = h
		w.release(p.id, true)
	}
	if len(w.samples) != 512 || w.next != 3 || w.samples[2].key[0] != 2 || w.samples[2].key[1] != 2 {
		t.Fatal("history is not bounded")
	}
	w.init()
	if len(w.samples) != 0 {
		t.Fatal("history survived restart")
	}
}

func TestRemainingWait(t *testing.T) {
	now := time.Now()
	var w waitHistory
	w.init()
	add := func(id, root string, duration int64) {
		h := &reservation{task: id, pool: "compute", root: root, since: now.Add(-100 * time.Millisecond)}
		h.key[0] = id[0]
		w.holders[id] = h
		for _, n := range []int64{50, duration - 10, duration, duration + 10} {
			w.samples = append(w.samples, waitSample{h.key, n})
		}
	}
	add("a", "first", 300)
	add("b", "second", 500)
	add("c", "third", 700)
	check := func(capacity int, root string, prior bool, want int64, reason string) {
		t.Helper()
		q := &job.QueueInfo{Used: 3, Capacity: capacity, PoolPosition: 1}
		w.details(q, "compute", root, prior, now)
		e := q.Estimate
		if len(q.Holders) != 3 {
			t.Fatal("missing reservations", q.Holders)
		}
		if reason != "" {
			if e.Status != "insufficient" || e.Reason != reason || e.RemainingMS != nil {
				t.Fatalf("%+v", e)
			}
		} else if e.Status != "estimated" || e.Samples != 3 || e.RemainingMS == nil || *e.RemainingMS != want {
			t.Fatalf("want %d got %+v", want, e)
		}
	}
	check(3, "", false, 200, "")      // earliest slot
	check(2, "", false, 400, "")      // capacity reduced, two releases
	check(1, "first", false, 600, "") // root alone is not enough
	check(3, "third", false, 600, "") // releasing the root also frees a slot
	check(4, "third", false, 600, "")
	check(2, "first", true, 0, "earlier_jobs")
	w.holders["b"].cleanup = true
	check(2, "", false, 0, "cleanup_pending")
	check(3, "third", false, 600, "") // B cannot delay this mandatory release
	w.holders["b"].cleanup = false
	now = now.Add(200 * time.Millisecond)
	check(3, "", false, 0, "history_short")
}

func TestQueueSnapshot(t *testing.T) {
	c := Coordinator{policy: scheduler.Concurrency{}}
	c.delays.init()
	c.profile.Pools = map[string]config.Pool{"old": {Capacity: 1}, "new": {Capacity: 1}}
	c.delays.holders["one"] = &reservation{pool: "old", task: "owner", root: "internal-root", cleanup: true}
	c.delays.holders["two"] = &reservation{pool: "new", since: time.Now()}
	c.queue = []*pending{
		{id: "earlier", claim: scheduler.Claim{Pool: "old"}},
		{id: "test", claim: scheduler.Claim{Pool: "new", Root: "internal-root"}},
	}
	page := []job.Job{{ID: "test", State: job.Queued, Accepted: time.Now().Add(-time.Second).UnixMilli()}}
	c.explainQueue(page, true)
	q := page[0].Queue
	if q == nil || q.Position != 2 || q.PoolPosition != 1 || q.ElapsedMS < 1000 || q.Used != 1 || q.Capacity != 1 ||
		q.Estimate.Reason != "cleanup_pending" || !slices.Equal(q.Reasons, []string{"workspace_busy", "pool_full"}) ||
		q.WorkspaceID == "" || len(q.Holders) != 2 || q.Holders[0].ID != "one" || !q.Holders[0].Workspace ||
		q.Holders[0].Pool != "old" || !q.Holders[0].CleanupPending || q.Holders[1].Workspace {
		t.Fatal(q)
	}
	c.delays.release("one", false)
	c.explainQueue(page, false)
	next := page[0].Queue
	if next.WorkspaceID != q.WorkspaceID || next.Estimate != nil || next.Holders != nil ||
		!slices.Equal(next.Reasons, []string{"pool_full"}) || len(q.Holders) != 2 {
		t.Fatal("stale snapshot or repeated detail", next)
	}
}

type fixedQuota scheduler.Decision[scheduler.Slot]

func (d fixedQuota) Decide(string, scheduler.PoolSnapshot) scheduler.Decision[scheduler.Slot] {
	return scheduler.Decision[scheduler.Slot](d)
}

func TestQuotaDecisionWithoutReservation(t *testing.T) {
	// With no holders the built-in policy would start both commands.
	c, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for _, d := range []fixedQuota{
		{State: scheduler.Reject, Reason: "test_reject"},
		{State: scheduler.Wait, Reason: "test_wait"},
	} {
		c.mu.Lock()
		c.policy = d
		c.mu.Unlock()
		r, err := c.Submit(command(t, "/usr/bin/true"))
		if err != nil || r.Reason != d.Reason {
			t.Fatal(r, err)
		}
		j, err := c.Status(r.ID)
		if err != nil || j.Started != nil || j.Reason == nil || *j.Reason != d.Reason {
			t.Fatal(j, err)
		}
		if d.State == scheduler.Reject {
			if j.State != job.Failed || j.Queue != nil {
				t.Fatal(j)
			}
		} else if j.State != job.Queued || j.Queue == nil || j.Queue.Used != 0 ||
			!slices.Equal(j.Queue.Reasons, []string{d.Reason}) {
			t.Fatal(j)
		}
	}
	if u, err := c.db.Usage(); err != nil || len(u.Pools)+len(u.Roots) != 0 {
		t.Fatal(u, err)
	}
}
