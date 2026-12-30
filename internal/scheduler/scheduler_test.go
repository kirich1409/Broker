package scheduler

import "testing"

func TestConcurrency(t *testing.T) {
	var policy QuotaPolicy = Concurrency{}
	slot := Slot{Pool: "shared", Capacity: 2}
	for _, used := range []int{0, 1, 2, 3} {
		want := Decision[Slot]{State: Admit, Grant: slot}
		if used >= 2 {
			want = Decision[Slot]{State: Wait, Reason: "pool_full"}
		}
		if got := policy.Decide(slot.Pool, PoolSnapshot{Used: used, Capacity: slot.Capacity}); got != want {
			t.Errorf("used=%d: got %+v, want %+v", used, got, want)
		}
	}
	for _, invalid := range []Slot{{Pool: "empty"}, {Capacity: 1}} {
		got := policy.Decide(invalid.Pool, PoolSnapshot{Capacity: invalid.Capacity})
		if got != (Decision[Slot]{State: Reject, Reason: "invalid_pool"}) {
			t.Errorf("invalid slot: %+v", got)
		}
	}
}
