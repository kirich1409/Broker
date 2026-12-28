package coordinator

import (
	"log"
	"time"

	"resourcebroker/internal/config"
	"resourcebroker/internal/host"
)

func (c *Coordinator) configureGuard(cfg *config.PressureGuard) {
	c.guard.Configure(cfg, time.Now().UnixMilli())
	c.guardEnabled.Store(cfg != nil && cfg.Enabled)
	c.syncGuard()
}

func (c *Coordinator) publishHost(s *host.Sample) {
	c.hostSample.Store(s)
	if !c.guardEnabled.Load() {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return
	}
	if s != nil {
		c.guard.Update(*s, time.Now().UnixMilli())
	}
	c.syncGuard()
}

// A one-shot expiry is independent of the sampling loop. No additional
// system counters are read when this timer fires.
func (c *Coordinator) expireGuard() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return
	}
	c.guard.Tick(time.Now().UnixMilli())
	c.syncGuard()
}

// Only transitions wake the queues and watch clients. New measurements
// with unchanged state are visible on the next ordinary read.
func (c *Coordinator) syncGuard() {
	if c.guardTimer != nil {
		c.guardTimer.Stop()
		c.guardTimer = nil
	}
	if at := c.guard.Deadline(); at != 0 {
		c.guardTimer = time.AfterFunc(time.Until(time.UnixMilli(at)), c.expireGuard)
	}
	v := c.guard.View()
	old := c.guardView.Swap(v)
	if old == nil && v == nil {
		return
	}
	c.Leases.SetGuard(v)
	if old.Blocker() != v.Blocker() {
		if err := c.scheduleLocked(); err != nil {
			log.Printf("pressure guard admission: %v", err)
			c.retryRAM()
		}
	} else if old == nil || v == nil || v.State != old.State || v.Problem != old.Problem {
		c.notifyLocked()
	}
}
