// Package memorybudget is an in-memory admission experiment. The production
// scheduler does not import it. Times are milliseconds on a single clock.
package memorybudget

import (
	"maps"
	"math"
	"sync"
)

const (
	FreshMS   int64 = 5000
	TimeoutMS int64 = 15000
)

// Key identifies one disjoint group or instance lifetime, never a lease or PID.
type Key struct {
	Node, Kind, Run string
}

type Need struct {
	Key
	Peak *int64 // total peak including the experimental error allowance
	Warm bool   // replace the peak of an existing instance
}

type Reading struct {
	At    int64
	Bytes *int64
}

// Snapshot is one short measurement round. Read active footprints before
// free pages, then stamp every member with the same At. Never reuse M from
// another round or attach it to a free counter sampled before growth.
type Snapshot struct {
	At       int64
	Free     *int64 // free pages in bytes before subtracting the OS allowance
	Pressure int32
	Measured map[Key]Reading
	Blocked  bool // existing concurrency policy has veto power
}

type Decision struct {
	State     string `json:"state"`
	Reason    string `json:"reason"`
	Headroom  *int64 `json:"h"`
	Growth    *int64 `json:"growth"`
	Remaining *int64 `json:"remaining"`
	Replay    bool   `json:"replay,omitempty"`
}

func (d Decision) copy() Decision {
	if d.Headroom != nil {
		d.Headroom, d.Growth, d.Remaining = value(*d.Headroom), value(*d.Growth), value(*d.Remaining)
	}
	return d
}

type target struct {
	peak        int64
	warm, known bool
}

type attempt struct {
	start int64
	plan  map[Key]target
	last  Decision
}

// Gate owns one node. Only a confirmed stop retires a key. The replay log
// lasts for the bounded experiment, with no persistence or automatic expiry.
type Gate struct {
	mu             sync.Mutex
	node           string
	reserve, limit int64
	active         map[Key]int64
	started        map[Key]int64
	stopped        map[Key]bool
	ops            map[string]*attempt
	pressure       latch
}

// A positive limit selects the controlled experiment with that many bytes
// AFTER the OS allowance and BEFORE current consumption by the experiment.
// Zero selects real free pages.
func New(node string, reserve, limit int64) *Gate {
	return &Gate{node: node, reserve: reserve, limit: limit, active: map[Key]int64{}, started: map[Key]int64{}, stopped: map[Key]bool{}, ops: map[string]*attempt{}}
}

func (g *Gate) Stopped(k Key) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.active, k)
	delete(g.started, k)
	g.stopped[k] = true
}

func value(n int64) *int64 { return &n }

func fresh(now, at int64) bool {
	return at > 0 && at <= now && now-at <= FreshMS
}

func add(sum *int64, v int64) bool {
	if v < 0 || v > math.MaxInt64-*sum {
		return false
	}
	*sum += v
	return true
}

// Try serializes the whole set. A replay acknowledges the original result,
// never a second start. Calls waiting for more data hold no resources.
func (g *Gate) Try(now int64, view Snapshot, id string, needs []Need) Decision {
	g.mu.Lock()
	defer g.mu.Unlock()
	invalid := Decision{State: "rejected", Reason: "invalid"}
	if id == "" || now <= 0 || g.node == "" || g.reserve < 0 || g.limit < 0 || len(needs) == 0 {
		return invalid
	}
	plan := map[Key]target{}
	for _, n := range needs {
		if n.Node == "" || n.Run == "" || (n.Kind != "group" && n.Kind != "instance") || (n.Warm && n.Kind != "instance") {
			return invalid
		}
		t := target{warm: n.Warm, known: n.Peak != nil}
		if t.known {
			t.peak = *n.Peak
			if t.peak < 0 {
				return invalid
			}
		}
		if prev, ok := plan[n.Key]; ok && prev != t {
			return invalid
		}
		plan[n.Key] = t
	}
	h, problem := g.observe(now, view)
	a := g.ops[id]
	if a == nil {
		a = &attempt{start: now, plan: plan}
		g.ops[id] = a
	} else {
		// A missing forecast may become known while waiting.
		if len(plan) != len(a.plan) || now < a.start {
			return invalid
		}
		for k, old := range a.plan {
			n, ok := plan[k]
			if !ok || n.warm != old.warm || ((old.known || a.last.State != "wait") && n != old) {
				return invalid
			}
		}
		if a.last.State != "wait" {
			d := a.last.copy()
			d.Replay = true
			return d
		}
		if now-a.start >= TimeoutMS {
			a.last = Decision{State: "unavailable", Reason: a.last.Reason}
			return a.last.copy()
		}
		a.plan = plan
	}
	d := g.evaluate(now, view, plan, h, problem)
	a.last = d.copy()
	return d
}

// Feed the latch even when a slot is blocked or a forecast is missing. Check
// recovery against existing commitments, independently of the next request.
func (g *Gate) observe(now int64, s Snapshot) (int64, string) {
	if !fresh(now, s.At) || s.At < g.pressure.last || (s.Pressure != 1 && s.Pressure != 2 && s.Pressure != 4) {
		g.pressure.gap()
		return 0, "host_unknown"
	}
	var measured, prior int64
	var missing, overflow bool
	for k, old := range g.active {
		r := s.Measured[k]
		if r.Bytes == nil || *r.Bytes < 0 || r.At != s.At || r.At < g.started[k] {
			missing = true
			continue
		}
		if !add(&measured, *r.Bytes) || !add(&prior, max(0, old-*r.Bytes)) {
			overflow = true
		}
	}
	var h int64
	problem := ""
	switch {
	case overflow:
		problem = "overflow"
	case g.limit == 0 && (s.Free == nil || *s.Free < 0):
		problem = "host_unknown"
	case missing:
		problem = "usage_unknown"
	case g.limit > 0:
		h = g.limit - measured
	default:
		h = *s.Free - g.reserve
	}
	g.pressure.observe(s.At, s.Pressure, problem == "" && h >= prior)
	return h, problem
}

func (g *Gate) evaluate(now int64, s Snapshot, plan map[Key]target, h int64, problem string) Decision {
	var d Decision
	result := func(state, reason string) Decision { d.State, d.Reason = state, reason; return d }
	next := maps.Clone(g.active)
	var demand int64
	var local, conflict, unknown, overflow bool
	for k, t := range plan {
		if k.Node != g.node {
			continue
		}
		local = true
		_, exists := g.active[k]
		if g.stopped[k] || exists != t.warm {
			conflict = true
		}
		if !t.known {
			unknown = true
		}
		if !add(&demand, t.peak) {
			overflow = true
		}
		next[k] = t.peak
	}
	// Priorities must not depend on map iteration order.
	switch {
	case conflict:
		return result("rejected", "lifetime_conflict")
	case overflow || (local && problem == "overflow"):
		return result("rejected", "overflow")
	case g.limit > 0 && demand > g.limit:
		return result("rejected", "too_large")
	case s.Blocked:
		return result("wait", "concurrency")
	case !local:
		return result("start", "external")
	case unknown:
		return result("wait", "forecast_unknown")
	case problem != "":
		return result("wait", problem)
	}
	var total int64
	for k, p := range next {
		var m int64
		if _, active := g.active[k]; active {
			m = *s.Measured[k].Bytes
		}
		if !add(&total, max(0, p-m)) {
			return result("rejected", "overflow")
		}
	}
	d.Headroom, d.Growth = value(max(0, h)), value(total)
	d.Remaining = value(*d.Headroom - total)
	if g.pressure.paused {
		return result("wait", "pressure")
	}
	if h < total {
		return result("wait", "low_headroom")
	}
	for k, t := range plan {
		if k.Node == g.node && !t.warm {
			g.started[k] = now
		}
	}
	g.active = next
	return result("start", "fits")
}
