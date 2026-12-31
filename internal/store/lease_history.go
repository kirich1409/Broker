package store

import (
	"context"
	"database/sql"
	"regexp"
	"time"

	"resourcebroker/internal/disk"
	"resourcebroker/internal/job"
)

// Lease history is a read-only projection, never a deserialized lease record.
type LeaseFilter struct {
	From    int64  `json:"from"`
	To      int64  `json:"to"`
	Acquire string `json:"acquire-id,omitempty"`
	Undated bool   `json:"undated,omitempty"`
	Before  int64  `json:"before,omitempty"`
	Limit   int    `json:"limit,omitempty"`
}

type TimelineFilter struct {
	Acquire string `json:"acquire-id"`
	After   int64  `json:"after,omitempty"`
	Limit   int    `json:"limit,omitempty"`
}

type LeaseSummary struct {
	Disk     *disk.Wait `json:"disk-wait,omitempty"`
	Task     string     `json:"task-id,omitempty"`
	Sequence int64      `json:"sequence"`
	Acquire  string     `json:"acquire-id"`
	State    string     `json:"state"`
	Reason   string     `json:"reason,omitempty"`
	Accepted *int64     `json:"accepted-at-ms"`
	Wait     *int64     `json:"wait-ms"`
	Reserved *int64     `json:"reserved-ms"`
	Lease    *int64     `json:"lease-ms"`
	Cleanup  *int64     `json:"cleanup-ms"`
	Events   int        `json:"events"`
}

type LeasePage struct {
	Leases []LeaseSummary `json:"leases"`
	Next   int64          `json:"next,omitempty"`
}

type LeaseEvent struct {
	Sequence  int64  `json:"sequence"`
	At        int64  `json:"at-ms"`
	Kind      string `json:"kind"`
	State     string `json:"state"`
	Reason    string `json:"reason,omitempty"`
	Expires   *int64 `json:"expires-at-ms,omitempty"`
	Resources int    `json:"resources"`
	Jobs      int    `json:"jobs"`
}

type LeaseTimeline struct {
	Lease  LeaseSummary `json:"lease"`
	Events []LeaseEvent `json:"events"`
	Next   int64        `json:"next,omitempty"`
}

var acquireID = regexp.MustCompile(`^acq_[A-Za-z0-9_-]{1,120}$`)

func leaseState(state string) string {
	switch state {
	case "queued", "offered", "preparing", "granted", "releasing", "quarantined", "released", "failed", "cancelled", "expired", "interrupted":
		return state
	}
	return "unknown"
}

func leaseReason(reason string) string {
	switch reason {
	case "", "disk_low", "disk_unavailable", "disk_recovering", "memory_pressure", "swap_activity", "device_unavailable", "released", "cancelled", "offer_expired", "ttl_expired", "prepare_failed", "prepare_timeout",
		"storage_failure", "cleanup_unconfirmed", "broker_restart", "process_cleanup_pending", "reconciliation_failed", "provider_lost":
		return reason
	}
	return "unknown"
}

// A pre-journal snapshot can supply an acceptance timestamp, but not a
// transition. Restrict the lease page before joining the full event stream.
const leaseBase = `SELECT sequence,acquire_id,state,
 CASE WHEN json_type(record,'$.task-id')='text' THEN substr(json_extract(record,'$.task-id'),1,128) ELSE '' END AS task,
 COALESCE(CASE WHEN json_type(record,'$.accepted-at-ms')='integer' AND json_extract(record,'$.accepted-at-ms')>0
 THEN json_extract(record,'$.accepted-at-ms') END,
 (SELECT at_ms FROM lease_events e WHERE e.acquire_id=l.acquire_id AND kind='state'
 AND state='queued' ORDER BY sequence LIMIT 1)) AS accepted,
 coalesce((SELECT reason FROM lease_events e WHERE e.acquire_id=l.acquire_id ORDER BY sequence DESC LIMIT 1),
 json_extract(record,'$.reason'),'') AS reason FROM leases l`

// Confirm can return a whole offer to the queue. Sum every completed
// queued span, including adjacent spans when only the reason changed.
const leaseSummary = `, spans AS (
 SELECT e.acquire_id,e.sequence,e.at_ms,e.kind,e.state,
 lead(e.at_ms) OVER (PARTITION BY e.acquire_id ORDER BY e.sequence) AS next_ms
 FROM page p CROSS JOIN lease_events e USING(acquire_id)
)
 SELECT p.sequence,p.acquire_id,p.task,p.state,p.reason,p.accepted,count(e.sequence),
 min(e.at_ms) FILTER(WHERE e.kind='state' AND e.state='queued'),
 min(e.at_ms) FILTER(WHERE e.kind='state' AND e.state='offered'),
 min(e.at_ms) FILTER(WHERE e.kind='state' AND e.state='granted'),
 min(e.at_ms) FILTER(WHERE e.kind='state' AND e.state='releasing'),
 min(e.at_ms) FILTER(WHERE e.kind='state' AND e.state IN ('released','cancelled','failed','expired','interrupted')),
 sum(e.next_ms-e.at_ms) FILTER(WHERE e.state='queued'),
 count(*) FILTER(WHERE e.next_ms<e.at_ms)
 FROM page p LEFT JOIN spans e USING(acquire_id)
 GROUP BY p.sequence ORDER BY p.sequence DESC`

func scanLeaseSummary(row interface{ Scan(...any) error }) (LeaseSummary, error) {
	var l LeaseSummary
	var queued, offered, granted, releasing, end, waiting *int64
	var backward int
	err := row.Scan(&l.Sequence, &l.Acquire, &l.Task, &l.State, &l.Reason, &l.Accepted, &l.Events, &queued, &offered, &granted, &releasing, &end, &waiting, &backward)
	interval := func(a, b *int64) *int64 {
		if a == nil || b == nil || *a < 0 || *b < *a {
			return nil
		}
		ms := *b - *a
		return &ms
	}
	if backward == 0 && l.State != "queued" {
		l.Reserved = interval(offered, end)
		if first := interval(queued, offered); first != nil && waiting != nil {
			l.Wait = waiting
			if l.Reserved != nil {
				*l.Reserved -= *waiting - *first
			}
		}
	}
	l.Lease = interval(granted, releasing)
	l.Cleanup = interval(releasing, end)
	l.State, l.Reason = leaseState(l.State), leaseReason(l.Reason)
	return l, err
}

func (s *Store) LeaseHistory(ctx context.Context, f LeaseFilter) (LeasePage, error) {
	p := LeasePage{Leases: []LeaseSummary{}}
	if f.Acquire != "" && !acquireID.MatchString(f.Acquire) || f.Before < 0 || f.Limit < 0 || f.Limit > 100 {
		return p, job.ErrInvalid
	}
	if f.Limit == 0 {
		f.Limit = 25
	}
	where := "1"
	var args []any
	if f.Before > 0 {
		where += " AND sequence<?"
		args = append(args, f.Before)
	}
	if f.Acquire != "" {
		where += " AND acquire_id=?"
		args = append(args, f.Acquire)
	}
	if f.Undated {
		if f.From != 0 || f.To != 0 {
			return p, job.ErrInvalid
		}
		where += " AND accepted IS NULL"
	} else {
		if f.To == 0 {
			f.To = time.Now().UnixMilli() + 1
		}
		if f.From == 0 {
			f.From = f.To - 86400000
		}
		if f.From < 0 || f.To <= f.From || f.To-f.From > 366*86400000 {
			return p, job.ErrInvalid
		}
		where += " AND accepted>=? AND accepted<?"
		args = append(args, f.From, f.To)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	rows, err := s.reader.QueryContext(ctx, `WITH page AS MATERIALIZED (SELECT * FROM (`+leaseBase+`) WHERE `+where+
		` ORDER BY sequence DESC LIMIT ?) `+leaseSummary, append(args, f.Limit+1)...)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for rows.Next() {
		if len(p.Leases) == f.Limit {
			p.Next = p.Leases[f.Limit-1].Sequence
			break
		}
		l, err := scanLeaseSummary(rows)
		if err != nil {
			return p, err
		}
		p.Leases = append(p.Leases, l)
	}
	return p, rows.Err()
}

func (s *Store) LeaseEvents(ctx context.Context, f TimelineFilter) (LeaseTimeline, error) {
	p := LeaseTimeline{Events: []LeaseEvent{}}
	if !acquireID.MatchString(f.Acquire) || f.After < 0 || f.Limit < 0 || f.Limit > 100 {
		return p, job.ErrInvalid
	}
	if f.Limit == 0 {
		f.Limit = 25
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	tx, err := s.reader.BeginTx(ctx, nil)
	if err != nil {
		return p, err
	}
	defer tx.Rollback()
	p.Lease, err = scanLeaseSummary(tx.QueryRowContext(ctx, `WITH page AS (`+leaseBase+` WHERE acquire_id=?) `+leaseSummary, f.Acquire))
	if err == sql.ErrNoRows {
		return p, job.ErrNotFound
	}
	if err != nil {
		return p, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT sequence,at_ms,kind,state,reason,expires_at_ms,json_array_length(resources),json_array_length(jobs)
 FROM lease_events WHERE acquire_id=? AND sequence>? ORDER BY sequence LIMIT ?`, f.Acquire, f.After, f.Limit+1)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for rows.Next() {
		if len(p.Events) == f.Limit {
			p.Next = p.Events[f.Limit-1].Sequence
			break
		}
		var e LeaseEvent
		if err := rows.Scan(&e.Sequence, &e.At, &e.Kind, &e.State, &e.Reason, &e.Expires, &e.Resources, &e.Jobs); err != nil {
			return p, err
		}
		e.State, e.Reason = leaseState(e.State), leaseReason(e.Reason)
		switch e.Kind {
		case "state", "renewed", "resources", "jobs":
		default:
			e.Kind = "unknown"
		}
		p.Events = append(p.Events, e)
	}
	return p, rows.Err()
}
