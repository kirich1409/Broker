package leases

import (
	"testing"
	"time"

	"resourcebroker/internal/providers"
)

func TestDoctorHealth(t *testing.T) {
	now := time.Now()
	m := &Manager{drivers: map[string]*catalog{
		"unseen":      {},
		"stale":       {checked: now.Add(-time.Hour)},
		"offline":     {checked: now},
		"empty":       {checked: now, online: true},
		"unavailable": {checked: now, online: true, items: []providers.Resource{{State: "unavailable"}}},
		"busy":        {checked: now, online: true, items: []providers.Resource{{State: "busy"}}},
	}}
	if got := m.Health(); got != (ProviderHealth{Unknown: 2, Offline: 1, Empty: 1, Unavailable: 1, Online: 1}) {
		t.Fatal(got)
	}
}
