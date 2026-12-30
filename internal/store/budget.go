package store

import (
	"database/sql"
	"errors"
	"os"
	"sync"
	"time"

	"resourcebroker/internal/job"
	"resourcebroker/internal/leases"
	mb "resourcebroker/internal/memorybudget"
)

// This is deliberately not a version of the deployed schema. Neither
// direction of accidental profile reuse is permitted.
const experimentVersion = 31008

type budgetStore struct {
	mu   sync.Mutex
	lock *os.File
	now  func() time.Time
	*mb.Reader
}

func initExperiment(db *sql.DB, c mb.Config) error {
	var v int
	if err := db.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		return err
	}
	if v == experimentVersion {
		var n int
		return db.QueryRow("SELECT 1 FROM ram_host WHERE node=? AND reserve=? AND capacity=?", c.Node, c.Reserve, c.Limit).Scan(&n)
	}
	if v != 0 {
		return errors.New("expected empty RAM experiment")
	}
	if err := migrate(db); err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`
CREATE TABLE ram_host(node TEXT PRIMARY KEY,reserve INTEGER NOT NULL,capacity INTEGER NOT NULL,
 last INTEGER NOT NULL DEFAULT 0,counted INTEGER NOT NULL DEFAULT 0,streak INTEGER NOT NULL DEFAULT 0,paused INTEGER NOT NULL DEFAULT 0) STRICT;
CREATE TABLE ram_reservations(kind TEXT NOT NULL,run TEXT NOT NULL,peak_bytes INTEGER NOT NULL CHECK(peak_bytes>=0),
 started_ms INTEGER NOT NULL,stopped_ms INTEGER,PRIMARY KEY(kind,run)) STRICT;
CREATE INDEX ram_live ON ram_reservations(kind,run) WHERE stopped_ms IS NULL;
CREATE TABLE ram_bindings(generation TEXT PRIMARY KEY,node TEXT NOT NULL,run TEXT NOT NULL) STRICT;
PRAGMA user_version=31008;`); err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT INTO ram_host(node,reserve,capacity) VALUES(?,?,?)", c.Node, c.Reserve, c.Limit); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) activeBudget() ([]mb.Consumer, error) {
	rows, err := s.reader.Query("SELECT kind,run,peak_bytes,started_ms FROM ram_reservations WHERE stopped_ms IS NULL ORDER BY kind,run")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []mb.Consumer
	for rows.Next() {
		var v mb.Consumer
		v.Node = s.budget.Node
		if err = rows.Scan(&v.Kind, &v.Run, &v.Peak, &v.Started); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Store) AdmitCommand(id, workload string, capacity int, pin *leases.Record, deadline time.Time) (mb.Decision, error) {
	return s.admit(mb.Probe{ID: id, Workload: workload}, deadline, func(tx *sql.Tx) error {
		if err := reserve(tx, id, capacity); err != nil {
			return err
		}
		if pin != nil {
			return writeLease(tx, *pin, false)
		}
		return nil
	})
}

func (s *Store) BeginLease(r leases.Record, deadline time.Time) (mb.Decision, error) {
	if s.budget == nil {
		return mb.Decision{State: "start"}, s.SaveLease(r)
	}
	p := mb.Probe{ID: r.ID}
	for _, h := range r.Held {
		p.Resources = append(p.Resources, mb.Resource{Provider: h.Provider, ID: h.ID, Generation: h.Generation, Cold: h.Cold})
	}
	return s.admit(p, deadline, func(tx *sql.Tx) error {
		var state string
		if err := tx.QueryRow("SELECT state FROM leases WHERE acquire_id=?", r.ID).Scan(&state); err != nil {
			return err
		}
		if state != "offered" {
			return job.ErrConflict
		}
		return writeLease(tx, r, false)
	})
}

// The same lock guards release and both admission paths. Never hold the
// SQLite writer while collecting a sample. After Read the proposal and the
// lifecycle transition share a single BEGIN IMMEDIATE transaction.
func (s *Store) admit(p mb.Probe, deadline time.Time, commit func(*sql.Tx) error) (mb.Decision, error) {
	b := s.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	var err error
	p.Active, err = s.activeBudget()
	if err != nil {
		return mb.Decision{}, err
	}
	f := b.Sample(p)
	tx, err := s.db.Begin()
	if err != nil {
		return mb.Decision{}, err
	}
	defer tx.Rollback()
	var history mb.Checkpoint
	if err = tx.QueryRow("SELECT last,counted,streak,paused FROM ram_host WHERE node=?", b.Node).Scan(&history.Last, &history.Counted, &history.Streak, &history.Paused); err != nil {
		return mb.Decision{}, err
	}
	u := mb.Evaluate(b.Config, p, f, history, b.now().UnixMilli())
	if _, err = tx.Exec("UPDATE ram_host SET last=?,counted=?,streak=?,paused=?", u.Last, u.Counted, u.Streak, u.Paused); err != nil {
		return mb.Decision{}, err
	}
	for _, k := range u.Stop {
		if _, err = tx.Exec(`INSERT INTO ram_reservations(kind,run,peak_bytes,started_ms,stopped_ms)
 VALUES(?,?,0,?,?) ON CONFLICT(kind,run) DO UPDATE SET stopped_ms=excluded.stopped_ms WHERE stopped_ms IS NULL`, k.Kind, k.Run, f.At, f.At); err != nil {
			return mb.Decision{}, err
		}
	}
	for _, e := range u.Observe {
		if _, err = writeConsumer(tx, e); err != nil {
			return mb.Decision{}, err
		}
	}
	d := u.Decision
	if d.State == "start" {
		// A previously stopped key cannot be reactivated. Check the entire
		// set before inserting even one proposed reservation.
		for _, c := range u.Reserve {
			if c.Kind != "instance" {
				continue
			}
			var retired bool
			if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM ram_reservations WHERE kind=? AND run=? AND stopped_ms IS NOT NULL)", c.Kind, c.Run).Scan(&retired); err != nil {
				return mb.Decision{}, err
			}
			if retired {
				d = mb.Decision{State: "rejected", Reason: "lifetime_conflict"}
				break
			}
		}
	}
	if d.State == "start" {
		// If the decision expires during the writes, keep only the independent
		// observations above. A storage error still rolls everything back.
		if _, err = tx.Exec("SAVEPOINT proposal"); err != nil {
			return mb.Decision{}, err
		}
		for _, c := range u.Reserve {
			ok, e := writeConsumer(tx, c)
			if e != nil {
				return mb.Decision{}, e
			}
			if !ok {
				return mb.Decision{}, job.ErrConflict
			}
		}
		for _, r := range p.Resources {
			k := f.Bindings[r.Generation]
			if _, err = tx.Exec("INSERT INTO ram_bindings(generation,node,run) VALUES(?,?,?)", r.Generation, k.Node, k.Run); err != nil {
				return mb.Decision{}, err
			}
		}
		if err = commit(tx); err != nil {
			return mb.Decision{}, err
		}
	}
	now := b.now()
	expired := !now.Before(deadline)
	if d.State == "start" && (expired || len(u.Reserve) > 0 && !f.Fresh(now.UnixMilli())) {
		if _, err = tx.Exec("ROLLBACK TO proposal"); err != nil {
			return mb.Decision{}, err
		}
		// The queue timer or the next explicit Confirm obtains a new frame.
		d = mb.Decision{State: "wait", Reason: "host_unknown"}
	}
	if expired {
		d = mb.Decision{State: "unavailable", Reason: "timeout"}
	}
	if err = tx.Commit(); err != nil {
		return mb.Decision{}, err
	}
	return d, nil
}

func writeConsumer(tx *sql.Tx, c mb.Consumer) (bool, error) {
	r, err := tx.Exec(`INSERT INTO ram_reservations(kind,run,peak_bytes,started_ms) VALUES(?,?,?,?)
 ON CONFLICT(kind,run) DO UPDATE SET peak_bytes=excluded.peak_bytes WHERE stopped_ms IS NULL`, c.Kind, c.Run, c.Peak, c.Started)
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n == 1, err
}
