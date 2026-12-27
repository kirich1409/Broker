// Package host samples memory pressure and swap usage independently of admission.
package host

import "time"

const Interval = 5 * time.Second

type Sample struct {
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

func Observe(done <-chan struct{}, publish func(*Sample)) {
	observe(done, read, publish)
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
