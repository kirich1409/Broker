package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"resourcebroker/internal/host"
	"resourcebroker/internal/job"
)

const (
	forecastVersion = "group-median-v1"
	sampleLimit     = 20
	minSamples      = 3
	historyWindow   = 30 * 24 * time.Hour
	shadowReserve   = 64 << 20 // experimental floor, never a reservation
)

func jvmCommand(path string) bool {
	switch strings.ToLower(filepath.Base(path)) {
	case "gradle", "gradlew", "gradle.bat", "gradlew.bat", "java", "javaw", "kotlinc", "mvnd":
		return true
	}
	return false
}

func sharedJVM(args []string) bool {
	if jvmCommand(args[0]) {
		return true
	}
	switch filepath.Base(args[0]) {
	case "sh", "bash", "zsh", "fish", "env", "command", "exec":
		// Conservatively recognize common literal shell and env wrappers.
		// Never evaluate or expand the supplied command.
		for _, arg := range args[1:] {
			for _, word := range strings.FieldsFunc(arg, func(r rune) bool {
				return strings.ContainsRune(" \t\r\n;|&'\"()", r)
			}) {
				if jvmCommand(word) {
					return true
				}
			}
		}
	}
	for _, arg := range args[1:] {
		if arg == "--daemon" || arg == "--no-daemon" || (strings.Contains(arg, "/") && jvmCommand(arg)) {
			return true
		}
	}
	return false
}

// forecastKey deliberately excludes the task, request, lease and injected
// targets. Directory identities distinguish replacements at the same path.
func forecastKey(w job.Workspace, r job.SubmitRequest) []byte {
	// Even --no-daemon may use an existing Kotlin compiler. Do not teach
	// the model that a small client is the entire build.
	if sharedJVM(r.Argv) {
		return nil
	}
	key := struct {
		Workspace             job.Workspace
		Workload, Temperature string
		Lease                 bool
		Argv                  []string
		Env                   map[string]string `json:",omitempty"`
	}{w, r.Workload, r.Temperature, r.LeaseID != "", r.Argv, r.Env}
	data, _ := json.Marshal(key)
	digest := sha256.Sum256(data)
	return digest[:]
}

func (s *Store) training(ctx context.Context, key []byte, at int64) ([]int64, error) {
	// Limit before filtering bad measurements. Sparse coverage must not
	// cause an unbounded search through older or failed runs.
	rows, err := s.db.QueryContext(ctx, `SELECT CASE WHEN finished_at_ms<=? THEN observed_bytes END FROM memory_results
 WHERE phase='launch' AND version=? AND cohort=? AND at_ms BETWEEN ? AND ?
 ORDER BY at_ms DESC LIMIT ?`, at, forecastVersion, key, at-historyWindow.Milliseconds(), at, sampleLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var peaks []int64
	for rows.Next() {
		var peak *int64
		if err := rows.Scan(&peak); err != nil {
			return nil, err
		}
		if peak != nil {
			peaks = append(peaks, *peak)
		}
	}
	return peaks, rows.Err()
}

// One row per live launch (or pending cold preparation) from the instance
// ledger. Free pages already reflect measured memory, so only add growth.
func (s *Store) instanceGrowth(ctx context.Context, at int64) *int64 {
	var growth *int64
	err := s.db.QueryRowContext(ctx, `WITH visible AS MATERIALIZED
 (SELECT instance_id,generation,source,phase,quality,coalesce(sample_ms,at_ms) AS sample,growth_bytes
 FROM current_instance_memory ORDER BY sequence DESC LIMIT 101)
 SELECT CASE WHEN count(*)<=100
 AND count(*)=count(CASE WHEN quality='complete' AND source='provider' AND phase<>'missing'
 AND sample BETWEEN ? AND ? AND growth_bytes>=0 THEN 1 END)
 AND NOT EXISTS (SELECT 1 FROM lease_holds h JOIN leases l USING(acquire_id)
 LEFT JOIN instance_leases a USING(generation) WHERE l.state<>'offered'
 AND NOT EXISTS (SELECT 1 FROM visible v WHERE v.instance_id=a.instance_id OR v.generation=h.generation))
 THEN coalesce(sum(growth_bytes),0) END FROM visible`, at-memoryFreshness.Milliseconds(), at).Scan(&growth)
	if err != nil {
		return nil
	}
	return growth
}

func recommend(f *job.MemoryForecast, peaks []int64) {
	count := len(peaks)
	f.Samples = &count
	f.Decision, f.Reason = "insufficient", "history_short"
	if len(peaks) < minSamples {
		return
	}
	slices.Sort(peaks)
	mid := len(peaks) / 2
	peak := peaks[mid]
	if len(peaks)%2 == 0 {
		peak = peaks[mid-1] + (peak-peaks[mid-1])/2
	}
	f.Peak, f.Growth = &peak, &peak // new group, M=0
	h := f.Host
	switch {
	case h.Free == nil || h.Pressure == nil || (*h.Pressure != 1 && *h.Pressure != 2 && *h.Pressure != 4) || h.At > f.At || f.At-h.At > 1000:
		f.Reason = "host_unavailable"
	case h.InstanceGrowth == nil:
		f.Reason = "instance_growth_unknown"
	case h.OtherJobs > 0:
		f.Reason = "active_growth_unknown"
	case *h.Pressure != 1:
		f.Decision, f.Reason = "wait", "memory_pressure"
	case *h.InstanceGrowth > math.MaxInt64-peak || *h.Free-h.Reserve < peak+*h.InstanceGrowth:
		f.Decision, f.Reason = "wait", "low_headroom"
	default:
		f.Decision, f.Reason = "start", "fits_estimate"
	}
}

// Forecast observes a decision already made by concurrency. Its separate
// statement cannot roll back a claim or prevent the coordinator from running.
func (s *Store) Forecast(id, blocked string, w job.Workspace, r job.SubmitRequest, other int, missing bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	phase := "launch"
	if blocked != "" {
		phase = "blocked"
	}
	now := time.Now().UnixMilli()
	f := job.MemoryForecast{Scope: "process-group", Version: forecastVersion, BlockedBy: blocked,
		Decision: "insufficient", Outcome: "unknown"}
	f.Host = job.MemorySnapshot{At: now, Free: host.FreeBytes(), Reserve: shadowReserve, Pressure: host.Pressure(), OtherJobs: other}
	if !missing {
		f.Host.InstanceGrowth = s.instanceGrowth(ctx, now)
	}
	key := forecastKey(w, r)
	f.At = time.Now().UnixMilli()
	if key == nil {
		f.Reason = "shared_jvm_unknown"
	} else if peaks, err := s.training(ctx, key, f.At); err != nil {
		f.Reason = "history_unavailable"
	} else {
		recommend(&f, peaks)
	}
	data, err := json.Marshal(f)
	if err != nil {
		return
	}
	_, _ = s.db.ExecContext(ctx, `INSERT INTO memory_forecasts(job_id,phase,cohort,forecast)
 VALUES(?,?,?,?) ON CONFLICT(job_id,phase) DO NOTHING`, id, phase, key, string(data))
}
