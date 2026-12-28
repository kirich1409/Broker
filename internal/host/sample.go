// Package host samples memory pressure and swap usage on the local Mac.
package host

import "time"

const Interval = 5 * time.Second

type Sample struct {
	// Raw lifetime counters remain internal. Only a verified rate is public.
	SwapIns  *uint64 `json:"-"`
	SwapOuts *uint64 `json:"-"`
	PageSize uint64  `json:"-"`
	Source   string  `json:"source"`
	At       int64   `json:"at-ms"`
	Window   int64   `json:"window-ms"`
	Quality  string  `json:"quality"`
	Pressure *int32  `json:"pressure-level"`
	Swap     *uint64 `json:"swap-used-bytes"`
	Delta    *int64  `json:"swap-change-bytes"`
}

type reading struct {
	at       time.Time
	pressure *int32
	swap     *uint64
}

func summarize(prev, cur reading) Sample {
	s := Sample{Source: "darwin", At: cur.at.UnixMilli(), Pressure: cur.pressure, Swap: cur.swap, Quality: "partial"}
	// Never bridge missing readings or long gaps (e.g. sleep).
	if elapsed := cur.at.UnixMilli() - prev.at.UnixMilli(); !prev.at.IsZero() && elapsed > 0 && elapsed <= 2*Interval.Milliseconds() {
		s.Window = elapsed
		if prev.swap != nil && cur.swap != nil {
			delta := int64(*cur.swap) - int64(*prev.swap)
			s.Delta = &delta
		}
	}
	if s.Delta != nil && s.Pressure != nil {
		s.Quality = "complete"
	} else if s.Pressure == nil && s.Swap == nil {
		s.Quality = "unavailable"
	}
	return s
}

func Observe(done <-chan struct{}, enabled func() bool, publish func(*Sample)) {
	observe(done, read, func(s *Sample) {
		if enabled() {
			s.SwapIns, s.SwapOuts, s.PageSize = traffic()
		}
		publish(s)
	})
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
