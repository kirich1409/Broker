package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"resourcebroker/internal/job"
	"resourcebroker/internal/scheduler"
)

type queryer interface{ QueryRow(string, ...any) *sql.Row }

func replay(db queryer, key string, digest []byte) (job.Receipt, error) {
	var r job.Receipt
	var saved []byte
	err := db.QueryRow("SELECT job_id,state,request_digest,coalesce(reason,'') FROM jobs WHERE request_id=?", key).Scan(&r.ID, &r.State, &saved, &r.Reason)
	if errors.Is(err, sql.ErrNoRows) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	if !bytes.Equal(saved, digest) {
		return r, job.ErrConflict
	}
	r.Replayed = true
	return r, nil
}

func (s *Store) Replay(key string, digest []byte) (job.Receipt, error) {
	return replay(s.db, key, digest)
}

// The coordinator serializes submissions and keeps pending argv and env in
// memory only. Recovery never replays a queued external command.
func (s *Store) Enqueue(req job.SubmitRequest, digest []byte, claim scheduler.Claim, timeout time.Duration) (job.Receipt, error) {
	r := job.Receipt{ID: job.ID("job"), State: job.Queued}
	_, err := s.db.Exec(`INSERT INTO jobs(job_id,task_id,request_id,request_digest,workload,pool,tool,root_path,cwd,root_key,timeout_ns,temperature,state,accepted_at_ms)
 VALUES(?,NULLIF(?,''),?,?,?,?,?,?,?,NULLIF(?,''),?,NULLIF(?,''),'queued',?)`,
		r.ID, req.TaskID, req.RequestID, digest, req.Workload, claim.Pool, filepath.Base(req.Argv[0]), req.Root, req.CWD, claim.Root, int64(timeout), req.Temperature, time.Now().UnixMilli())
	return r, err
}

func (s *Store) Usage() (scheduler.Usage, error) {
	u := scheduler.Empty()
	rows, err := s.db.Query("SELECT pool,coalesce(root_key,'') FROM jobs WHERE state<>'queued' AND released_at_ms IS NULL")
	if err != nil {
		return u, err
	}
	defer rows.Close()
	for rows.Next() {
		var c scheduler.Claim
		if err := rows.Scan(&c.Pool, &c.Root); err != nil {
			return u, err
		}
		u.Hold(c)
	}
	return u, rows.Err()
}

func (s *Store) Waiting(id, reason string) error {
	_, err := s.db.Exec("UPDATE jobs SET reason=? WHERE job_id=? AND state='queued'", reason, id)
	return err
}

// This single conditional update commits both the pool and workspace claim.
// The partial unique index on root_key also covers unfinished cleanup.
func (s *Store) Reserve(id string, capacity int) error {
	return reserve(s.db, id, capacity)
}
func reserve(db interface {
	Exec(string, ...any) (sql.Result, error)
}, id string, capacity int) error {
	res, err := db.Exec(`UPDATE jobs AS j SET state='starting',reason=NULL WHERE job_id=? AND state='queued' AND
  (SELECT count(*) FROM jobs h WHERE h.pool=j.pool AND h.state<>'queued' AND h.released_at_ms IS NULL) < ?`, id, capacity)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return job.ErrBusy
	}
	return err
}

const jobColumns = `sequence,job_id,coalesce(task_id,''),state,accepted_at_ms,started_at_ms,finished_at_ms,
 finished_at_ms IS NOT NULL AND released_at_ms IS NULL,reason,exit_code,term_signal,duration_ms,peak_rss_bytes,
 stdout_truncated,stderr_truncated,workload,pool,tool,temperature,log_expires_at_ms,
 coalesce(started_at_ms,finished_at_ms)-accepted_at_ms,group_memory`

func scanJob(row interface{ Scan(...any) error }) (job.Job, error) {
	j := job.Job{Scope: "process"}
	var memory []byte
	err := row.Scan(&j.Sequence, &j.ID, &j.TaskID, &j.State, &j.Accepted, &j.Started, &j.Finished, &j.CleanupPending, &j.Reason,
		&j.ExitCode, &j.Signal, &j.DurationMS, &j.PeakRSS, &j.StdoutTruncated, &j.StderrTruncated, &j.Workload, &j.Pool, &j.Tool, &j.Temperature, &j.LogExpiresAt, &j.WaitMS, &memory)
	if err == nil && memory != nil {
		err = json.Unmarshal(memory, &j.GroupMemory)
	}
	if errors.Is(err, sql.ErrNoRows) {
		err = job.ErrNotFound
	}
	return j, err
}

func (s *Store) Status(id string) (job.Job, error) {
	j, err := scanJob(s.db.QueryRow("SELECT "+jobColumns+" FROM jobs WHERE job_id=?", id))
	if err == nil && j.State == job.Succeeded {
		j.Artifacts, err = s.Artifacts(id)
	}
	if err == nil {
		items := []job.Job{j}
		attachShadow(context.Background(), s.db, items)
		j = items[0]
	}
	return j, err
}

type Outstanding struct {
	ID, TaskID, Pool, Root string
	Process                job.ProcessIdentity
	State                  job.State
}

func (s *Store) Unreleased() ([]Outstanding, error) {
	rows, err := s.db.Query(`SELECT job_id,coalesce(task_id,''),pool,coalesce(root_key,''),state,coalesce(pid,0),coalesce(pgid,0),coalesce(process_start_us,0)
 FROM jobs WHERE released_at_ms IS NULL ORDER BY sequence`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []Outstanding
	for rows.Next() {
		var o Outstanding
		p := &o.Process
		if err := rows.Scan(&o.ID, &o.TaskID, &o.Pool, &o.Root, &o.State, &p.PID, &p.PGID, &p.StartUS); err != nil {
			return nil, err
		}
		all = append(all, o)
	}
	return all, rows.Err()
}
func (s *Store) Start(id string, p job.ProcessIdentity) error {
	result, err := s.db.Exec(`
		UPDATE jobs SET state='running', pid=?, pgid=?, process_start_us=?, started_at_ms=?
		WHERE job_id=? AND state='starting'`, p.PID, p.PGID, p.StartUS, time.Now().UnixMilli(), id)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("unexpected launch state for %s", id)
	}
	return nil
}

func (s *Store) Publishing(id string) error {
	_, err := s.db.Exec("UPDATE jobs SET state='publishing' WHERE job_id=? AND state='running'", id)
	return err
}

// No part of a bundle is visible before successful command completion.
func (s *Store) Finish(id string, state job.State, o job.Outcome, files []job.Artifact, retention time.Duration) error {
	var memory *string
	if o.GroupMemory != nil {
		data, err := json.Marshal(o.GroupMemory)
		if err != nil {
			return err
		}
		value := string(data)
		memory = &value
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now()
	// A queued job has never held a slot. Set released_at_ms in the same
	// update that leaves the queue so it cannot enter the exclusive root
	// index, even transiently, while another build owns that root.
	res, err := tx.Exec(`UPDATE jobs SET state=?,reason=?,exit_code=?,term_signal=?,duration_ms=?,peak_rss_bytes=?,group_memory=?,
 stdout_truncated=?,stderr_truncated=?,finished_at_ms=?,log_expires_at_ms=?,
 released_at_ms=CASE WHEN state='queued' THEN ? ELSE released_at_ms END
 WHERE job_id=? AND finished_at_ms IS NULL`, state, o.Reason, o.ExitCode, o.Signal, o.DurationMS, o.PeakRSS, memory, o.StdoutTruncated, o.StderrTruncated, now.UnixMilli(), now.Add(retention).UnixMilli(), now.UnixMilli(), id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	for _, f := range files {
		if state != job.Succeeded || f.JobID != id {
			return errors.New("invalid publication")
		}
		if _, err = tx.Exec("INSERT INTO artifacts(artifact_id,job_id,name,size,sha256,expires_at_ms) VALUES(?,?,?,?,?,?)", f.ID, id, f.Name, f.Size, f.SHA256, f.ExpiresAt); err != nil {
			return err
		}
	}
	return tx.Commit()
}
func (s *Store) Release(id string) error {
	const release = "UPDATE jobs SET released_at_ms=? WHERE job_id=? AND finished_at_ms IS NOT NULL AND released_at_ms IS NULL"
	if s.budget != nil {
		s.budget.mu.Lock()
		defer s.budget.mu.Unlock()
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err = tx.Exec(release, time.Now().UnixMilli(), id); err != nil {
			return err
		}
		if _, err = tx.Exec("DELETE FROM ram_reservations WHERE kind='group' AND run=? AND EXISTS(SELECT 1 FROM jobs WHERE job_id=? AND released_at_ms IS NOT NULL)", id, id); err != nil {
			return err
		}
		return tx.Commit()
	}
	_, err := s.db.Exec(release, time.Now().UnixMilli(), id)
	return err
}
