package store

import (
	"database/sql"
	"encoding/json"
	"errors"

	"resourcebroker/internal/job"
	"resourcebroker/internal/leases"
)

func writeLease(tx *sql.Tx, r leases.Record) error {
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
	return nil
}

func (s *Store) SaveLease(r leases.Record) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = writeLease(tx, r); err != nil {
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

func (s *Store) PendingLeases() ([]leases.Record, error) {
	rows, err := s.db.Query("SELECT record FROM leases WHERE state IN ('queued','offered','preparing','granted','releasing','quarantined') ORDER BY sequence")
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
	if err = writeLease(tx, r); err != nil {
		return 0, err
	}
	if _, err = tx.Exec("INSERT INTO renewals(request_id,acquire_id,expires_at_ms) VALUES(?,?,?)", key, r.ID, r.ExpiresAt); err != nil {
		return 0, err
	}
	return r.ExpiresAt, tx.Commit()
}
