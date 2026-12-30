package memorybudget

import (
	"cmp"
	"math"
	"slices"

	"resourcebroker/internal/scheduler"
)

type request struct {
	targets map[Key]target
	missing string // incomplete binding or measurement for the requested set
}

func (g ledger) request(now int64, id string, needs []Need) request {
	if id == "" || now <= 0 || g.node == "" || g.reserve < 0 || g.limit < 0 || len(needs) == 0 {
		return request{}
	}
	plan := map[Key]target{}
	for _, n := range needs {
		if n.Node == "" || n.Run == "" || (n.Kind != "group" && n.Kind != "instance") || (n.Warm && n.Kind != "instance") {
			return request{}
		}
		t := target{warm: n.Warm, known: n.Peak != nil}
		if t.known {
			t.peak = *n.Peak
			if t.peak < 0 {
				return request{}
			}
		}
		if prev, ok := plan[n.Key]; ok && prev != t {
			return request{}
		}
		plan[n.Key] = t
	}
	return request{targets: plan}
}

// The ledger and readings are borrowed for a single decision. The caller
// feeds pressure observations independently of a successful admission.
type policySnapshot struct {
	Snapshot
	node                 string
	active               map[Key]int64
	stopped              map[Key]bool
	now, limit, headroom int64
	paused               bool
	problem              string
}

func add(sum *int64, v int64) bool {
	if v < 0 || v > math.MaxInt64-*sum {
		return false
	}
	*sum += v
	return true
}

// grant contains only local peaks to reserve or replace. A remote-only
// request can be admitted without any change to the local ledger.
type grant map[Key]int64
type policy = scheduler.Policy[request, policySnapshot, grant]
type verdict = scheduler.Decision[grant]
type ramPolicy struct{}

func (ramPolicy) Decide(plan request, s policySnapshot) verdict {
	if plan.missing != "" {
		return verdict{State: scheduler.Wait, Reason: plan.missing}
	}
	if len(plan.targets) == 0 {
		return verdict{State: scheduler.Reject, Reason: "invalid"}
	}
	changes := make(grant)
	var demand int64
	var local, conflict, unknown, overflow bool
	for k, t := range plan.targets {
		if k.Node != s.node {
			continue
		}
		local = true
		_, exists := s.active[k]
		if s.stopped[k] || exists != t.warm {
			conflict = true
		}
		if !t.known {
			unknown = true
		}
		if !add(&demand, t.peak) {
			overflow = true
		}
		changes[k] = t.peak
	}
	// Priorities must not depend on map iteration order.
	switch {
	case conflict:
		return verdict{State: scheduler.Reject, Reason: "lifetime_conflict"}
	case overflow || (local && s.problem == "overflow"):
		return verdict{State: scheduler.Reject, Reason: "overflow"}
	case s.limit > 0 && demand > s.limit:
		return verdict{State: scheduler.Reject, Reason: "too_large"}
	case s.Blocked:
		return verdict{State: scheduler.Wait, Reason: "concurrency"}
	case !local:
		return verdict{State: scheduler.Admit, Reason: "external"}
	case unknown:
		return verdict{State: scheduler.Wait, Reason: "forecast_unknown"}
	case s.problem != "":
		return verdict{State: scheduler.Wait, Reason: s.problem}
	}
	var total int64
	for k, p := range s.active {
		if replacement, ok := changes[k]; ok {
			p = replacement
		}
		if !add(&total, max(0, p-*s.Measured[k].Bytes)) { // validated in observe
			return verdict{State: scheduler.Reject, Reason: "overflow"}
		}
	}
	for k, p := range changes {
		if _, warm := s.active[k]; !warm && !add(&total, p) {
			return verdict{State: scheduler.Reject, Reason: "overflow"}
		}
	}
	b := &scheduler.Balance{Available: max(0, s.headroom), Required: total}
	if s.paused {
		return verdict{State: scheduler.Wait, Reason: "pressure", Balance: b}
	}
	if s.headroom < total {
		return verdict{State: scheduler.Wait, Reason: "low_headroom", Balance: b}
	}
	return verdict{State: scheduler.Admit, Reason: "fits", Balance: b, Grant: changes}
}

// Translate to the experiment protocol, failing closed on an inconsistent
// decision. Lifetime start times belong to the ledger, not the policy.
func (g *ledger) decide(plan request, s policySnapshot) (Decision, []Consumer) {
	invalid := Decision{State: "rejected", Reason: "invalid"}
	if g.policy == nil {
		return invalid, nil
	}
	v := g.policy.Decide(plan, s)
	if v.Reason == "" || (v.State != scheduler.Admit && v.Grant != nil) {
		return invalid, nil
	}
	d := Decision{Reason: v.Reason}
	if b := v.Balance; b != nil {
		if b.Available < 0 || b.Required < 0 {
			return invalid, nil
		}
		d.Headroom, d.Growth = value(b.Available), value(b.Required)
		d.Remaining = value(b.Available - b.Required)
	}
	switch v.State {
	case scheduler.Wait:
		d.State = "wait"
		return d, nil
	case scheduler.Reject:
		d.State = "rejected"
		return d, nil
	case scheduler.Admit:
		d.State = "start"
	default:
		return invalid, nil
	}
	if len(plan.targets) == 0 || plan.missing != "" || s.Blocked {
		return invalid, nil
	}
	var reserve []Consumer
	for k, t := range plan.targets {
		if k.Node != s.node {
			continue
		}
		peak, ok := v.Grant[k]
		if !ok || !t.known || peak != t.peak {
			return invalid, nil
		}
		started := s.now
		if t.warm {
			started = g.started[k]
		}
		reserve = append(reserve, Consumer{Key: k, Peak: peak, Started: started})
	}
	if len(reserve) != len(v.Grant) {
		return invalid, nil
	}
	slices.SortFunc(reserve, func(a, b Consumer) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Run, b.Run))
	})
	return d, reserve
}
