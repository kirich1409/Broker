package leases

import (
	"context"
	"errors"
	"log"
	"slices"
	"sync"
	"time"

	"resourcebroker/internal/job"
	"resourcebroker/internal/memorybudget"
	"resourcebroker/internal/providers"
)

func (d *catalog) satisfies(a Assignment, r providers.Resource) bool {
	tags := d.tags(r)
	for _, tag := range a.Variant {
		if !slices.Contains(r.Tags, tag) {
			return false
		}
	}
	for _, tag := range a.RequiredTags {
		if !slices.Contains(tags, tag) {
			return false
		}
	}
	return true
}

func same(a Assignment, r providers.Resource) bool {
	return r.ID == a.ID && r.Generation == a.Generation && r.State == "busy" && r.Type == a.Type && len(r.Connection) > 0
}

func (m *Manager) prepareOne(ctx context.Context, a Assignment, readyOnly bool) (Assignment, error) {
	d := m.drivers[a.Provider]
	if d == nil {
		return a, job.ErrUnavailable
	}
	r, err := d.client.Prepare(ctx, a.operation("prepare"))
	if err != nil && ctx.Err() == nil {
		// The driver may have committed the operation before losing the response.
		items, e := d.client.List(ctx)
		if e == nil {
			for _, item := range items {
				if item.ID == a.ID && item.Generation == a.Generation {
					a.Memory = item.Memory
				}
				if same(a, item) {
					r = item
					err = nil
					break
				}
				if item.ID == a.ID && item.Instance == a.Instance && (item.State == "free" || item.State == "cold") {
					if item.State == "cold" {
						// A retry cannot turn a ready-only admission into
						// a cold start, including a pause since admission.
						m.mu.Lock()
						cold := a
						cold.Cold = true
						wait, _ := m.checkSpace([]Assignment{cold})
						paused := m.guard.Blocker() != "" || wait != nil
						m.mu.Unlock()
						if readyOnly || paused {
							break
						}
					}
					r, err = d.client.Prepare(ctx, a.operation("prepare"))
					break
				}
			}
		}
	}
	if err != nil || !same(a, r) || !d.satisfies(a, r) || (!a.Cold && a.Instance != r.Instance) {
		return a, job.ErrUnavailable
	}
	a.Instance = r.Instance
	a.Connection = r.Connection
	a.Memory = r.Memory
	return a, nil
}

// A newer list may have withdrawn a ready instance since the offer.
// Under a pause, only the same, still-ready instance can be prepared.
func (m *Manager) needsStart(a Assignment) bool {
	d := m.drivers[a.Provider]
	return a.Cold || d == nil || !d.online || !slices.ContainsFunc(d.items, func(r providers.Resource) bool {
		return r.ID == a.ID && r.Instance == a.Instance && r.Type == a.Type && r.State == "free"
	})
}

// Confirm is the only call returning a newly minted bearer token. A replay
// (including one while preparation is pending) returns public status only.
func (m *Manager) Confirm(id string) (Grant, error) {
	m.mu.Lock()
	q := m.leases[id]
	if q == nil {
		m.mu.Unlock()
		return Grant{}, job.ErrUnavailable
	}
	if q.State == "preparing" || q.State == "granted" {
		st := q.Status
		m.mu.Unlock()
		return Grant{Status: st}, nil
	}
	if q.State == "queued" && (q.diskWait != nil || q.Reason == "memory_pressure" || q.Reason == "swap_activity") {
		defer m.mu.Unlock()
		return Grant{Status: m.status(q.Status)}, nil
	}
	if q.State != "offered" || !time.Now().Before(q.deadline) {
		m.mu.Unlock()
		return Grant{}, job.ErrUnavailable
	}
	reason := m.guard.Blocker()
	if reason == "" {
		if wait, _ := m.checkSpace(q.Held); wait != nil {
			reason = wait.Reason
		}
	}
	if reason != "" && slices.ContainsFunc(q.Held, m.needsStart) {
		defer m.mu.Unlock()
		// No preparation has started. Release the whole matching in one
		// transaction and keep the original position and acquire-id.
		next := q.Record
		next.State, next.Reason, next.Held, next.ConfirmBy = "queued", reason, nil, 0
		if err := m.repo.SaveLease(next); err != nil {
			return Grant{}, err
		}
		q.Record, q.deadline = next, time.Time{}
		m.notify()
		m.schedule()
		return Grant{Status: m.status(q.Status)}, nil
	}
	next := q.Record
	next.State = "preparing"
	next.ConfirmBy = 0
	next.Reason = ""
	cutoff := time.Now().Add(time.Duration(memorybudget.TimeoutMS) * time.Millisecond)
	if q.deadline.Before(cutoff) {
		cutoff = q.deadline
	}
	decision, err := m.repo.BeginLease(next, cutoff)
	if err != nil {
		m.mu.Unlock()
		return Grant{}, err
	}
	if decision.State != "start" {
		defer m.mu.Unlock()
		reason := "ram_" + decision.Reason
		if decision.State != "wait" || !time.Now().Before(cutoff) {
			state := "failed"
			if !time.Now().Before(q.deadline) {
				state, reason = "expired", "offer_expired"
			}
			if err = m.end(q, state, reason); err != nil {
				return Grant{}, err
			}
			m.schedule()
		} else {
			// Keep the entire offer for an explicit retry. No provider has
			// begun work and repeated attempts can only shorten the deadline.
			offer := q.Record
			offer.Reason, offer.ConfirmBy = reason, cutoff.UnixMilli()
			if err = m.repo.SaveLease(offer); err != nil {
				return Grant{}, err
			}
			q.Record, q.deadline = offer, cutoff
			m.notify()
		}
		return Grant{Status: q.Status}, nil
	}
	q.Record = next
	m.observeLease(next)
	ctx, cancel := context.WithTimeout(m.ctx, m.prepare)
	defer cancel()
	q.cancel = cancel
	readyOnly := m.guard.Blocker() != ""
	m.notify()
	m.mu.Unlock()

	prepared := slices.Clone(next.Held)
	var wg sync.WaitGroup
	failed := make(chan struct{}, 1)
	for i, a := range next.Held {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := m.prepareOne(ctx, a, readyOnly)
			prepared[i] = r
			if err != nil {
				if ctx.Err() == nil {
					select {
					case failed <- struct{}{}:
					default:
					}
					cancel()
				}
				return
			}
		}()
	}
	wg.Wait()
	m.mu.Lock()
	defer m.mu.Unlock()
	q.cancel = nil
	q.Held = prepared
	for _, a := range prepared {
		m.drivers[a.Provider].revision++
	}
	if ctx.Err() != nil {
		reason := "cancelled"
		if len(failed) > 0 {
			reason = "prepare_failed"
		} else if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			reason = "prepare_timeout"
		}
		if err := m.cleanup(q, reason); err != nil {
			return Grant{}, err
		}
		return Grant{Status: q.Status}, nil
	}
	token := job.ID("lease")
	until := time.Now().Add(q.TTL)
	next = q.Record
	next.State = "granted"
	next.Hash = hash(token)
	next.ExpiresAt = until.UnixMilli()
	if err := m.repo.SaveLease(next); err != nil {
		if e := m.cleanup(q, "storage_failure"); e != nil {
			log.Printf("prepare recovery %s: %v", id, e)
		}
		return Grant{}, err
	}
	q.Record = next
	q.deadline = until
	m.observeLease(next)
	m.notify()
	g := grant(q)
	g.LeaseID = token
	return g, nil
}

func (m *Manager) cleanup(q *live, reason string) error {
	next := q.Record
	next.State = "releasing"
	next.Reason = reason
	next.Hash = nil
	next.InUse = len(q.pins) > 0
	if err := m.repo.SaveLease(next); err != nil {
		return err
	}
	q.Record = next
	m.observeLease(next)
	m.notify()
	if len(q.pins) > 0 {
		for _, cancel := range q.pins {
			cancel(job.ErrLease)
		}
		return nil
	}
	timeout := m.prepare
	for _, a := range next.Held {
		m.wg.Add(1)
		go func() { defer m.wg.Done(); m.cleanOne(q, a, timeout) }()
	}
	return nil
}

func (m *Manager) cleanOne(q *live, a Assignment, timeout time.Duration) {
	driver := m.drivers[a.Provider]
	clean := false
	var items []providers.Resource
	var memory *providers.Memory
	if driver != nil {
		for i := 0; i < 3; i++ {
			if i > 0 {
				select {
				case <-m.cleanCtx.Done():
					return
				case <-time.After(time.Duration(i*i) * 150 * time.Millisecond):
				}
			}
			ctx, cancel := context.WithTimeout(m.cleanCtx, timeout)
			evidence, err := driver.client.Release(ctx, a.operation("release"))
			if err == nil {
				if evidence != nil {
					memory = evidence
				}
				items, err = driver.client.List(ctx)
			}
			cancel()
			if err == nil {
				clean = true
				for _, r := range items {
					if r.ID == a.ID && r.Generation == a.Generation {
						clean = false
					}
				}
				if clean {
					break
				}
			}
		}
		if !clean && items == nil {
			// A refused cleanup can leave a live process. After a restart
			// only the generation survives, not the original memory sample.
			ctx, cancel := context.WithTimeout(m.cleanCtx, 2*time.Second)
			items, _ = driver.client.Probe(ctx)
			cancel()
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cleanCtx.Err() != nil {
		return
	} // Durable 'releasing' resumes on startup.
	if driver != nil {
		driver.revision++
		driver.checked = time.Now()
		if clean {
			driver.online = true
			driver.items = items
		}
	}
	next := q.Record
	if clean {
		next.Held = slices.DeleteFunc(slices.Clone(q.Held), func(h Assignment) bool { return h.Generation == a.Generation })
	} else {
		next.State = "quarantined"
		next.Reason = "cleanup_unconfirmed"
	}
	if len(next.Held) == 0 {
		next.State = "released"
		switch next.Reason {
		case "prepare_failed", "prepare_timeout", "storage_failure":
			next.State = "failed"
		case "cancelled":
			next.State = "cancelled"
		case "broker_restart":
			next.State = "interrupted"
		}
	}
	if err := m.repo.SaveLease(next); err != nil {
		log.Printf("record cleanup %s: %v", q.ID, err)
		return
	}
	q.Record = next
	if memory != nil {
		a.Memory = memory
		if err := m.repo.ObserveLease(q.ID, "release", a); err != nil {
			driver.memoryError = true
			log.Print("resource memory release unavailable")
		}
	}
	if items != nil {
		m.observeCatalog(a.Provider, items)
	}
	if len(q.Held) == 0 {
		m.forget(q)
	} else {
		m.notify()
	}
	m.schedule()
}

func (m *Manager) restore(records []Record) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range records {
		q := &live{Record: r}
		m.leases[q.ID] = q
		m.order = append(m.order, q.ID)
		// An unverified process group must not lose its exclusive hardware.
		blocked := false
		for _, id := range r.Jobs {
			j, err := m.repo.Status(id)
			if err != nil || j.CleanupPending || j.Finished == nil {
				blocked = true
				break
			}
		}
		if blocked {
			q.State = "quarantined"
			q.Reason = "process_cleanup_pending"
			q.Hash = nil
			if err := m.repo.SaveLease(q.Record); err != nil {
				return err
			}
			continue
		}
		q.Jobs = nil
		switch r.State {
		case "queued", "offered":
			if err := m.end(q, "interrupted", "broker_restart"); err != nil {
				return err
			}
		case "granted":
			until := time.UnixMilli(r.ExpiresAt)
			valid := until.After(time.Now()) && len(r.Held) > 0
			for i, a := range r.Held {
				found := false
				d := m.drivers[a.Provider]
				if d != nil && d.online {
					for _, item := range d.items {
						if item.Instance == a.Instance && same(a, item) {
							q.Held[i].Connection = item.Connection
							q.Held[i].Memory = item.Memory
							found = true
							break
						}
					}
				}
				if !found {
					valid = false
				}
			}
			if valid {
				q.deadline = time.Now().Add(time.Until(until))
				q.InUse = false
				if err := m.repo.SaveLease(q.Record); err != nil {
					return err
				}
			} else if err := m.cleanup(q, "reconciliation_failed"); err != nil {
				return err
			}
		default:
			reason := r.Reason
			if reason == "" {
				reason = "broker_restart"
			}
			if err := m.cleanup(q, reason); err != nil {
				return err
			}
		}
	}
	return nil
}

// Only explicitly opted-in providers need an idle maintenance tick.
func (m *Manager) loop() {
	defer m.wg.Done()
	var refresh <-chan struct{}
	var maintenance <-chan time.Time
	for _, d := range m.drivers {
		if d.config.HourlyList {
			ticker := time.NewTicker(time.Hour)
			defer ticker.Stop()
			maintenance = ticker.C
			break
		}
	}
	var retry time.Time
	for {
		m.mu.Lock()
		next := m.parkLocked()
		queued, active := false, false
		changed := false
		for _, q := range m.leases {
			if q.State == "queued" {
				queued = true
				continue
			}
			if q.State == "granted" {
				active = true
			}
			if q.State != "offered" && (q.State != "granted" || len(q.pins) > 0) {
				continue
			}
			until := q.deadline
			if !time.Now().Before(until) {
				var err error
				if q.State == "offered" {
					err = m.end(q, "expired", "offer_expired")
				} else {
					err = m.cleanup(q, "ttl_expired")
				}
				if err != nil {
					log.Printf("lease expiry %s: %v", q.ID, err)
					until = time.Now().Add(time.Second)
				} else {
					changed = true
					continue
				}
			}
			if next.IsZero() || until.Before(next) {
				next = until
			}
		}
		if changed {
			m.schedule()
		}
		if !queued && !active {
			retry = time.Time{}
		}
		if (queued || active) && refresh == nil {
			period := 15 * time.Second
			if queued {
				period = 2 * time.Second
			}
			if retry.IsZero() || time.Until(retry) > period {
				retry = time.Now().Add(period)
			}
			if !time.Now().Before(retry) {
				done := make(chan struct{})
				refresh = done
				m.wg.Add(1)
				go func() { defer m.wg.Done(); m.refresh(); close(done) }()
			} else if next.IsZero() || retry.Before(next) {
				next = retry
			}
		}
		m.mu.Unlock()
		var timer *time.Timer
		var tick <-chan time.Time
		if !next.IsZero() {
			timer = time.NewTimer(time.Until(next))
			tick = timer.C
		}
		select {
		case <-m.ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return
		case <-m.wake:
		case <-maintenance:
			if refresh == nil && !active && !queued {
				done := make(chan struct{})
				refresh = done
				m.wg.Add(1)
				go func() { defer m.wg.Done(); m.refreshDrivers(true); close(done) }()
			}
		case <-tick:
		case <-refresh:
			refresh = nil
			retry = time.Time{}
			m.mu.Lock()
			m.schedule()
			m.mu.Unlock()
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

// checkActive runs under m.mu after a fresh driver snapshot. Lost grants
// revoke access immediately; cleanup follows the last supervised command.
func (m *Manager) checkActive(name string, d *catalog) {
	for _, q := range m.leases {
		if q.State != "granted" {
			continue
		}
		for _, a := range q.Held {
			if a.Provider != name {
				continue
			}
			if d.online && slices.ContainsFunc(d.items, func(r providers.Resource) bool { return same(a, r) && r.Instance == a.Instance }) {
				continue
			}
			if err := m.cleanup(q, "provider_lost"); err != nil {
				q.Hash = nil
				for _, cancel := range q.pins {
					cancel(job.ErrLease)
				}
				log.Printf("revoke lost lease %s: %v", q.ID, err)
			}
			break
		}
	}
}

// RecheckCleanup is called only after recovery has proved that a formerly
// ambiguous process group no longer exists.
func (m *Manager) RecheckCleanup() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, q := range m.leases {
		if q.State != "quarantined" || q.Reason != "process_cleanup_pending" {
			continue
		}
		blocked := false
		for _, id := range q.Jobs {
			j, err := m.repo.Status(id)
			if err != nil || j.CleanupPending || j.Finished == nil {
				blocked = true
				break
			}
		}
		if !blocked {
			q.Jobs = nil
			if err := m.cleanup(q, "broker_restart"); err != nil {
				log.Printf("release recovered lease %s: %v", q.ID, err)
			}
		}
	}
}

// Release idle driver processes even when the coordinator stays alive.
// A parked descriptor is refreshed on demand before the next admission.
func (m *Manager) parkLocked() time.Time {
	var next time.Time
	if len(m.drivers) == 0 {
		return next
	}
	held := map[string]bool{}
	for _, q := range m.leases {
		for _, a := range q.Held {
			held[a.Provider] = true
		}
	}
	for name, d := range m.drivers {
		if d.checked.IsZero() || held[name] {
			continue
		}
		due := d.checked.Add(m.idle)
		if time.Now().Before(due) {
			if next.IsZero() || due.Before(next) {
				next = due
			}
			continue
		}
		cutoff := time.Now()
		d.checked = time.Time{}
		d.revision++
		m.wg.Add(1)
		go func() { defer m.wg.Done(); d.client.Park(cutoff) }()
	}
	return next
}
