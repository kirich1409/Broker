package store

import (
	"encoding/json"
	"time"
)

const memoryRetention = 30 * 24 * time.Hour
const memoryBatch = 256

// MemoryCursor belongs to the maintenance loop. Advance past protected
// generations too, so old quarantines cannot starve the next batch.
type MemoryCursor struct{ at, seq int64 }

// Two index seeks also bound work when many rows share one millisecond.
// SQLite can otherwise rescan all ties for the row-value comparison.
const expiredObservations = `WITH candidates AS NOT MATERIALIZED (
 SELECT at_ms,sequence,latest,instance_id,generation
 FROM instance_observations INDEXED BY memory_expiry
 WHERE (latest=0 OR phase='stopped' OR instance_id IS NULL) AND at_ms<?3
)
SELECT at_ms,sequence,
 latest=0 OR (
   NOT EXISTS (SELECT 1 FROM lease_holds h WHERE h.generation=o.generation)
   AND (instance_id IS NULL OR EXISTS (
     SELECT 1 FROM resource_instances r WHERE r.instance_id=o.instance_id AND r.stopped_ms IS NOT NULL)))
 FROM (
   SELECT * FROM candidates WHERE at_ms=?1 AND sequence>?2
   UNION ALL SELECT * FROM candidates WHERE at_ms>?1
   ORDER BY at_ms,sequence LIMIT ?4
 ) o`

// PruneMemory examines at most one page of old details per tick. The writer
// transaction keeps the hold check and deletion in the same snapshot.
func (s *Store) PruneMemory(now time.Time, cursor *MemoryCursor) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.Query(expiredObservations, cursor.at, cursor.seq, now.Add(-memoryRetention).UnixMilli(), memoryBatch)
	if err != nil {
		return err
	}
	defer rows.Close()
	var next MemoryCursor
	var ids []int64
	count := 0
	for rows.Next() {
		var expired bool
		if err = rows.Scan(&next.at, &next.seq, &expired); err != nil {
			return err
		}
		count++
		if expired {
			ids = append(ids, next.seq)
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if len(ids) != 0 {
		data, err := json.Marshal(ids)
		if err != nil {
			return err
		}
		if _, err = tx.Exec("DELETE FROM instance_observations WHERE sequence IN (SELECT value FROM json_each(?))", string(data)); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if count < memoryBatch {
		next = MemoryCursor{}
	}
	*cursor = next
	return nil
}
