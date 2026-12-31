package coordinator

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"resourcebroker/internal/job"
	"resourcebroker/internal/scheduler"
)

// This projection follows committed reservations. Admission still uses the
// database, including when a release fails or a process survives recovery.
type reservation struct {
	task, pool, root string
	since            time.Time
	key              [32]byte
	cleanup          bool
}

type waitSample struct {
	key [32]byte
	ms  int64
}

type waitHistory struct {
	holders map[string]*reservation
	salt    string
	samples []waitSample
	next    int
}

func (w *waitHistory) init() {
	*w = waitHistory{holders: make(map[string]*reservation), salt: job.ID("workspace")}
}

func waitKey(p *pending) [32]byte {
	// Ignore retries, user task labels and path aliases. Use the original
	// request before any targets are injected and never retain its contents.
	r := p.request
	r.RequestID, r.TaskID = "", ""
	r.Root, r.CWD = p.workspace.Root, p.workspace.CWD
	if r.LeaseID != "" {
		r.LeaseID = "leased"
	}
	data, _ := json.Marshal(struct {
		Pool    string
		Request job.SubmitRequest
	}{p.claim.Pool, r})
	return sha256.Sum256(data)
}

func (w *waitHistory) hold(p *pending) {
	w.holders[p.id] = &reservation{task: p.request.TaskID, pool: p.claim.Pool, root: p.claim.Root,
		since: time.Now(), key: waitKey(p)}
}

func (w *waitHistory) release(id string, success bool) {
	h := w.holders[id]
	delete(w.holders, id)
	if !success || h == nil || h.since.IsZero() {
		return
	}
	const limit = 512
	s := waitSample{h.key, time.Since(h.since).Milliseconds()}
	if len(w.samples) < limit {
		w.samples = append(w.samples, s)
	} else {
		w.samples[w.next] = s
		w.next = (w.next + 1) % limit
	}
}

func (w *waitHistory) workspaceID(root string) string {
	sum := sha256.Sum256([]byte(w.salt + root))
	return "root_" + hex.EncodeToString(sum[:12])
}

func (c *Coordinator) explainQueue(jobs []job.Job, detail bool) {
	var wanted map[string]*job.Job
	for i := range jobs {
		if jobs[i].State != job.Queued {
			continue
		}
		if wanted == nil {
			wanted = make(map[string]*job.Job)
		}
		wanted[jobs[i].ID] = &jobs[i]
	}
	if len(wanted) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	usage := scheduler.Empty()
	for _, h := range c.delays.holders {
		usage.Hold(scheduler.Claim{Pool: h.pool, Root: h.root})
	}
	positions, ahead := map[string]int{}, map[string]bool{}
	for i, p := range c.queue {
		pool, root := p.claim.Pool, p.claim.Root
		positions[pool]++
		if j := wanted[p.id]; j != nil {
			snapshot := c.poolSnapshot(pool, usage)
			q := &job.QueueInfo{Position: i + 1, PoolPosition: positions[pool], Used: snapshot.Used,
				Capacity: snapshot.Capacity, ElapsedMS: max(0, now.UnixMilli()-j.Accepted),
				Reasons: []string{}}
			if root != "" {
				q.WorkspaceID = c.delays.workspaceID(root)
			}
			if usage.WorkspaceBusy(root) {
				q.Reasons = append(q.Reasons, "workspace_busy")
			}
			if d := c.policy.Decide(pool, snapshot); d.State != scheduler.Admit {
				q.Reasons = append(q.Reasons, d.Reason)
			}
			if p.diskWait != nil {
				j.Disk = p.diskWait
				q.Reasons = append(q.Reasons, p.diskWait.Reason)
			}
			guard := c.guardView.Load()
			if reason := guard.Blocker(); reason != "" {
				q.Reasons = append(q.Reasons, reason)
			}
			if !p.ramBy.IsZero() && strings.HasPrefix(p.reason, "ram_") {
				q.Reasons = append(q.Reasons, p.reason)
			}
			// A holder can change after the page read. Take the primary
			// reason and all concurrent blockers from the same snapshot.
			if len(q.Reasons) > 0 {
				j.Reason = &q.Reasons[0]
			} else if j.Reason != nil && (*j.Reason == "memory_pressure" || *j.Reason == "swap_activity") {
				j.Reason = nil
			}
			if detail {
				j.Guard = guard
				c.delays.details(q, pool, root, ahead[root], now)
				if guard.Blocker() != "" {
					q.Estimate = &job.WaitEstimate{Status: "insufficient", Reason: guard.Reason}
				}
				if j.Disk != nil {
					q.Estimate = &job.WaitEstimate{Status: "insufficient", Reason: j.Disk.Reason}
				} else if !p.ramBy.IsZero() {
					q.Estimate = &job.WaitEstimate{Status: "insufficient", Reason: "ram_pending"}
				}
			}
			j.Queue = q
		}
		if root != "" {
			ahead[root] = true
		}
	}
}

func (w *waitHistory) details(q *job.QueueInfo, pool, root string, earlierRoot bool, now time.Time) {
	need := max(0, q.Used-q.Capacity+1)
	var required *reservation
	var others []*reservation
	for id, h := range w.holders {
		conflict := root != "" && h.root == root
		if h.pool != pool && !conflict {
			continue
		}
		q.Holders = append(q.Holders, job.QueueHolder{ID: id, TaskID: h.task, Pool: h.pool, Workspace: conflict, CleanupPending: h.cleanup})
		if conflict {
			required = h
			if h.pool == pool && need > 0 {
				need--
			}
		} else {
			others = append(others, h)
		}
	}
	slices.SortFunc(q.Holders, func(a, b job.QueueHolder) int {
		if a.Workspace != b.Workspace {
			if a.Workspace {
				return -1
			}
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})
	q.Estimate = &job.WaitEstimate{Status: "insufficient"}
	if q.PoolPosition > 1 || earlierRoot {
		q.Estimate.Reason = "earlier_jobs"
		return
	}
	if required == nil && need == 0 {
		q.Estimate.Reason = "no_blocker"
		return
	}
	if need == 0 {
		others = nil
	}
	if required != nil {
		others = append(others, required)
	}
	w.estimate(q.Estimate, others, required, need, now)
}

// With no earlier competitors, a start requires the root holder (if any)
// and enough other slots. A capacity reduction can require several releases.
func (w *waitHistory) estimate(e *job.WaitEstimate, candidates []*reservation, root *reservation, need int, now time.Time) {
	matches := make(map[[32]byte][]int64)
	for _, h := range candidates {
		if h.cleanup || h.since.IsZero() {
			e.Reason = "cleanup_pending"
			return
		}
		matches[h.key] = nil
	}
	for _, s := range w.samples {
		if values, ok := matches[s.key]; ok {
			matches[s.key] = append(values, s.ms)
		}
	}
	for _, values := range matches {
		slices.Sort(values)
	}
	e.Samples = len(w.samples)
	var remaining int64
	var slots []int64
	for _, h := range candidates {
		held := now.Sub(h.since).Milliseconds()
		times := matches[h.key]
		first, _ := slices.BinarySearch(times, held+1)
		times = times[first:]
		n := len(times)
		e.Samples = min(e.Samples, n)
		if n < 3 {
			continue
		}
		left, right := times[(n-1)/2], times[n/2]
		ms := left + (right-left)/2 - held
		if h == root {
			remaining = ms
		} else {
			slots = append(slots, ms)
		}
	}
	if e.Samples < 3 || len(slots) < need {
		e.Reason = "history_short"
		return
	}
	if need > 0 {
		slices.Sort(slots)
		remaining = max(remaining, slots[need-1])
	}
	e.Status = "estimated"
	e.RemainingMS = &remaining
}
