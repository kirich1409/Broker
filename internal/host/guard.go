package host

import (
	"math/bits"
	"time"

	"resourcebroker/internal/config"
)

// GuardView is a live projection. No process data or raw lifetime counters.
type GuardView struct {
	State    string  `json:"state"`
	Reason   string  `json:"reason,omitempty"`
	Degraded bool    `json:"degraded"`
	Problem  string  `json:"problem,omitempty"`
	At       int64   `json:"at-ms,omitempty"`
	Pressure *int32  `json:"pressure-level"`
	Rate     *uint64 `json:"swap-bytes-per-second"`
}

func (v *GuardView) Blocker() string {
	if v != nil && v.State == "paused" {
		return v.Reason
	}
	return ""
}

// Guard is driven by observed timestamps, not the number of notifications.
// The coordinator serializes samples, expiry and policy changes.
type Guard struct {
	policy                                  config.PressureGuard
	previous                                Sample
	view                                    GuardView
	critical, high, healthy, lost, complete int64
}

const freshness = (2 * Interval) / time.Millisecond

func rate(a, b Sample) *uint64 {
	ms := b.At - a.At
	if a.At <= 0 || ms <= 0 || ms > int64(freshness) || a.PageSize == 0 || b.PageSize != a.PageSize ||
		a.SwapIns == nil || b.SwapIns == nil || a.SwapOuts == nil || b.SwapOuts == nil ||
		*b.SwapIns < *a.SwapIns || *b.SwapOuts < *a.SwapOuts {
		return nil
	}
	n, carry := bits.Add64(*b.SwapIns-*a.SwapIns, *b.SwapOuts-*a.SwapOuts, 0)
	hi, size := bits.Mul64(n, a.PageSize)
	if carry != 0 || hi != 0 {
		return nil
	}
	hi, lo := bits.Mul64(size, 1000)
	if hi >= uint64(ms) {
		return nil
	}
	v, _ := bits.Div64(hi, lo, uint64(ms))
	return &v
}

func (g *Guard) Configure(policy *config.PressureGuard, now int64) {
	var next config.PressureGuard
	if policy != nil && policy.Enabled {
		next = *policy
	}
	if g.policy == next {
		return
	}
	if next.Enabled && g.policy.Enabled {
		// Changing thresholds invalidates the streaks, not an existing
		// pause, the latest counter pair or the original outage deadline.
		g.policy = next
		g.high, g.healthy = 0, 0
		g.Tick(now)
		return
	}
	*g = Guard{policy: next, lost: now, view: GuardView{State: "monitoring", Degraded: true, Problem: "warming_up"}}
}

func (g *Guard) View() *GuardView {
	if !g.policy.Enabled {
		return nil
	}
	v := g.view
	return &v
}

func since(start *int64, ok bool, at int64) {
	if !ok {
		*start = 0
	} else if *start == 0 {
		*start = at
	}
}

// Tick also runs on a timer independent of the sampler. Loss of one input
// cannot lift a pause while the other still demonstrates sustained danger.
func (g *Guard) Tick(now int64) {
	if !g.policy.Enabled {
		return
	}
	if now < g.view.At {
		// Wall-clock correction starts a new epoch even when the previous
		// sample had already expired.
		g.view.At = 0
		g.lost = now
	}
	if last := g.previous.At; last != 0 && (now < last || now-last > int64(freshness)) {
		g.previous = Sample{}
		g.critical, g.high, g.healthy, g.complete = 0, 0, 0, 0
		g.view.Problem = "stale"
		g.view.Pressure, g.view.Rate = nil, nil
		if g.lost == 0 {
			g.lost = last
		}
	}
	if g.lost > now {
		g.lost = now
	}
	g.view.Degraded = g.view.Problem != ""
	if g.view.Degraded && g.lost != 0 && now-g.lost >= config.Duration(g.policy.Fallback).Milliseconds() && g.danger() == "" {
		g.view.State, g.view.Reason = "fallback", ""
	}
}

func (g *Guard) danger() string {
	d := config.Duration(g.policy.Enter).Milliseconds()
	if g.critical != 0 && g.previous.At-g.critical >= d {
		return "memory_pressure"
	}
	if g.high != 0 && g.previous.At-g.high >= d {
		return "swap_activity"
	}
	return ""
}

// Deadline returns the next stale-data or fail-open transition, if any.
func (g *Guard) Deadline() int64 {
	if !g.policy.Enabled {
		return 0
	}
	var next int64
	if g.previous.At != 0 {
		next = g.previous.At + int64(freshness) + 1
	}
	if g.view.Degraded && g.lost != 0 && g.view.State != "fallback" && g.danger() == "" {
		due := g.lost + config.Duration(g.policy.Fallback).Milliseconds()
		if next == 0 || due < next {
			next = due
		}
	}
	return next
}

func (g *Guard) Update(s Sample, now int64) {
	if !g.policy.Enabled {
		return
	}
	g.Tick(now)
	if s.At <= 0 || s.At <= g.view.At || s.At > now || now-s.At > int64(freshness) {
		return
	}
	prev := g.previous
	level := s.Pressure
	if level != nil && *level != 1 && *level != 2 && *level != 4 {
		level = nil
	}
	v := rate(prev, s)
	g.view.At, g.view.Rate, g.view.Pressure = s.At, v, level
	g.previous = s
	since(&g.critical, level != nil && *level == 4, s.At)
	since(&g.high, v != nil && *v >= uint64(g.policy.High), prev.At)
	since(&g.healthy, level != nil && *level == 1 && v != nil && *v < uint64(g.policy.Low), s.At)
	switch {
	case level == nil && v == nil:
		g.view.Problem = "signals_unavailable"
	case level == nil:
		g.view.Problem = "pressure_unavailable"
	case v == nil && prev.At == 0 && s.SwapIns != nil && s.SwapOuts != nil:
		g.view.Problem = "warming_up"
	case v == nil:
		g.view.Problem = "swap_unavailable"
	default:
		g.view.Problem = ""
	}
	// One complete reading must not restart the outage clock on a
	// flapping feed. During a pause require a full window of valid input
	// to forget a gap. Fail open only on actual missing data.
	since(&g.complete, g.view.Problem == "", s.At)
	if g.complete == 0 {
		since(&g.lost, true, s.At)
	} else if g.view.State == "monitoring" || s.At-g.complete >= config.Duration(g.policy.Resume).Milliseconds() {
		g.lost = 0
	}
	switch {
	case g.danger() != "":
		g.view.State, g.view.Reason = "paused", g.danger()
		// Degrading one signal must not consume the grace period while
		// the other is still confirming danger. Ordinary valid samples
		// do not reset this clock on a flapping feed.
		if g.lost != 0 {
			g.lost = s.At
		}
	case g.healthy != 0 && s.At-g.healthy >= config.Duration(g.policy.Resume).Milliseconds():
		g.view.State, g.view.Reason = "monitoring", ""
	case g.view.State == "fallback" && g.lost == 0:
		g.view.State = "monitoring"
	case g.view.State == "fallback" && g.view.Problem == "":
		g.view.Problem = "recovering"
	}
	g.Tick(now)
}
