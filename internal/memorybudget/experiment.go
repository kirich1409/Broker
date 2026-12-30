package memorybudget

import (
	"slices"
	"time"
)

// Config is deliberately not a user setting. Read is a trusted, in-memory
// test source. It must not call the coordinator or perform external I/O.
type Config struct {
	Node           string
	Reserve, Limit int64
	Read           func(Probe) Frame
}

type Resource struct {
	Provider, ID, Generation string
	Cold                     bool
}

type Consumer struct {
	Key
	Peak, Started int64
}

type Probe struct {
	ID, Workload string
	Resources    []Resource
	Active       []Consumer
}

type Instance struct {
	Peak    *int64
	Stopped bool
}

type Frame struct {
	Snapshot
	CommandPeak *int64
	Bindings    map[string]Key // one stable logical run per assignment generation
	Instances   map[Key]Instance
}

// Checkpoint belongs to the transaction, not to an in-process cache.
type Checkpoint struct {
	Last, Counted int64
	Streak        int
	Paused        bool
}

type Update struct {
	Decision
	Checkpoint
	Observe, Reserve []Consumer
	Stop             []Key
}

// Evaluate imports only confirmed obligations. The caller serializes proposals,
// persists the new balance and starts work only after the transaction commits.
func Evaluate(c Config, p Probe, f Frame, history Checkpoint, now int64) Update {
	g := newLedger(c.Node, c.Reserve, c.Limit)
	g.pressure = latch{last: history.Last, counted: history.Counted, streak: history.Streak, paused: history.Paused}
	u := Update{Checkpoint: history}
	for _, e := range p.Active {
		g.active[e.Key], g.started[e.Key] = e.Peak, e.Started
	}
	var needs []Need
	var invalid, missing, forecastMissing bool
	requested := map[Key]bool{}
	if len(p.Resources) == 0 {
		needs = []Need{{Key: Key{c.Node, "group", p.ID}, Peak: f.CommandPeak}}
	} else {
		for _, r := range p.Resources {
			k, ok := f.Bindings[r.Generation]
			if !ok {
				missing = true
				continue
			}
			if k.Kind != "instance" || !valid(k) {
				invalid = true
				continue
			}
			if cold, seen := requested[k]; seen && cold != r.Cold {
				invalid = true
			}
			requested[k] = r.Cold
			if k.Node == c.Node && f.Instances[k].Peak == nil {
				forecastMissing = true
			}
			needs = append(needs, Need{Key: k, Peak: f.Instances[k].Peak, Warm: !r.Cold})
		}
	}
	// A stopped run retires only on fresh positive evidence. An absent key
	// remains committed, and the gate will demand its current reading.
	coherent := fresh(now, f.At) && f.At >= history.Last
	if coherent {
		for k, instance := range f.Instances {
			if k.Node != c.Node {
				continue
			}
			if !valid(k) || k.Kind != "instance" {
				invalid = true
				continue
			}
			_, known := g.active[k]
			if f.At < g.started[k] {
				missing = true
				continue
			}
			cold, intent := requested[k]
			if instance.Stopped {
				if intent {
					invalid = true
				}
				u.Stop = append(u.Stop, k)
				delete(g.active, k)
				continue
			}
			if intent && cold {
				if r := f.Measured[k]; !known && r.Bytes != nil && *r.Bytes != 0 {
					invalid = true
				}
				continue
			}
			r := f.Measured[k]
			if !known && (r.At != f.At || r.Bytes == nil || *r.Bytes < 0) {
				missing = true
				continue
			}
			if instance.Peak == nil {
				if !intent {
					missing = true
				}
				continue
			}
			if *instance.Peak < 0 {
				invalid = true
				continue
			}
			if !known {
				g.started[k] = f.At
			}
			// A target peak for a warm assignment is provisional. Independent
			// observations are durable even if this proposal is denied.
			if !intent {
				if r.At != f.At || r.Bytes == nil || *r.Bytes < 0 {
					missing = true
					continue
				}
				if !known || g.active[k] != *instance.Peak {
					u.Observe = append(u.Observe, Consumer{Key: k, Peak: *instance.Peak, Started: g.started[k]})
				}
			}
			if !intent || !known {
				g.active[k] = *instance.Peak
			}
		}
	}
	// Do not ignore a measured local runtime whose forecast is absent.
	for k := range f.Measured {
		if k.Node != c.Node {
			continue
		}
		_, active := g.active[k]
		_, target := requested[k]
		if !active && !target && !f.Instances[k].Stopped {
			missing = true
		}
	}
	// SQLite owns idempotence and the queue owns retry deadlines. Keep
	// independent observations, even if a binding or forecast is missing.
	var plan request
	switch {
	case invalid:
		// An empty request is rejected after feeding the pressure latch.
	case len(needs) == 0 || len(needs) != len(p.Resources) && len(p.Resources) > 0 ||
		(hasLocal(c.Node, needs) && (missing || forecastMissing || !coherent)):
		plan.missing = "usage_unknown"
		if forecastMissing {
			plan.missing = "forecast_unknown"
		}
		if !coherent {
			plan.missing = "host_unknown"
		}
	default:
		plan = g.request(now, p.ID, needs)
		if plan.targets == nil {
			u.Decision = Decision{State: "rejected", Reason: "invalid"}
			return u
		}
	}
	u.Decision, u.Reserve = g.decide(plan, g.observe(now, f.Snapshot))
	u.Checkpoint = Checkpoint{g.pressure.last, g.pressure.counted, g.pressure.streak, g.pressure.paused}
	return u
}

func hasLocal(node string, needs []Need) bool {
	return slices.ContainsFunc(needs, func(n Need) bool { return n.Node == node })
}

func valid(k Key) bool {
	return k.Node != "" && len(k.Node) <= 128 && k.Run != "" && len(k.Run) <= 128
}

// Reader bounds even a malfunctioning test source to one in-flight callback.
// No SQLite writer is held during Read.
type Reader struct {
	Config
	busy chan struct{}
}

func NewReader(c Config) *Reader { return &Reader{Config: c, busy: make(chan struct{}, 1)} }

func (r *Reader) Sample(p Probe) Frame {
	select {
	case r.busy <- struct{}{}:
	default:
		return Frame{}
	}
	p.Active = slices.Clone(p.Active)
	p.Resources = slices.Clone(p.Resources)
	result := make(chan Frame, 1)
	start := time.Now()
	go func() {
		var f Frame
		defer func() {
			if recover() != nil {
				f = Frame{}
			}
			<-r.busy
			result <- f
		}()
		f = r.Read(p)
	}()
	select {
	case f := <-result:
		if time.Since(start) <= 100*time.Millisecond {
			return f
		}
	case <-time.After(100 * time.Millisecond):
	}
	return Frame{}
}
