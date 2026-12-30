// Package scheduler defines admission decisions. Measured memory and CPU
// never change the concurrency policy.
package scheduler

// Policy evaluates a request without changing its inputs or making reservations.
// The coordinator owns the queue, workspace exclusion and commit.
type Policy[Request, Snapshot, Grant any] interface {
	Decide(request Request, snapshot Snapshot) Decision[Grant]
}

type State uint8

const (
	Admit State = iota + 1
	Wait
	Reject
)

type Decision[Grant any] struct {
	State   State
	Reason  string
	Grant   Grant // only on Admit
	Balance *Balance
}

// Balance optionally explains a decision, including a wait. Both amounts
// use the policy's units (bytes for RAM). Unknown amounts leave Balance nil.
type Balance struct {
	Available, Required int64
}

// Each command requests one slot by pool name. No measurements are needed.
type QuotaPolicy = Policy[string, PoolSnapshot, Slot]

type PoolSnapshot struct {
	Used, Capacity int
}

// Slot carries the limit the store must recheck when reserving this pool.
type Slot struct {
	Pool     string
	Capacity int
}

type Concurrency struct{}

func (Concurrency) Decide(pool string, s PoolSnapshot) Decision[Slot] {
	if pool == "" || s.Capacity < 1 {
		return Decision[Slot]{State: Reject, Reason: "invalid_pool"}
	}
	if s.Used >= s.Capacity {
		// Retry after a release or capacity change, even after a reduction
		// that leaves more reservations than the new limit.
		return Decision[Slot]{State: Wait, Reason: "pool_full"}
	}
	return Decision[Slot]{State: Admit, Grant: Slot{Pool: pool, Capacity: s.Capacity}}
}

type Claim struct {
	Pool string
	Root string // empty except for exclusive builds
}

type Usage struct {
	Pools map[string]int
	Roots map[string]bool
}

func Empty() Usage { return Usage{make(map[string]int), make(map[string]bool)} }

func (u Usage) Hold(c Claim) {
	u.Pools[c.Pool]++
	if c.Root != "" {
		u.Roots[c.Root] = true
	}
}

func (u Usage) WorkspaceBusy(root string) bool {
	return root != "" && u.Roots[root]
}
