package disk

import (
	"os"
	"sync"
	"syscall"
	"time"
)

const Interval = 2 * time.Second

type Target struct{ Role, Path string }

// Wait is an immutable public snapshot. Never include a path or OS error.
type Wait struct {
	TargetIndex int     `json:"-"`
	Reason      string  `json:"reason"`
	Volume      string  `json:"volume"`
	Available   *int64  `json:"available-bytes,omitempty"`
	Minimum     int64   `json:"minimum-bytes,omitempty"`
	Percent     float64 `json:"minimum-percent,omitempty"`
	IntervalMS  int64   `json:"interval-ms"`
	Required    int     `json:"required-samples"`
	Good        int     `json:"good-samples"`
}

type pause struct {
	threshold Threshold
	at        time.Time
	view      Wait
}

// Guard shares negative samples between the two queues. A successful
// admission always requires a fresh measurement, even in the same pass.
type Guard struct {
	mu      sync.Mutex
	blocked map[int32]pause
	unknown map[string]time.Time
	now     func() time.Time
	device  func(string) (int32, error)
	measure func(string) (int64, int64, error)
}

func NewGuard() *Guard {
	return NewGuardWithProbe(measure)
}

func NewGuardWithProbe(probe func(string) (int64, int64, error)) *Guard {
	return &Guard{
		unknown: make(map[string]time.Time), blocked: make(map[int32]pause),
		now: time.Now, measure: probe, device: deviceID,
	}
}

func deviceID(path string) (int32, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return info.Sys().(*syscall.Stat_t).Dev, nil
}

func (g *Guard) Check(limit Threshold, targets ...Target) *Wait {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	// Forget inactive mounts without a background collector.
	for dev, p := range g.blocked {
		if now.Sub(p.at) > time.Minute {
			delete(g.blocked, dev)
		}
	}
	for path, at := range g.unknown {
		if now.Sub(at) > time.Minute {
			delete(g.unknown, path)
		}
	}
	// Resolve aliases before sampling. A cached pause on a later
	// target also suppresses redundant probes of the healthy volumes.
	type volume struct {
		device int32
		index  int
	}
	var volumes []volume
	seen := make(map[int32]bool)
	recovering := make(map[int32][]string)
	view := func(i int, reason string) *Wait {
		return &Wait{TargetIndex: i, Volume: targets[i].Role, Minimum: limit.Bytes, Percent: float64(limit.BasisPoints) / 100,
			IntervalMS: Interval.Milliseconds(), Required: 2, Reason: reason}
	}
	for i, t := range targets {
		last, unknown := g.unknown[t.Path]
		if unknown && now.Sub(last) < Interval {
			return view(i, "disk_unavailable")
		}
		dev, err := g.device(t.Path)
		if err != nil {
			g.unknown[t.Path] = now
			return view(i, "disk_unavailable")
		}
		if p, ok := g.blocked[dev]; ok && p.threshold == limit && now.Sub(p.at) < Interval {
			v := p.view
			v.Volume = t.Role
			v.TargetIndex = i
			return &v
		}
		if unknown {
			recovering[dev] = append(recovering[dev], t.Path)
		}
		if !seen[dev] {
			seen[dev] = true
			volumes = append(volumes, volume{dev, i})
		}
	}
	for _, vol := range volumes {
		dev, i := vol.device, vol.index
		p, paused := g.blocked[dev]
		v := view(i, "disk_unavailable")
		n, total, err := g.measure(targets[i].Path)
		if err == nil && (limit.BasisPoints == 0 || total > 0) {
			v.Minimum = limit.minimum(total)
			v.Available = &n
			switch {
			case n < v.Minimum:
				v.Reason = "disk_low"
			case len(recovering[dev]) > 0 || (paused && p.threshold == limit && p.view.Good == 0):
				v.Reason = "disk_recovering"
				v.Good = 1
			default:
				delete(g.blocked, dev)
				continue
			}
		}
		for _, path := range recovering[dev] {
			delete(g.unknown, path)
		}
		g.blocked[dev] = pause{limit, g.now(), *v}
		return v
	}
	return nil
}
