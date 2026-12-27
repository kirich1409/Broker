package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"

	"resourcebroker/internal/leases"
	"resourcebroker/internal/providers"
)

const memoryFreshness = 60 * time.Second

// IDs are opaque and global to the profile. Neither a provider slot nor a
// lease generation is a launch ID. Do not copy raw driver identifiers.
func opaqueID(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:16])
}

type observation struct {
	provider, instance, generation string
	node, source, phase            string
	sample                         int64
	measured, forecast             *int64
}

func evidence(provider, phase string, m *providers.Memory, now int64) observation {
	o := observation{provider: provider, phase: phase, source: "provider"}
	if m == nil || m.Node == "" {
		return o
	}
	if m.Synthetic {
		o.source = "synthetic"
	}
	o.node = m.Node
	if o.node != "local" {
		o.node = "external_" + opaqueID(o.node)
	}
	if m.RunID == "" {
		return o
	}
	o.instance = "run_" + opaqueID(o.source+":"+o.node+":"+m.RunID)
	if m.At <= 0 || m.At > now+5000 {
		return o
	}
	o.sample = m.At
	if m.At < now-memoryFreshness.Milliseconds() {
		return o
	}
	o.measured, o.forecast = m.Footprint, m.Forecast
	if m.Stopped {
		o.phase = "stopped"
		o.measured, o.forecast = new(int64), new(int64)
	}
	return o
}

// Link the original preparation to the eventual launch. The relationship
// survives release, including a failed preparation that left a process alive.
func (o observation) save(tx *sql.Tx, id string, now int64) error {
	var last int64
	if o.instance != "" {
		if o.generation != "" {
			// A mismatched reply cannot move a generation to a new launch
			// or confirm the shutdown of an unrelated process.
			var linked string
			err := tx.QueryRow("SELECT instance_id FROM instance_leases WHERE generation=? AND instance_id IS NOT NULL", o.generation).Scan(&linked)
			if err == nil && linked != o.instance {
				return nil
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		var stopped *int64
		err := tx.QueryRow("SELECT last_sample_ms,stopped_ms FROM resource_instances WHERE instance_id=?", o.instance).Scan(&last, &stopped)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if stopped != nil {
			return nil
		}
		_, err = tx.Exec(`INSERT INTO resource_instances(instance_id,node,source,first_seen_ms,last_sample_ms,stopped_ms)
 VALUES(?,?,?,?,?,CASE WHEN ?='stopped' THEN ? END)
 ON CONFLICT(instance_id) DO UPDATE SET last_sample_ms=excluded.last_sample_ms,stopped_ms=excluded.stopped_ms
 WHERE excluded.last_sample_ms>=resource_instances.last_sample_ms`,
			o.instance, o.node, o.source, now, o.sample, o.phase, o.sample)
		if err != nil {
			return err
		}
	}
	if o.generation != "" {
		_, err := tx.Exec(`INSERT INTO instance_leases(generation,acquire_id,instance_id) VALUES(?,?,nullif(?,''))
 ON CONFLICT(generation) DO UPDATE SET instance_id=coalesce(instance_leases.instance_id,excluded.instance_id)`, o.generation, id, o.instance)
		if err != nil {
			return err
		}
		if o.instance != "" {
			if _, err = tx.Exec("UPDATE instance_observations SET latest=0 WHERE generation=? AND instance_id IS NULL AND latest=1", o.generation); err != nil {
				return err
			}
		}
	}
	if o.instance != "" {
		// Generation linkage is independent of sample order. In particular a
		// second provider may confirm its lease with a slightly older reading.
		if o.phase == "stopped" && o.sample >= last {
			if _, err := tx.Exec("DELETE FROM instance_sources WHERE instance_id=?", o.instance); err != nil {
				return err
			}
		} else if o.measured != nil && o.phase != "stopped" {
			if _, err := tx.Exec(`INSERT INTO instance_sources(provider,instance_id,sample_ms) VALUES(?,?,?)
 ON CONFLICT(provider,instance_id) DO UPDATE SET sample_ms=max(sample_ms,excluded.sample_ms)`, o.provider, o.instance, o.sample); err != nil {
				return err
			}
		} else if o.measured == nil && (o.sample == 0 || o.sample >= last) {
			if _, err := tx.Exec("DELETE FROM instance_sources WHERE provider=? AND instance_id=?", o.provider, o.instance); err != nil {
				return err
			}
			var other string
			err := tx.QueryRow("SELECT provider FROM instance_sources WHERE instance_id=? AND sample_ms>=? ORDER BY sample_ms DESC LIMIT 1", o.instance, now-memoryFreshness.Milliseconds()).Scan(&other)
			if err == nil {
				_, err = tx.Exec("UPDATE instance_observations SET provider=? WHERE latest=1 AND instance_id=?", other, o.instance)
				return err
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if o.sample != 0 && o.sample < last {
			return nil
		}
	}
	quality := "complete"
	if o.measured == nil {
		quality = "unavailable"
	} else if o.forecast == nil {
		quality = "partial"
	}
	// Keep transitions and changes in values. A repeated list with identical
	// values only advances freshness, never appends another sample.
	var seq int64
	var duplicate bool
	where, key := "instance_id=?", o.instance
	if key == "" {
		where, key = "instance_id IS NULL AND generation=?", o.generation
	}
	err := tx.QueryRow(`SELECT sequence,phase=? AND (generation IS nullif(?,'') OR
 generation IN (SELECT generation FROM instance_leases WHERE acquire_id=?)) AND measured_bytes IS ? AND forecast_bytes IS ?
 FROM instance_observations WHERE latest=1 AND `+where, o.phase, o.generation, id, o.measured, o.forecast, key).Scan(&seq, &duplicate)
	if err == nil {
		if duplicate {
			_, err = tx.Exec("UPDATE instance_observations SET sample_ms=nullif(?,0),provider=? WHERE sequence=?", o.sample, o.provider, seq)
			return err
		}
		if _, err = tx.Exec("UPDATE instance_observations SET latest=0 WHERE sequence=?", seq); err != nil {
			return err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	_, err = tx.Exec(`INSERT INTO instance_observations(at_ms,sample_ms,provider,instance_id,generation,node,source,phase,quality,measured_bytes,forecast_bytes)
 VALUES(?,nullif(?,0),?,nullif(?,''),nullif(?,''),?,?,?,?,?,?)`, now, o.sample, o.provider, o.instance, o.generation, o.node, o.source, o.phase, quality, o.measured, o.forecast)
	return err
}

func (s *Store) ObserveLease(id, phase string, a leases.Assignment) error {
	now := time.Now().UnixMilli()
	o := evidence(a.Provider, phase, a.Memory, now)
	if o.node == "" || (phase == "offered" && (!a.Cold || o.instance != "")) {
		return nil
	}
	o.generation = a.Generation
	if o.instance == "" {
		if !a.Cold || (phase != "offered" && phase != "preparing") {
			return nil
		}
		o.measured, o.forecast = new(int64), a.Memory.Forecast
		if phase == "offered" {
			o.forecast = new(int64)
		}
	} else if phase == "releasing" && o.phase != "stopped" {
		// This is the assignment cached at grant time, not a new sample. In
		// particular a revoked lease cannot restore the last connected value.
		o.measured, o.forecast, o.sample = nil, nil, 0
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = o.save(tx, id, now); err != nil {
		return err
	}
	return tx.Commit()
}

// A missing item is evidence of a gap, never evidence of process exit.
func (s *Store) ObserveCatalog(provider string, items []providers.Resource) error {
	now := time.Now().UnixMilli()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT instance_id,node,source FROM instance_observations WHERE latest=1 AND provider=? AND instance_id IS NOT NULL AND phase NOT IN ('missing','stopped')
 UNION SELECT instance_id,node,source FROM resource_instances JOIN instance_sources USING(instance_id) WHERE provider=?`, provider, provider)
	if err != nil {
		return err
	}
	defer rows.Close()
	missing := map[string]observation{}
	for rows.Next() {
		o := observation{provider: provider, phase: "missing"}
		if err = rows.Scan(&o.instance, &o.node, &o.source); err != nil {
			return err
		}
		missing[o.instance] = o
	}
	if err = rows.Err(); err != nil {
		return err
	}
	// A provider may expose several resources backed by one process. Pick
	// one observation per launch, independent of list order on a replay.
	seen := map[string]providers.Resource{}
	for _, r := range items {
		o := evidence(provider, r.State, r.Memory, now)
		if o.instance == "" {
			continue
		}
		delete(missing, o.instance)
		if prev, ok := seen[o.instance]; ok {
			p := evidence(provider, prev.State, prev.Memory, now)
			if p.sample > o.sample || (p.sample == o.sample && (p.phase == "stopped" || (o.phase != "stopped" && prev.ID < r.ID))) {
				continue
			}
		}
		seen[o.instance] = r
	}
	for _, r := range seen {
		o := evidence(provider, r.State, r.Memory, now)
		var id, state string
		if r.Generation != "" {
			err = tx.QueryRow(`SELECT acquire_id,state FROM lease_holds JOIN leases USING(acquire_id)
 WHERE provider=? AND resource=? AND generation=?`, provider, r.ID, r.Generation).Scan(&id, &state)
			if err == nil {
				o.generation = r.Generation
				if r.State == "busy" && o.phase != "stopped" {
					o.phase = state
				}
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if err = o.save(tx, id, now); err != nil {
			return err
		}
	}
	for _, o := range missing {
		if err = o.save(tx, "", now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// The summary is bounded and never includes raw driver descriptors, addresses,
// lease tokens, slot names or process IDs.
type InstanceMemory struct {
	Instance      string `json:"instance-id,omitempty"`
	Acquire       string `json:"acquire-id,omitempty"`
	Node          string `json:"node"`
	Source        string `json:"source"`
	Phase         string `json:"phase"`
	Quality       string `json:"quality"`
	At            int64  `json:"at-ms"`
	Measured      *int64 `json:"measured-bytes"`
	Forecast      *int64 `json:"forecast-bytes"`
	Growth        *int64 `json:"growth-bytes"`
	Contribution  *int64 `json:"contribution-bytes"`
	Underestimate *int64 `json:"underestimate-bytes"`
}

type MemoryReport struct {
	Items      []InstanceMemory `json:"items"`
	Truncated  bool             `json:"truncated"`
	Incomplete bool             `json:"incomplete"`
}

func (s *Store) InstanceMemory(ctx context.Context) (*MemoryReport, error) {
	rows, err := s.reader.QueryContext(ctx, `SELECT coalesce(instance_id,''),coalesce(acquire_id,''),node,source,phase,quality,coalesce(sample_ms,at_ms),
 measured_bytes,forecast_bytes,growth_bytes,contribution_bytes,underestimate_bytes FROM current_instance_memory ORDER BY sequence DESC LIMIT 101`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	report := &MemoryReport{Items: []InstanceMemory{}}
	now := time.Now().UnixMilli()
	for rows.Next() {
		if len(report.Items) == 100 {
			report.Truncated = true
			break
		}
		var i InstanceMemory
		if err = rows.Scan(&i.Instance, &i.Acquire, &i.Node, &i.Source, &i.Phase, &i.Quality, &i.At, &i.Measured, &i.Forecast, &i.Growth, &i.Contribution, &i.Underestimate); err != nil {
			return nil, err
		}
		if i.At < now-memoryFreshness.Milliseconds() || i.At > now+5000 {
			i.Quality = "stale"
			i.Measured, i.Forecast, i.Growth, i.Contribution, i.Underestimate = nil, nil, nil, nil, nil
		}
		report.Items = append(report.Items, i)
	}
	return report, rows.Err()
}
