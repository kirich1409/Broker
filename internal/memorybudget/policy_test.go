package memorybudget

import (
	"reflect"
	"testing"

	"resourcebroker/internal/scheduler"
)

func TestRAMPolicyContract(t *testing.T) {
	g := newLedger("mac", 1, 0)
	g.active[group], g.started[group] = 5, 1
	g.active[warm], g.started[warm] = 7, 2
	view := host(10, 9)
	view.Measured[group] = Reading{10, value(3)}
	view.Measured[warm] = Reading{10, value(6)}
	s := g.observe(11, view)
	plan := g.request(11, "pair", []Need{{warm, value(8), true}, need(other, 4), need(other, 4), {Key: remote}})
	// Two outstanding bytes for the group, two for the replacement,
	// four for the new group. Only the two requested changes are granted.
	want := verdict{State: scheduler.Admit, Reason: "fits", Grant: grant{warm: 8, other: 4},
		Balance: &scheduler.Balance{Available: 8, Required: 8}}
	got := g.policy.Decide(plan, s)
	if !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
	got.Grant[warm] = 999
	got.Balance.Available = 0
	if !reflect.DeepEqual(g.policy.Decide(plan, s), want) || len(g.active) != 2 || g.active[warm] != 7 ||
		*view.Measured[warm].Bytes != 6 || plan.targets[warm].peak != 8 {
		t.Fatal("decision aliased inputs or changed the ledger")
	}
	d, reserve := g.decide(plan, s)
	expect(t, d, "start", "fits")
	if !reflect.DeepEqual(reserve, []Consumer{{other, 4, 11}, {warm, 8, 2}}) || *d.Remaining != 0 {
		t.Fatal(reserve, d)
	}

	for _, tc := range []struct {
		peak   *int64
		limit  int64
		read   *int64
		state  scheduler.State
		reason string
	}{
		{nil, 0, value(6), scheduler.Wait, "forecast_unknown"},
		{value(4), 0, nil, scheduler.Wait, "usage_unknown"},
		{value(5), 16, value(6), scheduler.Wait, "low_headroom"},
		{value(17), 16, value(6), scheduler.Reject, "too_large"},
	} {
		g.limit = tc.limit
		view.Measured[warm] = Reading{10, tc.read}
		r := g.request(11, "new", []Need{{Key: other, Peak: tc.peak}})
		v := g.policy.Decide(r, g.observe(11, view))
		if v.State != tc.state || v.Reason != tc.reason || v.Grant != nil {
			t.Fatalf("want %s without a grant, got %+v", tc.reason, v)
		}
	}
}

type fixedRAM verdict

func (v fixedRAM) Decide(request, policySnapshot) verdict { return verdict(v) }

func TestRAMPolicySubstitution(t *testing.T) {
	for _, v := range []fixedRAM{
		{State: scheduler.Wait, Reason: "policy_wait"},
		{State: scheduler.Wait, Reason: "policy_wait", Grant: grant{group: 2}},
		{State: scheduler.Reject, Reason: "denied", Grant: grant{group: 2}},
		{State: scheduler.Admit, Grant: grant{group: 2, warm: 3}},
		{State: scheduler.Admit, Reason: "partial", Grant: grant{group: 2}},
		{State: scheduler.Admit, Reason: "changed", Grant: grant{group: 2, warm: 1}},
		{State: scheduler.Admit, Reason: "extra", Grant: grant{group: 2, warm: 3, other: 1}},
		{Reason: "unknown", Grant: grant{group: 2, warm: 3}},
	} {
		g := New("mac", 0, 0)
		g.policy = v
		d := g.Try(1, host(1, 10), "op", []Need{need(group, 2), need(warm, 3)})
		if v.State == scheduler.Wait && v.Grant == nil {
			expect(t, d, "wait", "policy_wait")
		} else {
			expect(t, d, "rejected", "invalid")
		}
		if len(g.active) != 0 || len(g.started) != 0 {
			t.Fatal("invalid grant applied")
		}
	}
}

func TestIndependentUpdatesWithoutGrant(t *testing.T) {
	live := Key{"mac", "instance", "background"}
	cfg := Config{Node: "mac", Limit: 10}
	p := Probe{ID: "new", Active: []Consumer{{warm, 3, 1}, {live, 2, 1}}}
	f := Frame{Snapshot: host(10, 50), Instances: map[Key]Instance{
		warm: {Stopped: true}, live: {Peak: value(5)},
	}}
	f.Measured[live] = Reading{10, value(2)}
	f.Pressure = 4
	for _, tc := range []struct {
		peak          *int64
		state, reason string
	}{
		{nil, "wait", "forecast_unknown"},
		{value(2), "wait", "pressure"},
		{value(11), "rejected", "too_large"},
	} {
		f.CommandPeak = tc.peak
		u := Evaluate(cfg, p, f, Checkpoint{}, 10)
		expect(t, u.Decision, tc.state, tc.reason)
		if u.Reserve != nil || u.Checkpoint != (Checkpoint{Last: 10, Paused: true}) ||
			!reflect.DeepEqual(u.Observe, []Consumer{{live, 5, 1}}) || !reflect.DeepEqual(u.Stop, []Key{warm}) {
			t.Fatalf("lost an observation or granted a reservation: %+v", u)
		}
	}
}
