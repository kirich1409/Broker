package store

import (
	"database/sql"
	"errors"
	"time"

	"resourcebroker/internal/job"
)

func (s *Store) Artifacts(id string) ([]job.Artifact, error) {
	rows, err := s.db.Query("SELECT artifact_id,name,size,sha256,expires_at_ms FROM artifacts WHERE job_id=? ORDER BY rowid", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []job.Artifact
	for rows.Next() {
		f := job.Artifact{JobID: id}
		if err := rows.Scan(&f.ID, &f.Name, &f.Size, &f.SHA256, &f.ExpiresAt); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *Store) Artifact(id string) (job.Artifact, error) {
	f := job.Artifact{ID: id}
	var deleted bool
	err := s.db.QueryRow("SELECT job_id,name,size,sha256,expires_at_ms,deleted FROM artifacts WHERE artifact_id=?", id).Scan(&f.JobID, &f.Name, &f.Size, &f.SHA256, &f.ExpiresAt, &deleted)
	if errors.Is(err, sql.ErrNoRows) {
		err = job.ErrNotFound
	}
	if err == nil && (deleted || f.ExpiresAt <= time.Now().UnixMilli()) {
		err = job.ErrExpired
	}
	return f, err
}
func (s *Store) ArtifactBytes() (int64, error) {
	var size int64
	err := s.db.QueryRow("SELECT coalesce(sum(size),0) FROM artifacts WHERE deleted=0").Scan(&size)
	return size, err
}
func (s *Store) Expired(logs bool) ([]string, error) {
	query := "SELECT DISTINCT job_id FROM artifacts WHERE deleted=0 AND expires_at_ms<=? LIMIT 512"
	if logs {
		query = "SELECT job_id FROM jobs WHERE log_expires_at_ms<=? AND released_at_ms IS NOT NULL LIMIT 512"
	}
	rows, err := s.db.Query(query, time.Now().UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
func (s *Store) Deleted(id string, logs bool) error {
	query := "UPDATE artifacts SET deleted=1 WHERE job_id=?"
	if logs {
		query = "UPDATE jobs SET log_expires_at_ms=NULL WHERE job_id=?"
	}
	_, err := s.db.Exec(query, id)
	return err
}
