package leases

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"time"

	"resourcebroker/internal/config"
	"resourcebroker/internal/disk"
	"resourcebroker/internal/host"
	"resourcebroker/internal/job"
	"resourcebroker/internal/providers"
)

type live struct {
	diskWait *disk.Wait
	Record
	deadline time.Time
	pins     map[string]context.CancelCauseFunc
	cancel   context.CancelFunc
}

// Merge declared labels without modifying the driver's cached slices.
func (d *catalog) tags(r providers.Resource) []string {
	extra := d.config.ResourceTags[r.ID]
	if len(d.config.Tags)+len(extra) == 0 {
		return r.Tags
	}
	tags := slices.Concat(r.Tags, d.config.Tags, extra)
	slices.Sort(tags)
	return slices.Compact(tags)
}

type catalog struct {
	config      config.Provider
	client      *providers.Client
	online      bool
	items       []providers.Resource
	revision    uint64
	checked     time.Time
	memoryError bool
}

type Manager struct {
	dir                 string
	space               *disk.Guard
	minimum             disk.Threshold
	guard               *host.GuardView
	mu                  sync.Mutex
	repo                Repository
	drivers             map[string]*catalog
	leases              map[string]*live
	order               []string
	limit               int
	ttl, offer, prepare time.Duration
	ctx                 context.Context
	stop                context.CancelFunc
	cleanCtx            context.Context
	stopCleanup         context.CancelFunc
	wg                  sync.WaitGroup
	changed             chan struct{}
	wake                chan struct{}
	events              chan struct{}
	// Coalesce simultaneous cold-start requests and cache the last probe.
	discovery sync.Mutex
	idle      time.Duration
}

func Open(dir string, cfg config.Profile, repo Repository, space *disk.Guard) (*Manager, error) {
	ctx, stop := context.WithCancel(context.Background())
	cleanCtx, stopCleanup := context.WithCancel(context.Background())
	m := &Manager{dir: dir, space: space, minimum: cfg.Admission.Threshold(), ctx: ctx, stop: stop, cleanCtx: cleanCtx, stopCleanup: stopCleanup, repo: repo, drivers: map[string]*catalog{}, leases: map[string]*live{},
		limit: cfg.Admission.QueueLimit, ttl: config.Duration(cfg.Leases.TTL), offer: config.Duration(cfg.Leases.Offer), prepare: config.Duration(cfg.Leases.Prepare),
		changed: make(chan struct{}), wake: make(chan struct{}, 1), events: make(chan struct{}, 1), idle: time.Minute}
	for name, driver := range cfg.Providers {
		m.drivers[name] = &catalog{config: driver, client: providers.New(dir, name, driver)}
	}
	pending, err := repo.PendingLeases()
	if err != nil {
		stop()
		stopCleanup()
		return nil, err
	}
	if len(pending) > 0 {
		m.discover()
		if err = m.restore(pending); err != nil {
			m.Close()
			return nil, err
		}
	}
	m.wg.Add(1)
	go m.loop()
	return m, nil
}

func (m *Manager) Close() {
	m.stop()
	// Give in-flight releases a bounded chance to finish. Outstanding
	// generations remain reserved in SQLite if the driver is unresponsive.
	drain := time.AfterFunc(5*time.Second, m.stopCleanup)
	m.wg.Wait()
	drain.Stop()
	m.stopCleanup()
	for _, d := range m.drivers {
		d.client.Close()
	}
}

func (m *Manager) Events() <-chan struct{} { return m.events }

func (m *Manager) notify() {
	close(m.changed)
	m.changed = make(chan struct{})
	select {
	case m.wake <- struct{}{}:
	default:
	}
	select {
	case m.events <- struct{}{}:
	default:
	}
}

func (m *Manager) discover() {
	m.discovery.Lock()
	defer m.discovery.Unlock()
	m.mu.Lock()
	stale := false
	for _, d := range m.drivers {
		if d.checked.IsZero() || time.Since(d.checked) > 30*time.Second || (!d.online && time.Since(d.checked) > 2*time.Second) {
			stale = true
			break
		}
	}
	m.mu.Unlock()
	if stale {
		m.refresh()
	}
}

// Driver calls never hold the scheduling lock. Discard old list responses
// when a newer operation completed on the same driver.
func (m *Manager) refresh() { m.refreshDrivers(false) }

func (m *Manager) refreshDrivers(hourly bool) {
	var wg sync.WaitGroup
	for name, d := range m.drivers {
		if hourly && !d.config.HourlyList {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			m.mu.Lock()
			rev := d.revision
			m.mu.Unlock()
			ctx, cancel := context.WithTimeout(m.ctx, 2*time.Second)
			defer cancel()
			items, err := d.client.Probe(ctx)
			if err != nil && !errors.Is(err, providers.ErrInUse) && ctx.Err() == nil {
				// A stopped process may be restarted once before declaring the driver lost.
				items, err = d.client.Probe(ctx)
			}
			if errors.Is(err, providers.ErrInUse) {
				return
			}
			m.mu.Lock()
			defer m.mu.Unlock()
			if d.revision != rev || m.ctx.Err() != nil {
				return
			}
			d.revision++
			d.checked = time.Now()
			select {
			case m.wake <- struct{}{}:
			default:
			}
			d.online = err == nil
			if err == nil {
				d.items = items
			}
			m.observeCatalog(name, items)
			m.checkActive(name, d)
		}()
	}
	wg.Wait()
}

// These writes follow committed transitions. Missing diagnostics must never
// grant, revoke, delay a retry, or roll back the lease itself.
func (m *Manager) observeCatalog(name string, items []providers.Resource) {
	if m.repo == nil {
		return
	}
	d := m.drivers[name]
	d.memoryError = m.repo.ObserveCatalog(name, items) != nil
	if d.memoryError {
		log.Print("resource memory catalog unavailable")
	}
}

func (m *Manager) MemoryIncomplete() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, d := range m.drivers {
		if d.memoryError {
			return true
		}
	}
	return false
}

func (m *Manager) observeLease(r Record) {
	for _, a := range r.Held {
		if m.repo.ObserveLease(r.ID, r.State, a) != nil {
			if d := m.drivers[a.Provider]; d != nil {
				d.memoryError = true
			}
			log.Print("resource memory observation unavailable")
		}
	}
}

func (m *Manager) Register(provider, address string) (StatusRegistration, error) {
	m.discover()
	d := m.drivers[provider]
	if d == nil || address == "" || len(address) > 512 {
		return StatusRegistration{}, job.ErrInvalid
	}
	ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
	defer cancel()
	item, err := d.client.Register(ctx, address)
	if err != nil {
		return StatusRegistration{}, job.ErrUnavailable
	}
	m.refresh()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.schedule()
	return StatusRegistration{Provider: provider, Type: item.Type, State: item.State}, nil
}

type StatusRegistration struct {
	Provider string `json:"provider"`
	Type     string `json:"type"`
	State    string `json:"state"`
}

func (m *Manager) inventory() ([]candidate, []Capacity) {
	taken := map[Key]string{}
	for _, q := range m.leases {
		for _, a := range q.Held {
			taken[a.Key] = q.State
		}
	}
	names := make([]string, 0, len(m.drivers))
	for n := range m.drivers {
		names = append(names, n)
	}
	slices.Sort(names)
	var candidates []candidate
	counts := []Capacity{}
	for _, name := range names {
		d := m.drivers[name]
		if len(d.items) == 0 {
			state := "offline"
			if d.online {
				state = "empty"
			}
			counts = append(counts, Capacity{Provider: name, Online: d.online, State: state})
		}
		for _, r := range d.items {
			r.Tags = d.tags(r)
			key := Key{name, r.ID}
			state := r.State
			if !d.online {
				state = "offline"
			} else if t := taken[key]; t != "" {
				state = t
			} else if state == "free" || state == "cold" {
				candidates = append(candidates, candidate{key, r})
			}
			counts = append(counts, Capacity{Provider: name, Online: d.online, Type: r.Type, Tags: r.Tags, Variants: r.Variants, Choices: r.Choices, State: state})
		}
	}
	// Prefer already available resources without changing FIFO request order.
	sort.SliceStable(candidates, func(i, j int) bool {
		return candidates[i].resource.State == "free" && candidates[j].resource.State == "cold"
	})
	return candidates, counts
}

// SetGuard serializes the admission barrier with offer and confirm. Only
// live response copies contain this snapshot, never the persisted record.
func (m *Manager) SetGuard(v *host.GuardView) {
	m.mu.Lock()
	defer m.mu.Unlock()
	changed := m.guard.Blocker() != v.Blocker()
	m.guard = v
	if changed {
		m.schedule()
		m.notify()
	}
}

func (m *Manager) status(s Status) Status {
	s.Guard = m.guard
	if q := m.leases[s.ID]; q != nil && s.State == "queued" {
		s.Disk = q.diskWait
	}
	return s
}

type ProviderHealth struct {
	Unknown     int `json:"unknown"`
	Offline     int `json:"offline"`
	Empty       int `json:"empty"`
	Unavailable int `json:"unavailable"`
	Online      int `json:"online"`
}

// Health reads only cached lists. In particular it must never call discover,
// wake a parked driver or present a held resource as available for a new job.
func (m *Manager) Health() ProviderHealth {
	m.mu.Lock()
	defer m.mu.Unlock()
	var h ProviderHealth
	for _, d := range m.drivers {
		switch {
		case d.checked.IsZero() || time.Since(d.checked) > 30*time.Second:
			h.Unknown++
		case !d.online:
			h.Offline++
		case len(d.items) == 0:
			h.Empty++
		case slices.ContainsFunc(d.items, func(r providers.Resource) bool { return r.State != "unavailable" }):
			h.Online++
		default:
			h.Unavailable++
		}
	}
	return h
}

func (m *Manager) Snapshot(discover bool) Snapshot {
	if discover {
		m.discover()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	_, items := m.inventory()
	s := Snapshot{Resources: items, Requests: []Status{}}
	for _, id := range m.order {
		if q := m.leases[id]; q != nil {
			s.Requests = append(s.Requests, m.status(q.Status))
		}
	}
	return s
}

func (m *Manager) Acquire(r Request) (Status, error) {
	digest, err := r.normalize()
	if err != nil {
		return Status{}, err
	}
	m.discover()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ctx.Err() != nil {
		return Status{}, job.ErrBusy
	}
	old, err := m.repo.LeaseByRequest(r.RequestID)
	if err == nil {
		if !bytes.Equal(digest, old.Digest) {
			return Status{}, job.ErrConflict
		}
		return m.status(old.Status), nil
	}
	if !errors.Is(err, job.ErrNotFound) {
		return Status{}, err
	}
	if len(m.drivers) == 0 {
		return Status{}, job.ErrUnavailable
	}
	for _, n := range r.Needs {
		if n.Provider != "" && m.drivers[n.Provider] == nil {
			return Status{}, fmt.Errorf("%w: unknown provider", job.ErrInvalid)
		}
	}
	queued := 0
	for _, q := range m.leases {
		if q.State == "queued" {
			queued++
		}
	}
	if queued >= m.limit {
		return Status{}, job.ErrQueueFull
	}
	if err := disk.CheckQueue(m.dir); err != nil {
		return Status{}, err
	}
	q := &live{Record: Record{Request: r, Digest: digest, TTL: m.ttl, Status: Status{ID: job.ID("acq"), TaskID: r.TaskID, Accepted: time.Now().UnixMilli(), State: "queued", Reason: "device_unavailable"}}}
	if err = m.repo.SaveLease(q.Record); err != nil {
		return Status{}, err
	}
	m.leases[q.ID] = q
	m.order = append(m.order, q.ID)
	m.schedule()
	m.notify()
	return m.status(q.Status), nil
}

func (m *Manager) checkSpace(held []Assignment) (*disk.Wait, string) {
	if m.space == nil {
		return nil, ""
	}
	targets := []disk.Target{{Role: "state", Path: m.dir}}
	providers := []string{""}
	for _, a := range held {
		if m.needsStart(a) && !slices.Contains(providers, a.Provider) {
			targets = append(targets, disk.Target{Role: "provider", Path: filepath.Join(m.dir, "providers", a.Provider)})
			providers = append(providers, a.Provider)
		}
	}
	if len(targets) > 1 {
		if w := m.space.Check(m.minimum, targets...); w != nil {
			return w, providers[w.TargetIndex]
		}
	}
	return nil, ""
}

func (m *Manager) schedule() {
	if m.ctx.Err() != nil {
		return
	}
	for _, id := range m.order {
		q := m.leases[id]
		if q == nil || q.State != "queued" {
			continue
		}
		candidates, _ := m.inventory()
		// Prefer an entirely ready matching. A blocked cold provider
		// must not prevent a complete match on another volume.
		q.diskWait = nil
		reason := "device_unavailable"
		held := match(q.Request.Needs, candidates)
		for len(held) > 0 && slices.ContainsFunc(held, m.needsStart) {
			if block := m.guard.Blocker(); block != "" {
				reason = block
				candidates = slices.DeleteFunc(candidates, func(c candidate) bool { return c.resource.State == "cold" })
			} else {
				wait, provider := m.checkSpace(held)
				if wait == nil {
					break
				}
				q.diskWait = wait
				reason = wait.Reason
				candidates = slices.DeleteFunc(candidates, func(c candidate) bool {
					return c.resource.State == "cold" && (provider == "" || c.Provider == provider)
				})
			}
			held = match(q.Request.Needs, candidates)
		}
		if len(held) == 0 {
			if q.Reason != reason {
				next := q.Record
				next.Reason = reason
				if err := m.repo.SaveLease(next); err != nil {
					log.Printf("queue lease %s: %v", id, err)
					continue
				}
				q.Record = next
				m.notify()
			}
			continue
		}
		next := q.Record
		until := time.Now().Add(m.offer)
		q.diskWait = nil
		next.Held = held
		next.State = "offered"
		next.Reason = ""
		next.ConfirmBy = until.UnixMilli()
		if err := m.repo.SaveLease(next); err != nil {
			log.Printf("offer %s: %v", id, err)
			return
		}
		q.Record = next
		q.deadline = until
		m.observeLease(next)
		m.notify()
	}
}

func (m *Manager) Status(id string) (Status, error) {
	if id == "" {
		return Status{}, job.ErrInvalid
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if q := m.leases[id]; q != nil {
		return m.status(q.Status), nil
	}
	r, err := m.repo.LeaseByID(id)
	return m.status(r.Status), err
}

func (m *Manager) Wait(ctx context.Context, id string, d time.Duration) (Status, error) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		m.mu.Lock()
		changed := m.changed
		m.mu.Unlock()
		st, err := m.Status(id)
		if err != nil || st.State != "queued" && st.State != "preparing" && st.State != "releasing" {
			return st, err
		}
		select {
		case <-changed:
		case <-timer.C:
			return m.Status(id)
		case <-ctx.Done():
			return st, ctx.Err()
		case <-m.ctx.Done():
			return st, job.ErrBusy
		}
	}
}

func (m *Manager) forget(q *live) {
	delete(m.leases, q.ID)
	m.order = slices.DeleteFunc(m.order, func(id string) bool { return id == q.ID })
	m.notify()
}

func (m *Manager) end(q *live, state, reason string) error {
	next := q.Record
	next.State = state
	next.Reason = reason
	next.ConfirmBy = 0
	next.Held = nil
	if err := m.repo.SaveLease(next); err != nil {
		return err
	}
	q.Record = next
	m.forget(q)
	return nil
}

func (m *Manager) Cancel(id string) (Status, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	q := m.leases[id]
	if q == nil {
		r, err := m.repo.LeaseByID(id)
		return r.Status, err
	}
	switch q.State {
	case "queued", "offered":
		if err := m.end(q, "cancelled", "cancelled"); err != nil {
			return Status{}, err
		}
		m.schedule()
	case "preparing":
		if q.cancel != nil {
			q.cancel()
		}
	case "granted":
		return Status{}, job.ErrLease
	}
	return q.Status, nil
}

func hash(token string) []byte { h := sha256.Sum256([]byte(token)); return h[:] }

func (m *Manager) lookup(token string) *live {
	if token == "" {
		return nil
	}
	h := hash(token)
	for _, q := range m.leases {
		if q.State == "granted" && bytes.Equal(q.Hash, h) && (len(q.pins) > 0 || time.Now().Before(q.deadline)) {
			return q
		}
	}
	return nil
}

func grant(q *live) Grant {
	g := Grant{Status: q.Status}
	for _, a := range q.Held {
		g.Targets = append(g.Targets, Target{Provider: a.Provider, ID: a.ID, Type: a.Type, Connection: a.Connection})
	}
	return g
}

func (m *Manager) Access(token string) (Grant, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	q := m.lookup(token)
	if q == nil {
		return Grant{}, job.ErrLease
	}
	return grant(q), nil
}

func (m *Manager) Renew(token, key string) (Status, error) {
	if !validKey(key) {
		return Status{}, job.ErrInvalid
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	q := m.lookup(token)
	if q == nil {
		return Status{}, job.ErrLease
	}
	until := time.Now().Add(q.TTL)
	next := q.Record
	next.ExpiresAt = until.UnixMilli()
	saved, err := m.repo.RenewLease(next, key)
	if err != nil {
		return Status{}, err
	}
	if saved == next.ExpiresAt {
		q.Record = next
		q.deadline = until
		m.notify()
	}
	next.ExpiresAt = saved
	return next.Status, nil
}

func (m *Manager) Release(token string) (Status, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	q := m.lookup(token)
	if q == nil {
		return Status{}, job.ErrLease
	}
	if len(q.pins) > 0 {
		return Status{}, job.ErrBusy
	}
	if err := m.cleanup(q, "released"); err != nil {
		return Status{}, err
	}
	return q.Status, nil
}

// Pin starts only at command admission. Queuing and polling do not extend TTL.

func (m *Manager) Pin(token, id string, cancel context.CancelCauseFunc) ([]Target, func(), error) {
	return m.PinIf(token, id, cancel, func(r Record, _ time.Time) error { return m.repo.SaveLease(r) })
}

// PinIf publishes the in-memory pin only after the combined command and
// lease reservation commits. A deferred command must not restart the TTL.
func (m *Manager) PinIf(token, id string, cancel context.CancelCauseFunc, commit func(Record, time.Time) error) ([]Target, func(), error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	q := m.lookup(token)
	if q == nil {
		return nil, nil, job.ErrLease
	}
	next := q.Record
	next.InUse = true
	next.Jobs = append(slices.Clone(q.Jobs), id)
	var expires time.Time
	if len(q.pins) == 0 {
		expires = q.deadline
	}
	if err := commit(next, expires); err != nil {
		return nil, nil, err
	}
	q.Record = next
	if q.pins == nil {
		q.pins = map[string]context.CancelCauseFunc{}
	}
	q.pins[id] = cancel
	done := sync.OnceFunc(func() { m.unpin(q, id) })
	return grant(q).Targets, done, nil
}

func (m *Manager) unpin(q *live, id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(q.pins, id)
	next := q.Record
	next.Jobs = slices.DeleteFunc(slices.Clone(q.Jobs), func(s string) bool { return s == id })
	next.InUse = len(next.Jobs) > 0
	if !next.InUse && q.State == "releasing" {
		q.Record = next
		if err := m.cleanup(q, q.Reason); err != nil {
			log.Printf("deferred lease cleanup %s: %v", q.ID, err)
		}
		return
	}
	until := q.deadline
	if !next.InUse {
		until = time.Now().Add(q.TTL)
		next.ExpiresAt = until.UnixMilli()
	}
	if err := m.repo.SaveLease(next); err != nil {
		log.Printf("lease clock %s: %v", q.ID, err)
		// A failed persistence operation must not authorize more work.
		q.Hash = nil
		q.deadline = time.Now()
		m.notify()
		return
	}
	q.Record = next
	q.deadline = until
	m.notify()
}

func (m *Manager) Stop() { m.stop() }

// Pending includes queued requests and quarantined generations. Close admission
// while still holding the same lock as Acquire, only if nothing is outstanding.
func (m *Manager) Pending(stopIfEmpty bool) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if stopIfEmpty && len(m.leases) == 0 {
		m.stop()
	}
	return len(m.leases)
}

func (m *Manager) Configure(cfg config.Profile) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.minimum = cfg.Admission.Threshold()
	m.limit = cfg.Admission.QueueLimit
	m.ttl = config.Duration(cfg.Leases.TTL)
	m.offer = config.Duration(cfg.Leases.Offer)
	m.prepare = config.Duration(cfg.Leases.Prepare)
}

// VM serializes owner policy changes with prepare/release on the same driver.
func (m *Manager) VM(p providers.VMRequest) ([]providers.VM, error) {
	d := m.drivers[p.Provider]
	if d == nil {
		return nil, job.ErrInvalid
	}
	switch p.Action {
	case "list":
		if p.UUID != "" {
			return nil, job.ErrInvalid
		}
	case "allow", "deny":
		if p.UUID == "" {
			return nil, job.ErrInvalid
		}
	default:
		return nil, job.ErrInvalid
	}
	ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
	defer cancel()
	rows, err := d.client.VM(ctx, p)
	if err != nil {
		return nil, job.ErrUnavailable
	}
	if p.Action != "list" {
		m.mu.Lock()
		d.revision++
		d.checked = time.Time{}
		m.mu.Unlock()
		m.refresh()
		m.mu.Lock()
		m.schedule()
		m.mu.Unlock()
	}
	return rows, nil
}
