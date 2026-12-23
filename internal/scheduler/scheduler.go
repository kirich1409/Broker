// Package scheduler makes admission decisions from reservations only. Measured
// memory and CPU never change the concurrency policy.
package scheduler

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

// Call in arrival order, recording each complete grant before examining the
// next claim. A blocked request cannot consume part of its reservation.
func (u Usage) Blocked(c Claim, capacity int) string {
	if c.Root != "" && u.Roots[c.Root] {
		return "workspace_busy"
	}
	if u.Pools[c.Pool] >= capacity {
		return "pool_full"
	}
	return ""
}
