package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"resourcebroker/internal/job"
)

// Fetch at most two records per job in a separate, optional read. A missing
// table or malformed forecast must never hide job state or command output.
func attachShadow(ctx context.Context, db *sql.DB, jobs []job.Job) {
	if len(jobs) == 0 {
		return
	}
	args := make([]any, len(jobs))
	index := make(map[string]*job.Job, len(jobs))
	for i := range jobs {
		args[i] = jobs[i].ID
		index[jobs[i].ID] = &jobs[i]
	}
	rows, err := db.QueryContext(ctx, `SELECT job_id,phase,forecast,observed_bytes FROM memory_results
 WHERE job_id IN (?`+strings.Repeat(",?", len(args)-1)+")", args...)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var id, phase string
		var data []byte
		var actual *int64
		var f job.MemoryForecast
		if rows.Scan(&id, &phase, &data, &actual) != nil || json.Unmarshal(data, &f) != nil || f.Version != forecastVersion {
			continue
		}
		j := index[id]
		if j.Shadow == nil {
			j.Shadow = &job.MemoryShadow{}
		}
		if phase == "blocked" {
			j.Shadow.Blocked = &f
			continue
		}
		j.Shadow.Launch = &f
		if j.Finished == nil {
			f.Outcome = "pending"
		} else if f.Growth == nil {
			f.Outcome = "no_forecast"
		} else if actual != nil && *f.Growth > 0 {
			difference := *actual - *f.Growth
			under := max(int64(0), difference)
			f.Outcome = "scored"
			f.Observed, f.Error, f.Underestimate = actual, &difference, &under
		}
	}
}

type ShadowMetrics struct {
	Forecasted        int      `json:"forecasted"`
	Scored            int      `json:"scored"`
	Pending           int      `json:"pending"`
	Unknown           int      `json:"unknown"`
	Blocked           int      `json:"blocked-unknown"`
	Underestimated    int      `json:"underestimated"`
	Coverage          *float64 `json:"coverage"`
	MeanAbsolute      *float64 `json:"mean-absolute-error-bytes"`
	MeanUnderestimate *float64 `json:"mean-underestimate-bytes"`
	Pressure          int      `json:"elevated-pressure"`
	PressureMeasured  int      `json:"pressure-measured"`
}

func shadowMetrics(ctx context.Context, tx *sql.Tx, where string, args []any, runs int) *ShadowMetrics {
	var m ShadowMetrics
	err := tx.QueryRowContext(ctx, `WITH selected AS (SELECT job_id,
 json_extract(group_memory,'$.max-pressure-level') AS pressure FROM jobs WHERE `+where+`)
 SELECT count(b.job_id), count(CASE WHEN j.pressure IN (2,4) THEN 1 END), count(j.pressure)
 FROM selected j LEFT JOIN memory_forecasts b ON b.job_id=j.job_id AND b.phase='blocked'`, args...).Scan(
		&m.Blocked, &m.Pressure, &m.PressureMeasured)
	if err != nil {
		return nil
	}
	// Keep the results join inside the selected jobs. A left join here
	// makes SQLite materialize the entire measurement history.
	err = tx.QueryRowContext(ctx, `WITH selected AS (SELECT job_id,started_at_ms,finished_at_ms FROM jobs WHERE `+where+`)
 SELECT count(f.growth_bytes),count(f.observed_bytes-f.growth_bytes),
 count(CASE WHEN j.finished_at_ms IS NULL THEN f.growth_bytes END),
 count(CASE WHEN f.observed_bytes>f.growth_bytes THEN 1 END),
 avg(abs(f.observed_bytes-f.growth_bytes)),
 avg(CASE WHEN f.observed_bytes>f.growth_bytes THEN f.observed_bytes-f.growth_bytes END)
 FROM selected j
 JOIN memory_results f ON f.job_id=j.job_id AND f.phase='launch' AND j.started_at_ms IS NOT NULL`, args...).Scan(
		&m.Forecasted, &m.Scored, &m.Pending, &m.Underestimated, &m.MeanAbsolute, &m.MeanUnderestimate)
	if err != nil {
		return nil
	}
	m.Unknown = m.Forecasted - m.Scored - m.Pending
	if runs > 0 {
		coverage := float64(m.Forecasted) / float64(runs)
		m.Coverage = &coverage
	}
	return &m
}
