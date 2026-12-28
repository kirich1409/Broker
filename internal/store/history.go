package store

import (
	"context"
	"strings"
	"time"

	"resourcebroker/internal/job"
)

// History reads have their own bounded, read-only connection. A long report
// cannot hold the admission writer or cause it to wait behind other reports.
type Filter struct {
	From     int64  `json:"from"`
	To       int64  `json:"to"`
	Pool     string `json:"pool,omitempty"`
	Workload string `json:"workload,omitempty"`
	State    string `json:"state,omitempty"`
	Task     string `json:"task-id,omitempty"`
	Before   int64  `json:"before,omitempty"`
	Limit    int    `json:"limit,omitempty"`
}

func (f *Filter) where() (string, []any, error) {
	if f.To == 0 {
		f.To = time.Now().UnixMilli() + 1
	}
	if f.From == 0 {
		f.From = f.To - 86400000
	}
	if f.From < 0 || f.To <= f.From || f.To-f.From > 366*86400000 || f.Before < 0 || f.Limit < 0 || f.Limit > 100 || len(f.Task) > 512 {
		return "", nil, job.ErrInvalid
	}
	if f.Limit == 0 {
		f.Limit = 25
	}
	clauses := []string{"accepted_at_ms>=?", "accepted_at_ms<?"}
	args := []any{f.From, f.To}
	for _, item := range []struct{ col, v string }{{"pool", f.Pool}, {"workload", f.Workload}, {"state", f.State}, {"task_id", f.Task}} {
		if item.v != "" {
			clauses = append(clauses, item.col+"=?")
			args = append(args, item.v)
		}
	}
	return strings.Join(clauses, " AND "), args, nil
}

type Page struct {
	Jobs []job.Job `json:"jobs"`
	Next int64     `json:"next,omitempty"`
}

func (s *Store) Jobs(ctx context.Context, f Filter) (Page, error) {
	where, args, err := f.where()
	if err != nil {
		return Page{}, err
	}
	if f.Before > 0 {
		where += " AND sequence<?"
		args = append(args, f.Before)
	}
	return s.page(ctx, where, args, f.Limit)
}

func (s *Store) OpenJobs(ctx context.Context) (Page, error) {
	return s.page(ctx, "released_at_ms IS NULL", nil, 100)
}

func (s *Store) page(ctx context.Context, where string, args []any, limit int) (Page, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	p := Page{Jobs: []job.Job{}}
	rows, err := s.reader.QueryContext(ctx, "SELECT "+jobColumns+" FROM jobs WHERE "+where+" ORDER BY sequence DESC LIMIT ?", append(args, limit+1)...)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for rows.Next() {
		if len(p.Jobs) == limit {
			p.Next = p.Jobs[limit-1].Sequence
			break
		}
		j, err := scanJob(rows)
		if err != nil {
			return p, err
		}
		p.Jobs = append(p.Jobs, j)
	}
	if err := rows.Close(); err != nil {
		return p, err
	}
	if err := rows.Err(); err != nil {
		return p, err
	}
	attachShadow(ctx, s.reader, p.Jobs)
	return p, nil
}

type Bucket struct {
	Count   int `json:"count"`
	Success int `json:"success"`
	Failed  int `json:"failed"`
}
type Metrics struct {
	Shadow       *ShadowMetrics `json:"memory-shadow,omitempty"`
	From         int64          `json:"from"`
	To           int64          `json:"to"`
	Total        int            `json:"total"`
	Completed    int            `json:"completed"`
	Runs         int            `json:"runs"`
	States       map[string]int `json:"states"`
	MeanWait     *float64       `json:"mean-wait-ms"`
	MeanDuration *float64       `json:"mean-duration-ms"`
	MaxRSS       *int64         `json:"max-rss-bytes"`
	Measured     int            `json:"measured"`
	Buckets      [24]Bucket     `json:"buckets"`
}

func (s *Store) Metrics(ctx context.Context, f Filter) (Metrics, error) {
	where, args, err := f.where()
	if err != nil {
		return Metrics{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	m := Metrics{From: f.From, To: f.To, States: map[string]int{}}
	// Use one read snapshot for the cards, outcome counts and histogram.
	tx, err := s.reader.BeginTx(ctx, nil)
	if err != nil {
		return m, err
	}
	defer tx.Rollback()
	err = tx.QueryRowContext(ctx, `SELECT count(*),count(finished_at_ms),count(started_at_ms),
 avg(started_at_ms-accepted_at_ms),avg(duration_ms),max(peak_rss_bytes),count(peak_rss_bytes)
 FROM jobs WHERE `+where, args...).Scan(&m.Total, &m.Completed, &m.Runs, &m.MeanWait, &m.MeanDuration, &m.MaxRSS, &m.Measured)
	if err != nil {
		return m, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT (accepted_at_ms-?)*24/?,state,count(*) FROM jobs WHERE "+where+" GROUP BY 1,2", append([]any{f.From, f.To - f.From}, args...)...)
	if err != nil {
		return m, err
	}
	defer rows.Close()
	for rows.Next() {
		var bucket, n int
		var state string
		if err := rows.Scan(&bucket, &state, &n); err != nil {
			return m, err
		}
		m.States[state] += n
		b := &m.Buckets[bucket]
		b.Count += n
		switch job.State(state) {
		case job.Succeeded:
			b.Success += n
		case job.Failed, job.TimedOut, job.Interrupted:
			b.Failed += n
		}
	}
	if err := rows.Err(); err != nil {
		return m, err
	}
	m.Shadow = shadowMetrics(ctx, tx, where, args, m.Runs)
	return m, nil
}
