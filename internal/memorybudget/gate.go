// Package memorybudget implements the lab gate and the isolated profile
// experiment. The default policy remains concurrency. Times are milliseconds.
package memorybudget

import "sync"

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
	mu  sync.Mutex
	ops map[string]*attempt
	ledger
}

type ledger struct {
	policy         policy
	node           string
	reserve, limit int64
	active         map[Key]int64
	started        map[Key]int64
	stopped        map[Key]bool
	pressure       latch
}

// A positive limit selects the controlled experiment with that many bytes
// AFTER the OS allowance and BEFORE current consumption by the experiment.
// Zero selects real free pages.
func New(node string, reserve, limit int64) *Gate {
	return &Gate{ledger: newLedger(node, reserve, limit), ops: map[string]*attempt{}}
}

func newLedger(node string, reserve, limit int64) ledger {
	return ledger{
		policy: ramPolicy{}, node: node, reserve: reserve, limit: limit,
		active: map[Key]int64{}, started: map[Key]int64{}, stopped: map[Key]bool{},
	}
}

func (g *Gate) Stopped(k Key) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.active, k)
	delete(g.started, k)
	g.stopped[k] = true
}

func value(n int64) *int64 { return &n }

// Fresh applies the same time window at evaluation and just before commit.
func (s Snapshot) Fresh(now int64) bool {
	return s.At > 0 && s.At <= now && now-s.At <= FreshMS
}

// Try serializes the whole set. A replay acknowledges the original result,
// never a second start. Calls waiting for more data hold no resources.
func (g *Gate) Try(now int64, view Snapshot, id string, needs []Need) Decision {
	g.mu.Lock()
	defer g.mu.Unlock()
	invalid := Decision{State: "rejected", Reason: "invalid"}
	req := g.request(now, id, needs)
	plan := req.targets
	if plan == nil {
		return invalid
	}
	snapshot := g.observe(now, view)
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
	d, grant := g.decide(req, snapshot)
	for _, e := range grant {
		g.active[e.Key], g.started[e.Key] = e.Peak, e.Started
	}
	a.last = d.copy()
	return d
}

// Feed the latch even when a slot is blocked or a forecast is missing. Check
// recovery against existing commitments, independently of the next request.
func (g *ledger) observe(now int64, s Snapshot) policySnapshot {
	snapshot := policySnapshot{Snapshot: s, node: g.node, active: g.active, stopped: g.stopped, now: now, limit: g.limit}
	if !s.Fresh(now) || s.At < g.pressure.last || (s.Pressure != 1 && s.Pressure != 2 && s.Pressure != 4) {
		g.pressure.gap()
		snapshot.problem, snapshot.paused = "host_unknown", g.pressure.paused
		return snapshot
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
	snapshot.headroom, snapshot.problem, snapshot.paused = h, problem, g.pressure.paused
	return snapshot
}
