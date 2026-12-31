package coordinator

import (
	"context"
	"errors"
	"fmt"
	"log"
	"reflect"
	"slices"
	"time"

	"resourcebroker/internal/config"
	"resourcebroker/internal/executor"
	"resourcebroker/internal/host"
	"resourcebroker/internal/job"
	"resourcebroker/internal/leases"
	"resourcebroker/internal/store"
)

type Pool struct {
	Name      string   `json:"name"`
	Workloads []string `json:"workloads"`
	Capacity  int      `json:"capacity"`
	Used      int      `json:"used"`
	Queued    int      `json:"queued"`
}
type Overview struct {
	Guard         *host.GuardView     `json:"pressure-guard,omitempty"`
	Instances     *store.MemoryReport `json:"instance-memory,omitempty"`
	Host          *host.Sample        `json:"host,omitempty"`
	Revision      int64               `json:"revision"`
	Uptime        int64               `json:"uptime-ms"`
	RSS           int64               `json:"rss-bytes"`
	Pools         []Pool              `json:"pools"`
	Leases        leases.Snapshot     `json:"leases"`
	Active        store.Page          `json:"active"`
	ArtifactBytes int64               `json:"artifact-bytes"`
	Quota         int64               `json:"quota-bytes"`
	Problem       string              `json:"problem,omitempty"`
}

func (c *Coordinator) poolsLocked(cfg config.Profile) ([]Pool, error) {
	u, err := c.db.Usage()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(cfg.Pools))
	for name := range cfg.Pools {
		names = append(names, name)
	}
	slices.Sort(names)
	pools := make([]Pool, 0, len(names))
	for _, name := range names {
		p := Pool{Name: name, Capacity: cfg.Pools[name].Capacity, Used: u.Pools[name], Workloads: []string{}}
		for k, w := range cfg.Workloads {
			if w.Pool == name {
				p.Workloads = append(p.Workloads, k)
			}
		}
		slices.Sort(p.Workloads)
		for _, q := range c.queue {
			if q.claim.Pool == name {
				p.Queued++
			}
		}
		pools = append(pools, p)
	}
	return pools, nil
}

func (c *Coordinator) Overview(ctx context.Context) (Overview, error) {
	// Start configured providers on demand. Only public resource descriptors
	// are exposed. A filtered page excludes argv, cwd, tokens and all logs.
	l := c.Leases.Snapshot(true)
	c.mu.Lock()
	v := Overview{Guard: c.guardView.Load(), Host: c.hostSample.Load(), Revision: c.revision, Uptime: time.Since(c.started).Milliseconds(), RSS: executor.CurrentRSS(), Leases: l, Quota: c.profile.Artifacts.QuotaBytes, Problem: c.configIssue}
	var err error
	v.Pools, err = c.poolsLocked(c.profile)
	c.mu.Unlock()
	if err == nil {
		v.Active, err = c.db.OpenJobs(ctx)
		if err == nil {
			c.explainQueue(v.Active.Jobs, false)
		}
	}
	if err == nil {
		v.ArtifactBytes, err = c.db.ArtifactBytes()
	}
	if err == nil && !c.Leases.MemoryIncomplete() {
		v.Instances, _ = c.db.InstanceMemory(ctx)
	}
	if v.Instances == nil {
		v.Instances = &store.MemoryReport{Items: []store.InstanceMemory{}, Incomplete: true}
	}
	return v, err
}

func (c *Coordinator) Jobs(ctx context.Context, f store.Filter) (store.Page, error) {
	page, err := c.db.Jobs(ctx, f)
	if err == nil {
		c.explainQueue(page.Jobs, false)
	}
	return page, err
}
func (c *Coordinator) Metrics(ctx context.Context, f store.Filter) (store.Metrics, error) {
	return c.db.Metrics(ctx, f)
}

// Watch coalesces events. Each subscriber needs one channel pointer, not a
// growing message queue. Clients refresh their snapshot after a change.
func (c *Coordinator) Watch(ctx context.Context, after int64) (int64, error) {
	c.mu.Lock()
	current, changed := c.revision, c.changed
	c.mu.Unlock()
	if current != after {
		return current, nil
	}
	select {
	case c.waiters <- struct{}{}:
		defer func() { <-c.waiters }()
	default:
		return 0, job.ErrBusy
	}
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-changed:
	case <-timer.C:
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-c.stopped:
		return 0, job.ErrBusy
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.revision, nil
}

type Settings struct {
	Config  config.Profile `json:"config"`
	Pools   []Pool         `json:"pools"`
	Problem string         `json:"problem,omitempty"`
}

func (c *Coordinator) Settings() (Settings, error) {
	c.reload()
	c.mu.Lock()
	defer c.mu.Unlock()
	pools, err := c.poolsLocked(c.profile)
	return Settings{c.profile, pools, c.configIssue}, err
}

func (c *Coordinator) reload() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if config.Unchanged(c.dir, c.profile.Version) {
		c.configIssue = ""
		return
	}
	updated, err := config.Read(c.dir)
	if err != nil {
		c.configIssue = "invalid_toml"
		return
	}
	if !reflect.DeepEqual(updated.Providers, c.profile.Providers) {
		c.configIssue = "provider_restart_required"
		return
	}
	if _, err = c.applyLocked(updated, false, false); err != nil {
		c.configIssue = "config_rejected"
	}
}
func (c *Coordinator) Apply(p config.Patch) (Settings, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !config.Unchanged(c.dir, c.profile.Version) {
		return Settings{}, config.ErrStale
	}
	next, err := p.Apply(c.profile)
	if errors.Is(err, config.ErrStale) {
		return Settings{}, err
	}
	if err != nil {
		return Settings{}, fmt.Errorf("%w: %v", job.ErrInvalid, err)
	}
	return c.applyLocked(next, p.Preview, true)
}
func (c *Coordinator) applyLocked(next config.Profile, preview, save bool) (Settings, error) {
	current, err := c.poolsLocked(c.profile)
	if err != nil {
		return Settings{}, err
	}
	for _, p := range current {
		if _, ok := next.Pools[p.Name]; !ok && (p.Used > 0 || p.Queued > 0) {
			return Settings{}, fmt.Errorf("%w: pools.%s is in use", job.ErrInvalid, p.Name)
		}
	}
	future, err := c.poolsLocked(next)
	if err != nil {
		return Settings{}, err
	}
	err = c.vault.CheckQuota(next.Artifacts.QuotaBytes, preview, func() error {
		if !save {
			return nil
		}
		var e error
		next, e = config.Replace(c.dir, next)
		return e
	})
	if err != nil {
		return Settings{}, err
	}
	if !preview {
		c.profile = next
		c.configIssue = ""
		c.Leases.Configure(next)
		c.configureGuard(next.Guard)
		if err = c.scheduleLocked(); err != nil {
			log.Printf("settings admission: %v", err)
		}
	}
	return Settings{next, future, ""}, nil
}

func (c *Coordinator) LeaseHistory(ctx context.Context, f store.LeaseFilter) (store.LeasePage, error) {
	page, err := c.db.LeaseHistory(ctx, f)
	for i := range page.Leases {
		c.addDiskWait(&page.Leases[i])
	}
	return page, err
}

func (c *Coordinator) LeaseEvents(ctx context.Context, f store.TimelineFilter) (store.LeaseTimeline, error) {
	timeline, err := c.db.LeaseEvents(ctx, f)
	c.addDiskWait(&timeline.Lease)
	return timeline, err
}

func (c *Coordinator) addDiskWait(l *store.LeaseSummary) {
	if l.State == "queued" {
		if s, err := c.Leases.Status(l.Acquire); err == nil && s.Disk != nil {
			l.Disk = s.Disk
			l.Reason = s.Disk.Reason
		}
	}
}
