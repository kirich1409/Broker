package coordinator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"resourcebroker/internal/artifacts"
	"resourcebroker/internal/config"
	"resourcebroker/internal/disk"
	"resourcebroker/internal/executor"
	"resourcebroker/internal/host"
	"resourcebroker/internal/job"
	"resourcebroker/internal/leases"
	"resourcebroker/internal/memorybudget"
	"resourcebroker/internal/scheduler"
	"resourcebroker/internal/store"
)

type pending struct {
	diskWait                 *disk.Wait
	ramBy                    time.Time
	memory                   bool
	unpin                    func()
	id, reason               string
	request                  job.SubmitRequest
	workspace                job.Workspace
	claim                    scheduler.Claim
	timeout, retention, logs time.Duration
}

type cleanup struct {
	group int
	unpin func()
}

type Coordinator struct {
	space           *disk.Guard
	diskRetry       chan struct{}
	ramRetry        chan struct{}
	experimentalRAM bool
	forecastBudget  time.Duration

	hostSample   atomic.Pointer[host.Sample]
	guard        host.Guard
	guardEnabled atomic.Bool
	guardView    atomic.Pointer[host.GuardView]
	guardTimer   *time.Timer
	cleanup      map[string]cleanup
	retry        chan struct{}
	queueBytes   int
	revision     int64
	started      time.Time
	configIssue  string
	Leases       *leases.Manager
	dir          string
	db           *store.Store
	vault        *artifacts.Vault
	work         sync.WaitGroup
	// Only the coordinator admits, cancels and releases jobs. External
	// processes, waiters and file copies run outside this critical section.
	mu      sync.Mutex
	profile config.Profile
	policy  scheduler.QuotaPolicy
	queue   []*pending
	delays  waitHistory
	active  map[string]context.CancelFunc
	changed chan struct{}
	stopped chan struct{}
	closing bool
	waiters chan struct{}
}

func Open(dir string) (*Coordinator, error) { return open(dir, nil, host.Observe) }

// OpenExperimental is restricted to a separate, incompatible fixture profile.
func OpenExperimental(dir string, ram memorybudget.Config) (*Coordinator, error) {
	return open(dir, &ram, host.Observe)
}

// OpenWithObserver injects the host stream for isolated acceptance runs.
func OpenWithObserver(dir string, observe func(<-chan struct{}, func() bool, func(*host.Sample))) (*Coordinator, error) {
	return open(dir, nil, observe)
}

func open(dir string, ram *memorybudget.Config, observe func(<-chan struct{}, func() bool, func(*host.Sample))) (*Coordinator, error) {
	cfg, err := config.Read(dir)
	if err != nil {
		return nil, err
	}
	var db *store.Store
	if ram == nil {
		db, err = store.Open(dir)
	} else {
		db, err = store.OpenExperimental(dir, *ram)
	}
	if err != nil {
		return nil, err
	}
	c := &Coordinator{forecastBudget: 25 * time.Millisecond, dir: dir, cleanup: map[string]cleanup{}, retry: make(chan struct{}, 1), started: time.Now(), revision: time.Now().UnixMicro(), db: db, profile: cfg, active: map[string]context.CancelFunc{}, changed: make(chan struct{}), stopped: make(chan struct{}), waiters: make(chan struct{}, 12)}
	c.space = disk.NewGuard()
	c.diskRetry = make(chan struct{}, 1)
	c.policy = scheduler.Concurrency{}
	c.ramRetry = make(chan struct{}, 1)
	c.experimentalRAM = ram != nil
	c.delays.init()
	if err = c.recover(); err == nil {
		c.vault, err = artifacts.Open(dir, db, cfg.Artifacts.QuotaBytes)
	}
	if err == nil {
		c.Leases, err = leases.Open(dir, cfg, db, c.space)
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	c.configureGuard(cfg.Guard)
	c.work.Add(2)
	go func() {
		defer c.work.Done()
		observe(c.stopped, c.guardEnabled.Load, c.publishHost)
	}()
	go c.maintenance()
	return c, nil
}

func (c *Coordinator) recover() error {
	tasks, err := c.db.Unreleased()
	if err != nil {
		return err
	}
	for _, t := range tasks {
		reason := "broker_restart"
		if err = c.db.Finish(t.ID, job.Interrupted, job.Outcome{Reason: &reason}, nil, config.Duration(c.profile.Logs.Retention)); err != nil {
			return err
		}
		if err = executor.Recover(t.Process); err != nil {
			c.delays.holders[t.ID] = &reservation{task: t.TaskID, pool: t.Pool, root: t.Root, cleanup: true}
			c.awaitCleanup(t.ID, t.Process.PGID, nil, err)
			continue
		}
		if err = c.db.Release(t.ID); err != nil {
			return err
		}
	}
	return nil
}

func (c *Coordinator) maintenance() {
	defer c.work.Done()
	var observations store.MemoryCursor
	var diskTick <-chan time.Time
	var ramTick <-chan time.Time
	timer := time.NewTicker(time.Minute)
	defer timer.Stop()
	for {
		select {
		case <-c.stopped:
			return
		case <-c.retry:
			select {
			case <-c.stopped:
				return
			case <-time.After(time.Second):
			}
			c.retryCleanup()
		case <-c.diskRetry:
			if diskTick == nil {
				diskTick = time.After(disk.Interval)
			}
		case <-diskTick:
			diskTick = nil
			c.mu.Lock()
			if err := c.scheduleLocked(); err != nil {
				log.Printf("disk admission: %v", err)
				diskTick = time.After(disk.Interval)
			}
			c.mu.Unlock()
		case <-c.ramRetry:
			if ramTick == nil {
				ramTick = time.After(250 * time.Millisecond)
			}
		case <-ramTick:
			ramTick = nil
			c.mu.Lock()
			if err := c.scheduleLocked(); err != nil {
				log.Printf("RAM admission: %v", err)
				c.retryRAM()
			}
			c.mu.Unlock()
		case <-c.Leases.Events():
			c.mu.Lock()
			if err := c.scheduleLocked(); err != nil {
				log.Printf("lease change: %v", err)
			}
			c.mu.Unlock()
		case <-timer.C:
			c.reload()
			if err := c.db.PruneMemory(time.Now(), &observations); err != nil {
				log.Printf("memory retention: %v", err)
			}
			if err := c.vault.Collect(); err != nil {
				log.Printf("retention: %v", err)
			}
		}
	}
}

func (c *Coordinator) notifyLocked() { c.revision++; close(c.changed); c.changed = make(chan struct{}) }

// Stop prevents admission even while a long-lived API handler drains.
func (c *Coordinator) Stop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopLocked()
}

// Diagnose compares the loaded profile without reloading it or querying drivers.
func (c *Coordinator) Diagnose() (bool, leases.ProviderHealth) {
	_, version, err := config.Snapshot(c.dir)
	if version == "" {
		version = "default"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return err == nil && c.profile.Version == version, c.Leases.Health()
}

// Service checks both admission paths in their normal lock order. Holders
// include jobs persisting their result or waiting for process group cleanup.
func (c *Coordinator) Service(shutdown bool) (int, int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return 0, 0, job.ErrBusy
	}
	jobs := len(c.queue) + max(len(c.delays.holders), len(c.active)+len(c.cleanup))
	pending := c.Leases.Pending(shutdown && jobs == 0)
	if shutdown {
		if jobs != 0 || pending != 0 {
			return jobs, pending, fmt.Errorf("%w: %d outstanding jobs, %d outstanding leases; finish or cancel them first", job.ErrBusy, jobs, pending)
		}
		c.stopLocked()
	}
	return jobs, pending, nil
}

func (c *Coordinator) stopLocked() {
	if c.closing {
		return
	}
	c.closing = true
	if c.guardTimer != nil {
		c.guardTimer.Stop()
	}
	close(c.stopped)
	c.Leases.Stop()
	for _, cancel := range c.active {
		cancel()
	}
	c.notifyLocked()
}

func (c *Coordinator) Close() error {
	c.Stop()
	c.work.Wait()
	c.Leases.Close()
	return c.db.Close()
}

func (c *Coordinator) Submit(req job.SubmitRequest) (job.Receipt, error) {
	digest, err := req.Normalize()
	if err != nil {
		return job.Receipt{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	r, err := c.db.Replay(req.RequestID, digest)
	if err != nil || r.Replayed {
		return r, err
	}
	if c.closing {
		return r, job.ErrBusy
	}
	w, ok := c.profile.Workloads[req.Workload]
	if !ok {
		return r, fmt.Errorf("%w: unknown workload", job.ErrInvalid)
	}
	timeout, err := c.profile.Execution(req.Timeout)
	if err != nil {
		return r, fmt.Errorf("%w: %v", job.ErrInvalid, err)
	}
	if req.LeaseID != "" {
		if _, err = c.Leases.Access(req.LeaseID); err != nil {
			return r, err
		}
	}
	if len(c.queue) >= c.profile.Admission.QueueLimit || c.queueBytes+req.Footprint() > 4<<20 {
		return r, job.ErrQueueFull
	}
	if err := disk.CheckQueue(c.dir); err != nil {
		return r, err
	}
	resolved, ids, err := req.Resolve()
	if err != nil {
		return r, err
	}
	claim := scheduler.Claim{Pool: w.Pool}
	if req.Workload == "build" {
		claim.Root = ids.Root
	}
	r, err = c.db.Enqueue(resolved, digest, claim, timeout)
	if err != nil {
		return r, err
	}
	p := &pending{id: r.ID, request: req, workspace: ids, claim: claim, timeout: timeout, retention: config.Duration(c.profile.Artifacts.Retention), logs: config.Duration(c.profile.Logs.Retention)}
	c.queue = append(c.queue, p)
	c.queueBytes += req.Footprint()
	if err = c.scheduleLocked(); err != nil {
		return r, err
	}
	return c.receipt(r.ID)
}

func (c *Coordinator) receipt(id string) (job.Receipt, error) {
	j, err := c.db.Status(id)
	r := job.Receipt{ID: id, State: j.State}
	if j.Reason != nil {
		r.Reason = *j.Reason
	}
	return r, err
}

func (c *Coordinator) finishQueued(p *pending, state job.State, reason string) error {
	return c.db.Finish(p.id, state, job.Outcome{Reason: &reason}, nil, p.logs)
}

func (c *Coordinator) forecast(p *pending, blocked string, usage scheduler.Usage) {
	if !c.profile.Telemetry.Memory {
		return
	}
	var other int
	for _, used := range usage.Pools {
		other += used
	}
	missing := c.Leases.MemoryIncomplete()
	ctx, cancel := context.WithTimeout(context.Background(), c.forecastBudget)
	defer cancel()
	c.db.Forecast(ctx, p.id, blocked, p.workspace, p.request, other, missing)
}

func (c *Coordinator) poolSnapshot(pool string, usage scheduler.Usage) scheduler.PoolSnapshot {
	return scheduler.PoolSnapshot{Used: usage.Pools[pool], Capacity: c.profile.Pools[pool].Capacity}
}

func (c *Coordinator) scheduleLocked() error {
	c.notifyLocked()
	if c.closing || len(c.queue) == 0 {
		return nil
	}
	usage, err := c.db.Usage()
	if err != nil {
		return err
	}
	for i := 0; i < len(c.queue); {
		p := c.queue[i]
		if !p.ramBy.IsZero() {
			if !time.Now().Before(p.ramBy) {
				if err := c.finishQueued(p, job.Failed, "ram_timeout"); err != nil {
					return err
				}
				c.remove(i)
				continue
			}
			c.retryRAM()
		}
		if p.request.LeaseID != "" {
			if _, err := c.Leases.Access(p.request.LeaseID); err != nil {
				if err := c.finishQueued(p, job.Failed, "lease_inactive"); err != nil {
					return err
				}
				c.remove(i)
				continue
			}
		}
		pool := c.poolSnapshot(p.claim.Pool, usage)
		decision := c.policy.Decide(p.claim.Pool, pool)
		var reason string
		switch {
		case usage.WorkspaceBusy(p.claim.Root):
			reason = "workspace_busy"
		case decision.State == scheduler.Reject:
			if err := c.finishQueued(p, job.Failed, decision.Reason); err != nil {
				return err
			}
			c.remove(i)
			continue
		case decision.State == scheduler.Wait && decision.Reason != "":
			reason = decision.Reason
		case decision.State == scheduler.Admit && decision.Grant.Pool == p.claim.Pool &&
			decision.Grant.Capacity == pool.Capacity:
			reason = c.guardView.Load().Blocker()
		default:
			return errors.New("invalid slot decision")
		}
		p.diskWait = nil
		var req job.SubmitRequest
		if reason == "" {
			var ids job.Workspace
			req, ids, err = p.request.Resolve()
			if err != nil || ids != p.workspace {
				if err := c.finishQueued(p, job.Failed, "workspace_changed"); err != nil {
					return err
				}
				c.remove(i)
				continue
			}
			targets := []disk.Target{{Role: "state", Path: c.dir}, {Role: "workspace", Path: req.CWD}}
			if len(req.Artifacts) > 0 {
				targets = append(targets, disk.Target{Role: "artifacts", Path: filepath.Join(c.dir, "artifacts")})
			}
			p.diskWait = c.space.Check(c.profile.Admission.DiskMinimum, targets...)
			if p.diskWait != nil {
				reason = p.diskWait.Reason
				select {
				case c.diskRetry <- struct{}{}:
				default:
				}
			}
		}
		if reason != "" {
			if reason != p.reason {
				if err := c.db.Waiting(p.id, reason); err != nil {
					return err
				}
				if p.reason == "" && (reason == "pool_full" || reason == "workspace_busy") {
					c.forecast(p, reason, usage)
				}
				p.reason = reason
			}
			i++
			continue
		}
		ctx, cancel := context.WithCancelCause(context.Background())
		d, e := c.claim(p, &req, decision.Grant.Capacity, cancel)
		if e != nil || d.State != "start" {
			cancel(e)
			if errors.Is(e, job.ErrLease) {
				if e = c.finishQueued(p, job.Failed, "lease_inactive"); e != nil {
					return e
				}
				c.remove(i)
				continue
			}
			if e != nil {
				return e
			}
			reason := "ram_" + d.Reason
			if d.State == "wait" {
				c.retryRAM()
				if reason != p.reason {
					if err := c.db.Waiting(p.id, reason); err != nil {
						return err
					}
					p.reason = reason
				}
				i++
				continue
			}
			if e = c.finishQueued(p, job.Failed, reason); e != nil {
				return e
			}
			c.remove(i)
			continue
		}
		c.delays.hold(p)
		p.memory = c.profile.Telemetry.Memory
		c.forecast(p, "", usage)
		usage.Hold(p.claim)
		c.active[p.id] = func() { cancel(context.Canceled) }
		c.work.Add(1)
		go c.run(ctx, p, req)
		c.remove(i)
	}
	return nil
}

func (c *Coordinator) retryRAM() {
	select {
	case c.ramRetry <- struct{}{}:
	default:
	}
}

// Lock order: coordinator, optional lease pin, node admission, SQLite.
// The ordinary path keeps its existing pin and reserve protocol.
func (c *Coordinator) claim(p *pending, req *job.SubmitRequest, limit int, cancel context.CancelCauseFunc) (memorybudget.Decision, error) {
	d := memorybudget.Decision{State: "start"}
	var err error
	var targets []leases.Target
	if c.experimentalRAM {
		if p.ramBy.IsZero() {
			p.ramBy = time.Now().Add(time.Duration(memorybudget.TimeoutMS) * time.Millisecond)
		}
		if req.LeaseID == "" {
			d, err = c.db.AdmitCommand(p.id, req.Workload, limit, nil, p.ramBy)
		} else {
			deferred := errors.New("RAM admission deferred")
			targets, p.unpin, err = c.Leases.PinIf(req.LeaseID, p.id, cancel, func(pin leases.Record, expires time.Time) error {
				var e error
				by := p.ramBy
				if !expires.IsZero() && expires.Before(by) {
					by = expires
				}
				d, e = c.db.AdmitCommand(p.id, req.Workload, limit, &pin, by)
				if d.State == "unavailable" && by == expires {
					return job.ErrLease
				}
				if e == nil && d.State != "start" {
					return deferred
				}
				return e
			})
			if err == deferred {
				return d, nil
			}
		}
		if err != nil {
			c.retryRAM()
		}
	} else {
		if req.LeaseID != "" {
			targets, p.unpin, err = c.Leases.Pin(req.LeaseID, p.id, cancel)
		}
		if err == nil {
			err = c.db.Reserve(p.id, limit)
			if err != nil && p.unpin != nil {
				p.unpin()
				p.unpin = nil
			}
		}
	}
	if err == nil && d.State == "start" && req.LeaseID != "" {
		req.LeaseID = ""
		data, _ := json.Marshal(targets)
		if req.Env == nil {
			req.Env = map[string]string{}
		} else {
			req.Env = maps.Clone(req.Env)
		}
		req.Env["BROKER_TARGETS"] = string(data)
	}
	return d, err
}

func (c *Coordinator) remove(i int) {
	c.queueBytes -= c.queue[i].request.Footprint()
	copy(c.queue[i:], c.queue[i+1:])
	c.queue[len(c.queue)-1] = nil
	c.queue = c.queue[:len(c.queue)-1]
}

func (c *Coordinator) run(ctx context.Context, p *pending, req job.SubmitRequest) {
	defer c.work.Done()
	var group int
	result := executor.RunContext(ctx, p.timeout, c.dir, p.id, req, p.memory, func(identity job.ProcessIdentity) error {
		c.mu.Lock()
		defer c.mu.Unlock()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		group = identity.PGID
		err := c.db.Start(p.id, identity)
		c.notifyLocked()
		return err
	})
	if result.State == job.Succeeded && result.CleanupErr != nil {
		reason := "process_cleanup_pending"
		result.State = job.Failed
		result.Outcome.Reason = &reason
	}
	var bundle *artifacts.Bundle
	if result.State == job.Succeeded && len(req.Artifacts) > 0 {
		err := c.db.Publishing(p.id)
		if err == nil {
			_, ids, e := req.Resolve()
			if e != nil || ids != p.workspace {
				err = artifacts.ErrChanged
			} else {
				bundle, err = c.vault.Stage(ctx, p.id, req, p.retention)
			}
		}
		if err != nil {
			reason := artifacts.Reason(err)
			result.State = job.Failed
			result.Outcome.Reason = &reason
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil && result.State != job.TimedOut {
		reason := "cancelled"
		result.State = job.Cancelled
		if errors.Is(context.Cause(ctx), job.ErrLease) {
			reason = "lease_lost"
			result.State = job.Failed
		} else if c.closing {
			reason = "broker_shutdown"
			result.State = job.Interrupted
		}
		result.Outcome.Reason = &reason
	}
	c.active[p.id]()
	delete(c.active, p.id)
	defer c.notifyLocked()
	if !c.persistLocked(p.id, "record outcome", func(retry bool) error {
		if retry && bundle != nil && result.State == job.Succeeded {
			// A commit error can be ambiguous. Never discard an already
			// published bundle, even if its retention period has elapsed.
			j, err := c.db.Status(p.id)
			if err != nil {
				return err
			}
			if j.Finished == nil {
				if err := bundle.CheckPending(); err != nil {
					reason := artifacts.Reason(err)
					result.State = job.Failed
					result.Outcome.Reason = &reason
				}
			}
		}
		return c.vault.Finish(p.id, result.State, result.Outcome, bundle, p.logs)
	}) {
		return
	}
	c.delays.holders[p.id].cleanup = true
	if result.CleanupErr != nil {
		c.awaitCleanup(p.id, group, p.unpin, result.CleanupErr)
		return
	}
	if !c.persistLocked(p.id, "release", func(bool) error { return c.db.Release(p.id) }) {
		return
	}
	c.delays.release(p.id, result.State == job.Succeeded)
	if p.unpin != nil {
		p.unpin()
	}
	if err := c.scheduleLocked(); err != nil {
		log.Printf("admission: %v", err)
	}
}

// persistLocked retries only the idempotent write. Keep the reservation and
// lease pin while sleeping, but let status, cancellation and shutdown proceed.
// On shutdown the existing recovery path owns any outstanding reservation.
func (c *Coordinator) persistLocked(id, operation string, write func(bool) error) bool {
	retry := false
	for delay := 250 * time.Millisecond; ; delay = min(5*time.Second, delay*2) {
		err := write(retry)
		if err == nil {
			return true
		}
		if !retry {
			retry = true
			log.Printf("%s %s: %v", operation, id, err)
		}
		c.notifyLocked()
		c.mu.Unlock()
		select {
		case <-c.stopped:
		case <-time.After(delay):
		}
		c.mu.Lock()
		if c.closing {
			return false
		}
	}
}

func (c *Coordinator) Cancel(id string) (job.Job, error) {
	if id == "" {
		return job.Job{}, job.ErrInvalid
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if cancel, ok := c.active[id]; ok {
		cancel()
	} else {
		for i, p := range c.queue {
			if p.id == id {
				if err := c.finishQueued(p, job.Cancelled, "cancelled"); err != nil {
					return job.Job{}, err
				}
				c.remove(i)
				if err := c.scheduleLocked(); err != nil {
					return job.Job{}, err
				}
				break
			}
		}
	}
	return c.db.Status(id)
}

func (c *Coordinator) Status(id string) (job.Job, error) {
	if id == "" {
		return job.Job{}, job.ErrInvalid
	}
	j, err := c.db.Status(id)
	j.Guard = c.guardView.Load()
	if err != nil || j.State != job.Queued {
		return j, err
	}
	page := []job.Job{j}
	c.explainQueue(page, true)
	if page[0].Queue == nil {
		// The job left the queue between the SQL read and the snapshot.
		j, err = c.db.Status(id)
		j.Guard = c.guardView.Load()
		return j, err
	}
	return page[0], nil
}

// Wait never owns the job. A bounded wait ends on a terminal result or
// returns the current snapshot when the caller's deadline expires.
func (c *Coordinator) Wait(ctx context.Context, id string, d time.Duration) (job.Job, error) {
	if id == "" || d <= 0 || d > 8*time.Second {
		return job.Job{}, job.ErrInvalid
	}
	select {
	case c.waiters <- struct{}{}:
		defer func() { <-c.waiters }()
	default:
		return job.Job{}, job.ErrBusy
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		c.mu.Lock()
		changed := c.changed
		c.mu.Unlock()
		j, err := c.db.Status(id)
		if err != nil || j.Finished != nil {
			j.Guard = c.guardView.Load()
			return j, err
		}
		select {
		case <-changed:
		case <-timer.C:
			return c.Status(id)
		case <-ctx.Done():
			return j, ctx.Err()
		case <-c.stopped:
			return j, job.ErrBusy
		}
	}
}

func (c *Coordinator) Logs(id, stream string, offset int64, limit int) (job.LogChunk, error) {
	if id == "" {
		return job.LogChunk{}, job.ErrInvalid
	}
	j, err := c.db.Status(id)
	if err != nil {
		return job.LogChunk{}, err
	}
	if j.LogExpiresAt != nil && *j.LogExpiresAt <= time.Now().UnixMilli() {
		return job.LogChunk{}, job.ErrNotFound
	}
	return executor.Read(c.dir, j, stream, offset, limit)
}

func (c *Coordinator) Fetch(ctx context.Context, id, dest string) (job.Artifact, error) {
	return c.vault.Fetch(ctx, id, dest)
}

func (c *Coordinator) Capabilities() (any, error) {
	s := c.Leases.Snapshot(true)
	c.mu.Lock()
	defer c.mu.Unlock()
	usage, err := c.db.Usage()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(c.profile.Workloads))
	for name := range c.profile.Workloads {
		names = append(names, name)
	}
	sort.Strings(names)
	classes := []map[string]any{}
	for _, name := range names {
		pool := c.profile.Workloads[name].Pool
		classes = append(classes, map[string]any{"workload": name, "available": usage.Pools[pool] < c.profile.Pools[pool].Capacity && c.guardView.Load().Blocker() == ""})
	}
	out := map[string]any{"workloads": classes, "max-execution": c.profile.Timeouts.MaxExecution, "resources": s.Resources}
	if v := c.guardView.Load(); v != nil {
		out["pressure-guard"] = v
	}
	return out, nil
}

func (c *Coordinator) WaitLease(ctx context.Context, id string, d time.Duration) (leases.Status, error) {
	select {
	case c.waiters <- struct{}{}:
		defer func() { <-c.waiters }()
	default:
		return leases.Status{}, job.ErrBusy
	}
	return c.Leases.Wait(ctx, id, d)
}

// A foreground process can exit before the last member of its group.
// After losing a verifiable leader we only observe the group, never signal it.
func (c *Coordinator) awaitCleanup(id string, group int, unpin func(), err error) {
	log.Printf("cleanup pending for %s: %v", id, err)
	c.cleanup[id] = cleanup{group: group, unpin: unpin}
	select {
	case c.retry <- struct{}{}:
	default:
	}
}
func (c *Coordinator) retryCleanup() {
	c.mu.Lock()
	defer c.mu.Unlock()
	changed := false
	for id, info := range c.cleanup {
		if !executor.GroupGone(info.group) {
			continue
		}
		if err := c.db.Release(id); err != nil {
			continue
		}
		c.delays.release(id, false)
		if info.unpin != nil {
			info.unpin()
		}
		delete(c.cleanup, id)
		changed = true
	}
	if changed {
		c.Leases.RecheckCleanup()
		if err := c.scheduleLocked(); err != nil {
			log.Printf("admission after cleanup: %v", err)
		}
	}
	if len(c.cleanup) > 0 {
		select {
		case c.retry <- struct{}{}:
		default:
		}
	}
}
