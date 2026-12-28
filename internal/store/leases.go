package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"resourcebroker/internal/job"
	"resourcebroker/internal/leases"
)

// Keep the event and live reservations in the same transaction. Project only
// diagnostic fields, never bearer credentials, connection data or record hashes.
func appendLeaseEvent(tx *sql.Tx, r leases.Record, renewed bool) error {
	keys := make([]leases.Key, 0, len(r.Held))
	for _, h := range r.Held {
		keys = append(keys, h.Key)
	}
	resources, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	jobs, err := json.Marshal(append([]string{}, r.Jobs...))
	if err != nil {
		return err
	}
	var state, reason, held, linked string
	err = tx.QueryRow(`SELECT state,reason,resources,jobs FROM lease_events
        WHERE acquire_id=? ORDER BY sequence DESC LIMIT 1`, r.ID).Scan(&state, &reason, &held, &linked)
	var kind string
	switch {
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return err
	case renewed:
		kind = "renewed"
	case err != nil || state != r.State || reason != r.Reason:
		kind = "state"
	case held != string(resources):
		kind = "resources"
	case linked != string(jobs):
		kind = "jobs"
	default:
		return nil
	}
	_, err = tx.Exec(`INSERT INTO lease_events(acquire_id,at_ms,kind,state,reason,expires_at_ms,resources,jobs)
        VALUES(?,?,?,?,?,NULLIF(?,0),?,?)`, r.ID, time.Now().UnixMilli(), kind, r.State, r.Reason, r.ExpiresAt, string(resources), string(jobs))
	return err
}

func writeLease(tx *sql.Tx, r leases.Record, renewed bool) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO leases(acquire_id,request_id,state,record) VALUES(?,?,?,?)
 ON CONFLICT(acquire_id) DO UPDATE SET state=excluded.state,record=excluded.record`, r.ID, r.Request.RequestID, r.State, string(data))
	if err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM lease_holds WHERE acquire_id=?", r.ID); err != nil {
		return err
	}
	for _, h := range r.Held {
		if _, err = tx.Exec("INSERT INTO lease_holds(provider,resource,generation,acquire_id) VALUES(?,?,?,?)", h.Provider, h.ID, h.Generation, r.ID); err != nil {
			return err
		}
	}
	return appendLeaseEvent(tx, r, renewed)
}

func (s *Store) SaveLease(r leases.Record) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = writeLease(tx, r, false); err != nil {
		return err
	}
	return tx.Commit()
}

func readLease(row interface{ Scan(...any) error }) (leases.Record, error) {
	var r leases.Record
	var raw string
	err := row.Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return r, job.ErrNotFound
	}
	if err == nil {
		err = json.Unmarshal([]byte(raw), &r)
	}
	return r, err
}

func (s *Store) LeaseByID(id string) (leases.Record, error) {
	return readLease(s.db.QueryRow("SELECT record FROM leases WHERE acquire_id=?", id))
}
func (s *Store) LeaseByRequest(id string) (leases.Record, error) {
	return readLease(s.db.QueryRow("SELECT record FROM leases WHERE request_id=?", id))
}

const pendingLeases = " FROM leases WHERE state IN ('queued','offered','preparing','granted','releasing','quarantined')"

func (s *Store) PendingLeases() ([]leases.Record, error) {
	rows, err := s.db.Query("SELECT record" + pendingLeases + " ORDER BY sequence")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []leases.Record
	for rows.Next() {
		r, err := readLease(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) RenewLease(r leases.Record, key string) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var id string
	var until int64
	err = tx.QueryRow("SELECT acquire_id,expires_at_ms FROM renewals WHERE request_id=?", key).Scan(&id, &until)
	if err == nil {
		if id != r.ID {
			return 0, job.ErrConflict
		}
		return until, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if err = writeLease(tx, r, true); err != nil {
		return 0, err
	}
	if _, err = tx.Exec("INSERT INTO renewals(request_id,acquire_id,expires_at_ms) VALUES(?,?,?)", key, r.ID, r.ExpiresAt); err != nil {
		return 0, err
	}
	return r.ExpiresAt, tx.Commit()
}
