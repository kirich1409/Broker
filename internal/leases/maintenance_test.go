package leases

import (
	"context"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"resourcebroker/internal/config"
	"resourcebroker/internal/providers"
)

func TestHourlyListOptIn(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		m := &Manager{ctx: ctx, drivers: map[string]*catalog{}, idle: time.Minute, wake: make(chan struct{}, 1)}
		// A missing executable records a failed probe without running external commands.
		for _, name := range []string{"idle", "regular"} {
			cfg := config.Provider{Command: filepath.Join(dir, "missing"), HourlyList: name == "idle"}
			m.drivers[name] = &catalog{config: cfg, client: providers.New(dir, name, cfg)}
		}
		revision := func(name string) uint64 {
			m.mu.Lock()
			defer m.mu.Unlock()
			return m.drivers[name].revision
		}
		m.wg.Add(1)
		go m.loop()
		synctest.Wait()
		time.Sleep(time.Hour - time.Second)
		synctest.Wait()
		if revision("idle") != 0 {
			t.Fatal("early maintenance")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if revision("idle") != 1 || revision("regular") != 0 {
			t.Fatal("wrong providers polled")
		}
		cancel()
		m.wg.Wait()
	})
}
