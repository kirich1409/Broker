package store

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"resourcebroker/internal/leases"
	"resourcebroker/internal/providers"
)

func currentMemory(t *testing.T, s *Store, n int) []InstanceMemory {
	t.Helper()
	report, err := s.InstanceMemory(t.Context())
	if err != nil || len(report.Items) != n || report.Truncated || report.Incomplete {
		t.Fatalf("want %d entries, got %+v: %v", n, report, err)
	}
	return report.Items
}

func TestTwoLeasesOneLaunch(t *testing.T) {
	// SPEC section 8, table in half GiB. Exercise actual SQLite transitions,
	// including the transfer from cold operation A and a restart before B.
	const unit int64 = 1 << 29
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	at := time.Now().UnixMilli()
	fact := func(m, p int64) *providers.Memory {
		at++
		measured, forecast := m*unit, p*unit
		return &providers.Memory{Node: "local", RunID: "launch", At: at, Footprint: &measured, Forecast: &forecast, Synthetic: true}
	}
	a := leases.Assignment{Key: leases.Key{Provider: "demo", ID: "slot"}, Cold: true, Generation: "gen-a", Memory: fact(0, 8)}
	a.Memory.RunID = ""
	a.Memory.Footprint = nil
	r := leases.Record{Status: leases.Status{ID: "A"}, Request: leases.Request{RequestID: "req-a"}}
	advance := func(phase string) {
		t.Helper()
		r.State, r.Held = phase, []leases.Assignment{a}
		if err := s.SaveLease(r); err != nil {
			t.Fatal(err)
		}
		if err := s.ObserveLease(r.ID, phase, a); err != nil {
			t.Fatal(err)
		}
	}
	catalog := func(state string, m *providers.Memory) {
		t.Helper()
		item := providers.Resource{ID: a.ID, State: state, Memory: m}
		if state != "free" {
			item.Generation = a.Generation
		}
		for range 2 {
			if err := s.ObserveCatalog("demo", []providers.Resource{item}); err != nil {
				t.Fatal(err)
			}
		}
	}
	check := func(m, p, d, total int64) {
		t.Helper()
		i := currentMemory(t, s, 1)[0]
		if i.Source != "synthetic" || i.Quality != "complete" || *i.Measured != m*unit || *i.Forecast != p*unit ||
			*i.Growth != d*unit || *i.Contribution != total*unit || *i.Underestimate != max(0, m-p)*unit {
			t.Fatalf("bad observation %+v", i)
		}
	}
	advance("offered")
	currentMemory(t, s, 0)
	advance("preparing")
	check(0, 8, 8, 8)
	catalog("busy", fact(5, 8))
	check(5, 8, 3, 8)
	a.Memory = fact(7, 8)
	advance("granted")
	check(7, 8, 1, 8)
	first := currentMemory(t, s, 1)[0].Instance
	advance("releasing")
	catalog("busy", fact(7, 7))
	check(7, 7, 0, 7)
	r.State, r.Held = "released", nil
	if err = s.SaveLease(r); err != nil {
		t.Fatal(err)
	}
	catalog("free", fact(6, 6))
	check(6, 6, 0, 6)
	s.Close()
	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	check(6, 6, 0, 6)
	a.Cold, a.Generation, a.Memory = false, "gen-b", fact(6, 8)
	r.ID, r.Request.RequestID = "B", "req-b"
	advance("preparing")
	check(6, 8, 2, 8)
	if i := currentMemory(t, s, 1)[0]; i.Instance != first || i.Acquire != "B" || 10*unit-*i.Growth != 8*unit {
		t.Fatal(i)
	}
	a.Memory = fact(9, 8)
	advance("granted")
	check(9, 8, 0, 9)
	advance("releasing")
	catalog("busy", fact(4, 4))
	check(4, 4, 0, 4)
	a.Memory = fact(0, 0)
	a.Memory.Stopped = true
	for range 2 {
		if err = s.ObserveLease(r.ID, "release", a); err != nil {
			t.Fatal(err)
		}
	}
	currentMemory(t, s, 0)
	catalog("free", fact(8, 8)) // Even a newer poll cannot resurrect a stopped run.
	currentMemory(t, s, 0)
	var links, stops, offers, rows int
	if err = s.db.QueryRow(`SELECT (SELECT count(*) FROM instance_leases WHERE instance_id=?),
 count(*) FILTER(WHERE phase='stopped' AND measured_bytes=0 AND forecast_bytes=0 AND growth_bytes=0 AND contribution_bytes=0),
 count(*) FILTER(WHERE phase='offered' AND measured_bytes=0 AND forecast_bytes=0 AND growth_bytes=0 AND contribution_bytes=0),count(*)
 FROM instance_observations`, first).Scan(&links, &stops, &offers, &rows); err != nil || links != 2 || stops != 1 || offers != 1 || rows != 12 {
		t.Fatal(err, links, stops, offers, rows)
	}
}

func TestMissingSharedAndExternalRuns(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now().UnixMilli()
	item := func(id, node, run string) providers.Resource {
		m, p := int64(30), int64(40)
		return providers.Resource{ID: id, State: "free", Memory: &providers.Memory{Node: node, RunID: run, At: now, Footprint: &m, Forecast: &p}}
	}
	save := func(items ...providers.Resource) {
		t.Helper()
		if err := s.ObserveCatalog("demo", items); err != nil {
			t.Fatal(err)
		}
	}
	x, y, z := item("a", "local", "sensitive"), item("b", "local", "sensitive"), item("c", "other-host", "sensitive")
	save(x, y, z)
	now++
	save(z, y, x)
	entries := currentMemory(t, s, 2)
	data, _ := json.Marshal(entries)
	if strings.Contains(string(data), "sensitive") || strings.Contains(string(data), "other-host") || entries[0].Instance == entries[1].Instance {
		t.Fatal("incorrect identity or private field")
	}
	var count int
	if err = s.db.QueryRow("SELECT count(*) FROM instance_observations").Scan(&count); err != nil || count != 2 {
		t.Fatal(count, err)
	}
	save()
	save()
	for _, i := range currentMemory(t, s, 2) {
		if i.Quality != "unavailable" || i.Phase != "missing" || i.Measured != nil || i.Growth != nil || i.Contribution != nil {
			t.Fatal(i)
		}
	}
	now++
	x.Memory.At = now
	x.Memory.Stopped = true
	z.Memory.Footprint = nil // Only the external device's memory is known.
	z.Memory.At = now
	save(x, z)
	if i := currentMemory(t, s, 1)[0]; i.Quality != "unavailable" || i.Measured != nil || i.Growth != nil {
		t.Fatal(i)
	}
	newRun := item("a", "local", "new")
	newRun.Memory.At -= 120000
	save(z, newRun)
	for _, i := range currentMemory(t, s, 2) {
		if i.Measured != nil || i.Growth != nil || i.Quality == "complete" {
			t.Fatal(i)
		}
	}
}

func TestUnconfirmedLaunchAndObservationFailure(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	a := leases.Assignment{Key: leases.Key{Provider: "demo", ID: "slot"}, Generation: "failed"}
	r := leases.Record{Status: leases.Status{ID: "job", State: "quarantined"}, Request: leases.Request{RequestID: "request"}, Held: []leases.Assignment{a}}
	if err = s.SaveLease(r); err != nil {
		t.Fatal(err)
	}
	m := int64(80)
	res := providers.Resource{ID: "slot", State: "unavailable", Generation: a.Generation, Memory: &providers.Memory{Node: "local", RunID: "still-running", At: time.Now().UnixMilli(), Footprint: &m}}
	if err = s.ObserveCatalog("demo", []providers.Resource{res}); err != nil {
		t.Fatal(err)
	}
	if i := currentMemory(t, s, 1)[0]; i.Acquire != r.ID || *i.Measured != m || i.Forecast != nil || i.Quality != "partial" {
		t.Fatal(i)
	}
	if _, err = s.db.Exec("CREATE TRIGGER reject_memory BEFORE INSERT ON instance_observations BEGIN SELECT RAISE(FAIL,'unavailable'); END"); err != nil {
		t.Fatal(err)
	}
	if s.ObserveCatalog("demo", nil) == nil {
		t.Fatal("expected failure")
	}
	if i := currentMemory(t, s, 1)[0]; i.Instance == "" || *i.Measured != m {
		t.Fatal("partial transaction", i)
	}
	r.State = "releasing"
	if err = s.SaveLease(r); err != nil {
		t.Fatal("telemetry affected lease", err)
	}
}

func TestSharedRunWithDelayedProvider(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now().UnixMilli()
	fact, forecast := int64(73), int64(100)
	fresh := providers.Resource{ID: "first", State: "free", Memory: &providers.Memory{Node: "local", RunID: "shared", At: now, Footprint: &fact, Forecast: &forecast}}
	other := *fresh.Memory
	older := int64(25)
	other.At -= 5000
	other.Footprint = &older
	delayed := providers.Resource{ID: "second", State: "free", Memory: &other}
	r := leases.Record{Status: leases.Status{ID: "order", State: "granted"}, Request: leases.Request{RequestID: "req"}}
	for _, res := range []providers.Resource{fresh, delayed} {
		r.Held = append(r.Held, leases.Assignment{Key: leases.Key{Provider: res.ID, ID: res.ID}, Generation: "gen-" + res.ID, Memory: res.Memory})
	}
	if err = s.SaveLease(r); err != nil {
		t.Fatal(err)
	}
	for _, a := range r.Held {
		if err = s.ObserveLease(r.ID, r.State, a); err != nil {
			t.Fatal(err)
		}
	}
	var links int
	if err = s.db.QueryRow("SELECT count(*) FROM instance_leases WHERE instance_id IS NOT NULL").Scan(&links); err != nil || links != 2 {
		t.Fatal(err, links)
	}
	check := func() {
		t.Helper()
		i := currentMemory(t, s, 1)[0]
		if i.Growth == nil || *i.Growth != 27 {
			t.Fatal(i)
		}
	}
	check()
	save := func(name string, items ...providers.Resource) {
		t.Helper()
		if err := s.ObserveCatalog(name, items); err != nil {
			t.Fatal(err)
		}
	}
	// Delayed evidence links the lease but cannot replace the fresher value.
	save("first")
	check()
	delayed.Memory = &providers.Memory{Node: "local", RunID: "shared", At: now + 1, Footprint: &fact, Forecast: &forecast}
	save("second", delayed)
	check()
	fresh.Memory.At = now + 2
	save("first", fresh)
	save("second")
	check()
	save("first")
	if i := currentMemory(t, s, 1)[0]; i.Quality != "unavailable" || i.Growth != nil {
		t.Fatal(i)
	}
}
