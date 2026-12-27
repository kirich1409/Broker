// Package host samples the local machine independently of admission.
package host

import (
	"time"
)

const Interval = 5 * time.Second

type Sample struct {
	Source    string   `json:"source"`
	At        int64    `json:"at-ms"`
	Window    int64    `json:"window-ms"`
	Quality   string   `json:"quality"`
	Pressure  *int32   `json:"pressure-level"`
	Swap      *uint64  `json:"swap-used-bytes"`
	Delta     *int64   `json:"swap-change-bytes"`
	CPU       *float64 `json:"cpu-percent"`
	Available *uint64  `json:"disk-available-bytes"`
}

type ticks struct{ busy, idle uint64 }
type reading struct {
	at         time.Time
	cpu        *ticks
	pressure   *int32
	swap, disk *uint64
}

func summarize(prev, cur reading) Sample {
	s := Sample{Source: "darwin", At: cur.at.UnixMilli(), Pressure: cur.pressure, Swap: cur.swap, Available: cur.disk, Quality: "partial"}
	// Never bridge missing readings or long gaps (e.g. sleep).
	if elapsed := cur.at.UnixMilli() - prev.at.UnixMilli(); !prev.at.IsZero() && elapsed > 0 && elapsed <= 2*Interval.Milliseconds() {
		s.Window = elapsed
		if prev.swap != nil && cur.swap != nil {
			delta := int64(*cur.swap) - int64(*prev.swap)
			s.Delta = &delta
		}
		a, b := prev.cpu, cur.cpu
		if a != nil && b != nil && b.busy >= a.busy && b.idle >= a.idle {
			busy, idle := b.busy-a.busy, b.idle-a.idle
			if busy+idle > 0 {
				percent := 100 * float64(busy) / float64(busy+idle)
				s.CPU = &percent
			}
		}
	}
	if s.CPU != nil && s.Delta != nil && s.Pressure != nil && s.Available != nil {
		s.Quality = "complete"
	} else if s.CPU == nil && s.Pressure == nil && s.Swap == nil && s.Available == nil {
		s.Quality = "unavailable"
	}
	return s
}

func Observe(done <-chan struct{}, dir string, publish func(*Sample)) {
	observe(done, func() reading { return read(dir) }, publish)
}

func observe(done <-chan struct{}, collect func() reading, publish func(*Sample)) {
	ticker := time.NewTicker(Interval)
	defer ticker.Stop()
	var prev reading
	for {
		cur := collect()
		s := summarize(prev, cur)
		publish(&s)
		prev = cur
		select {
		case <-done:
			return
		case <-ticker.C:
		}
	}
}
