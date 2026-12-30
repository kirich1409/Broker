package coordinator

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"resourcebroker/internal/job"
	"resourcebroker/internal/leases"
	mb "resourcebroker/internal/memorybudget"
)

func bytesOf(n int64) *int64 { return &n }

func frame(p mb.Probe) mb.Frame {
	s := mb.Snapshot{At: time.Now().UnixMilli(), Free: bytesOf(10), Pressure: 1, Measured: map[mb.Key]mb.Reading{}}
	f := mb.Frame{Snapshot: s, CommandPeak: bytesOf(6), Bindings: map[string]mb.Key{}, Instances: map[mb.Key]mb.Instance{}}
	for _, e := range p.Active {
		f.Measured[e.Key] = mb.Reading{At: f.At, Bytes: bytesOf(0)}
	}
	for _, a := range p.Resources {
		k := mb.Key{Node: "mac", Kind: "instance", Run: a.Provider}
		f.Bindings[a.Generation] = k
		f.Instances[k] = mb.Instance{Peak: bytesOf(6)}
		if !a.Cold {
			f.Measured[k] = mb.Reading{At: f.At, Bytes: bytesOf(0)}
		}
	}
	return f
}

func experiment(t *testing.T, dir string, read func(mb.Probe) mb.Frame) *Coordinator {
	t.Helper()
	c, err := OpenExperimental(dir, mb.Config{Node: "mac", Read: read})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func profile(t *testing.T, ttl, offer string) string {
	t.Helper()
	dir := t.TempDir()
	path, err := filepath.Abs("../../examples/providers/phone.py")
	if err != nil {
		t.Fatal(err)
	}
	data := fmt.Sprintf(`[pools.a]
capacity=2
[workloads.build]
pool="a"
[leases]
ttl=%q
offer=%q
prepare="3s"
[providers.left]
command="python3"
args=[%q]
[providers.right]
command="python3"
args=[%q]
`, ttl, offer, path, path)
	if err = os.WriteFile(filepath.Join(dir, "broker.toml"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func ramDB(t *testing.T, dir string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", filepath.Join(dir, "broker.sqlite")+"?_busy_timeout=3000")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func countRAM(t *testing.T, db *sql.DB, want int) {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT count(*) FROM ram_reservations WHERE stopped_ms IS NULL").Scan(&n); err != nil || n != want {
		t.Fatalf("active=%d want %d err=%v", n, want, err)
	}
}

func offerRAM(t *testing.T, c *Coordinator, names ...string) leases.Status {
	t.Helper()
	r := leases.Request{RequestID: job.ID("req")}
	for _, name := range names {
		r.Needs = append(r.Needs, leases.Need{Type: "phone", Provider: name})
	}
	q, err := c.Leases.Acquire(r)
	if err != nil || q.State != "offered" {
		t.Fatal(q, err)
	}
	return q
}

func awaitLease(t *testing.T, c *Coordinator, id, state string) {
	t.Helper()
	q, err := c.Leases.Wait(t.Context(), id, 6*time.Second)
	if err != nil || q.State != state {
		t.Fatal(q, err)
	}
}

func command(t *testing.T, args ...string) job.SubmitRequest {
	return job.SubmitRequest{RequestID: job.ID("req"), Root: t.TempDir(), CWD: ".", Workload: "build", Argv: args, Timeout: "8s"}
}

func TestRAMCompositeCommit(t *testing.T) {
	dir := profile(t, "2m", "30s")
	var free atomic.Int64
	free.Store(10)
	c := experiment(t, dir, func(p mb.Probe) mb.Frame { f := frame(p); f.Free = bytesOf(free.Load()); return f })
	defer c.Close()
	db := ramDB(t, dir)
	q := offerRAM(t, c, "left", "right")
	countRAM(t, db, 0)
	g, err := c.Leases.Confirm(q.ID)
	if err != nil || g.State != "offered" || g.Reason != "ram_low_headroom" || g.ConfirmBy >= q.ConfirmBy || g.LeaseID != "" || len(g.Targets) != 0 {
		t.Fatal(g.Status, err)
	}
	countRAM(t, db, 0)
	free.Store(12)
	if _, err = db.Exec(`CREATE TRIGGER refused BEFORE INSERT ON ram_bindings WHEN (SELECT count(*) FROM ram_bindings)=1 BEGIN SELECT RAISE(FAIL,'denied'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err = c.Leases.Confirm(q.ID); err == nil {
		t.Fatal("committed partial preparation")
	}
	countRAM(t, db, 0)
	if _, err = db.Exec("DROP TRIGGER refused"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var tokens atomic.Int32
	for range 10 {
		wg.Go(func() {
			g, e := c.Leases.Confirm(q.ID)
			if e != nil || (g.State != "granted" && g.State != "preparing") {
				t.Errorf("confirm %s: %v", g.State, e)
			}
			if g.LeaseID != "" {
				tokens.Add(1)
				if len(g.Targets) != 2 {
					t.Error("partial grant")
				}
			}
		})
	}
	wg.Wait()
	if tokens.Load() != 1 {
		t.Fatal(tokens.Load())
	}
	countRAM(t, db, 2)
}

func TestRAMSubmitAgainstConfirm(t *testing.T) {
	dir := profile(t, "1m", "30s")
	c := experiment(t, dir, frame)
	defer c.Close()
	db := ramDB(t, dir)
	q := offerRAM(t, c, "left")
	// Both slots and both roots are available. The shared RAM balance
	// permits exactly one of the two commands or the preparation.
	var requests [2]job.SubmitRequest
	var receipts [2]job.Receipt
	var errs [2]error
	var grant leases.Grant
	var leaseErr error
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range requests {
		requests[i] = command(t, "/bin/sh", "-c", "while [ ! -e ready ]; do /bin/sleep .05; done")
		wg.Go(func() {
			<-start
			receipts[i], errs[i] = c.Submit(requests[i])
		})
	}
	wg.Go(func() {
		<-start
		grant, leaseErr = c.Leases.Confirm(q.ID)
	})
	close(start)
	wg.Wait()
	if leaseErr != nil || (grant.State != "granted" && (grant.State != "offered" || grant.Reason != "ram_low_headroom")) {
		t.Fatal(grant.Status, leaseErr)
	}
	winner := -1
	for i, r := range receipts {
		if errs[i] != nil || (r.State != job.Starting && r.State != job.Queued) {
			t.Fatal(r, errs[i])
		}
		if r.State == job.Starting {
			if winner != -1 || grant.State == "granted" {
				t.Fatal("two admissions", receipts, grant.Status)
			}
			winner = i
		}
	}
	if winner == -1 && grant.State != "granted" {
		t.Fatal("no admission", receipts, grant.Status)
	}
	countRAM(t, db, 1)
	positions := map[int]bool{}
	for i, r := range receipts {
		replay, err := c.Submit(requests[i])
		if err != nil || !replay.Replayed || replay.ID != r.ID {
			t.Fatal(replay, err)
		}
		if i == winner {
			continue
		}
		j, e := c.Status(r.ID)
		if e != nil || j.Queue == nil || j.Queue.Estimate == nil || j.Queue.Estimate.Reason != "ram_pending" || len(j.Queue.Reasons) != 1 || j.Queue.Reasons[0] != "ram_low_headroom" {
			t.Fatal(j.Queue, e)
		}
		positions[j.Queue.Position] = true
	}
	if !positions[1] || winner == -1 && !positions[2] {
		t.Fatal(positions)
	}
	for i, r := range receipts {
		if i != winner {
			if j, e := c.Cancel(r.ID); e != nil || j.State != job.Cancelled || j.Started != nil {
				t.Fatal(j, e)
			}
		}
	}
	countRAM(t, db, 1)
	if winner != -1 {
		if err := os.WriteFile(filepath.Join(requests[winner].Root, "ready"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		if j, e := c.Wait(t.Context(), receipts[winner].ID, 5*time.Second); e != nil || j.State != job.Succeeded {
			t.Fatal(j, e)
		}
		if g, e := c.Leases.Confirm(q.ID); e != nil || g.State != "granted" {
			t.Fatal(g.Status, e)
		}
	}
	if g, e := c.Leases.Confirm(q.ID); e != nil || g.State != "granted" || g.LeaseID != "" {
		t.Fatal(g.Status, e)
	}
	countRAM(t, db, 1)
}

func TestRAMTTLAndWarmRestart(t *testing.T) {
	dir := profile(t, "600ms", "30s")
	var measured atomic.Int64
	var missing, stopped atomic.Bool
	read := func(p mb.Probe) mb.Frame {
		f := frame(p)
		for _, e := range p.Active {
			if e.Kind != "instance" {
				continue
			}
			f.Measured[e.Key] = mb.Reading{At: f.At, Bytes: bytesOf(measured.Load())}
			if missing.Load() {
				delete(f.Measured, e.Key)
			}
			if stopped.Load() {
				f.Instances[e.Key] = mb.Instance{Stopped: true}
			}
		}
		return f
	}
	c := experiment(t, dir, read)
	db := ramDB(t, dir)
	id := offerRAM(t, c, "left").ID
	g, err := c.Leases.Confirm(id)
	if err != nil || g.State != "granted" {
		c.Close()
		t.Fatal(g.Status, err)
	}
	r := command(t, "/usr/bin/true")
	r.LeaseID = g.LeaseID
	waiting, err := c.Submit(r)
	if err != nil || waiting.State != job.Queued {
		c.Close()
		t.Fatal(waiting, err)
	}
	q, err := c.Leases.Status(id)
	if err != nil || q.InUse || q.ExpiresAt != g.ExpiresAt {
		c.Close()
		t.Fatal(q, err)
	}
	if j, e := c.Wait(t.Context(), waiting.ID, 5*time.Second); e != nil || j.State != job.Failed || j.Reason == nil || *j.Reason != "lease_inactive" {
		c.Close()
		t.Fatal(j, e)
	}
	awaitLease(t, c, id, "released")
	c.Close()
	countRAM(t, db, 1)
	if other, e := Open(dir); e == nil {
		other.Close()
		t.Fatal("ordinary Open accepted experimental profile")
	}
	c = experiment(t, dir, read)
	defer c.Close()
	q = offerRAM(t, c, "left")
	missing.Store(true)
	if b, e := c.Leases.Confirm(q.ID); e != nil || b.Reason != "ram_usage_unknown" {
		t.Fatal(b.Status, e)
	}
	missing.Store(false)
	measured.Store(5)
	b, e := c.Leases.Confirm(q.ID)
	if e != nil || b.State != "granted" {
		t.Fatal(b.Status, e)
	}
	countRAM(t, db, 1)
	measured.Store(7) // overshoot does not manufacture negative growth
	if _, e = c.Leases.Release(b.LeaseID); e != nil {
		t.Fatal(e)
	}
	awaitLease(t, c, q.ID, "released")
	missing.Store(true)
	a, e := c.Submit(command(t, "/usr/bin/true"))
	if e != nil || a.State != job.Queued || a.Reason != "ram_usage_unknown" {
		t.Fatal(a, e)
	}
	stopped.Store(true)
	if j, e := c.Wait(t.Context(), a.ID, 4*time.Second); e != nil || j.State != job.Succeeded {
		t.Fatal(j, e)
	}
	countRAM(t, db, 0)
}

func TestRAMFailedPrepareAndRecovery(t *testing.T) {
	dir := profile(t, "1m", "10s")
	var lost atomic.Bool
	read := func(p mb.Probe) mb.Frame {
		f := frame(p)
		// Two provider slots share exactly one local runtime.
		key := mb.Key{Node: "mac", Kind: "instance", Run: "shared"}
		if len(p.Resources) > 0 {
			f.Instances = map[mb.Key]mb.Instance{key: {Peak: bytesOf(6)}}
			for _, r := range p.Resources {
				f.Bindings[r.Generation] = key
			}
		}
		if lost.Load() {
			delete(f.Measured, key)
		}
		return f
	}
	c := experiment(t, dir, read)
	defer func() {
		if c != nil {
			c.Close()
		}
	}()
	db := ramDB(t, dir)
	id := offerRAM(t, c, "left", "right").ID
	for _, mark := range []string{"left/fail-cleanup", "right/stall"} {
		if err := os.WriteFile(filepath.Join(dir, "providers", mark), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	finished := make(chan error, 1)
	go func() { _, e := c.Leases.Confirm(id); finished <- e }()
	until := time.Now().Add(2 * time.Second)
	for {
		data, err := os.ReadFile(filepath.Join(dir, "providers", "left", "devices.json"))
		if err == nil && strings.Contains(string(data), "busy") {
			break
		}
		if time.Now().After(until) {
			t.Fatal("first provider did not prepare")
		}
		time.Sleep(10 * time.Millisecond)
	}
	countRAM(t, db, 1)
	var links int
	if err := db.QueryRow("SELECT count(*) FROM ram_bindings").Scan(&links); err != nil || links != 2 {
		t.Fatal(links, err)
	}
	if g, e := c.Leases.Confirm(id); e != nil || g.State != "preparing" || g.LeaseID != "" {
		t.Fatal(g.Status, e)
	}
	if _, e := c.Leases.Cancel(id); e != nil {
		t.Fatal(e)
	}
	if e := <-finished; e != nil {
		t.Fatal(e)
	}
	awaitLease(t, c, id, "quarantined")
	countRAM(t, db, 1)
	c.Close()
	lost.Store(true)
	c = experiment(t, dir, read)
	awaitLease(t, c, id, "quarantined")
	countRAM(t, db, 1)
	r, e := c.Submit(command(t, "/usr/bin/true"))
	if e != nil || r.State != job.Queued || r.Reason != "ram_usage_unknown" {
		t.Fatal(r, e)
	}
	if _, e = c.Cancel(r.ID); e != nil {
		t.Fatal(e)
	}
	countRAM(t, db, 1)
}

func TestRAMObservationIndependentOfAdmission(t *testing.T) {
	dir := profile(t, "1m", "10s")
	var step atomic.Int32
	old := mb.Key{Node: "mac", Kind: "instance", Run: "left"}
	live := mb.Key{Node: "mac", Kind: "instance", Run: "background"}
	c := experiment(t, dir, func(p mb.Probe) mb.Frame {
		f := frame(p)
		switch step.Load() {
		case 0:
			for _, k := range []mb.Key{old, live} {
				f.Instances[k] = mb.Instance{Peak: bytesOf(1)}
				f.Measured[k] = mb.Reading{At: f.At, Bytes: bytesOf(0)}
			}
		case 1:
			f.Instances[old] = mb.Instance{Stopped: true}
			f.Instances[live] = mb.Instance{Peak: bytesOf(9)}
		case 2:
			f.Free = bytesOf(100)
		}
		return f
	})
	defer c.Close()
	db := ramDB(t, dir)
	first, e := c.Submit(command(t, "/usr/bin/true"))
	if e != nil {
		t.Fatal(e)
	}
	if j, e := c.Wait(t.Context(), first.ID, 3*time.Second); e != nil || j.State != job.Succeeded {
		t.Fatal(j, e)
	}
	countRAM(t, db, 2)
	step.Store(1)
	blocked, e := c.Submit(command(t, "/usr/bin/true"))
	if e != nil || blocked.Reason != "ram_low_headroom" {
		t.Fatal(blocked, e)
	}
	if _, e = c.Cancel(blocked.ID); e != nil {
		t.Fatal(e)
	}
	countRAM(t, db, 1)
	var peak int
	if e = db.QueryRow("SELECT peak_bytes FROM ram_reservations WHERE stopped_ms IS NULL").Scan(&peak); e != nil || peak != 9 {
		t.Fatal(peak, e)
	}
	step.Store(2)
	id := offerRAM(t, c, "left", "right").ID
	if g, e := c.Leases.Confirm(id); e != nil || g.State != "failed" || g.Reason != "ram_lifetime_conflict" {
		t.Fatal(g.Status, e)
	}
	countRAM(t, db, 1)
}

func TestRAMDeadlines(t *testing.T) {
	dir := profile(t, "1m", "300ms")
	c := experiment(t, dir, func(p mb.Probe) mb.Frame { return mb.Frame{} })
	defer c.Close()
	db := ramDB(t, dir)
	q := offerRAM(t, c, "left")
	for range 2 {
		g, e := c.Leases.Confirm(q.ID)
		if e != nil || g.State != "offered" || g.ConfirmBy != q.ConfirmBy || g.Reason != "ram_host_unknown" {
			t.Fatal(g.Status, e)
		}
	}
	for until := time.Now().Add(2 * time.Second); ; {
		state, e := c.Leases.Status(q.ID)
		if e != nil || time.Now().After(until) {
			t.Fatal(state, e)
		}
		if state.State == "expired" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	r, e := c.Submit(command(t, "/usr/bin/true"))
	if e != nil || r.State != job.Queued {
		t.Fatal(r, e)
	}
	c.mu.Lock()
	c.queue[0].ramBy = time.Now().Add(-time.Second)
	c.mu.Unlock()
	if j, e := c.Wait(t.Context(), r.ID, 3*time.Second); e != nil || j.State != job.Failed || j.Reason == nil || *j.Reason != "ram_timeout" || j.Started != nil {
		t.Fatal(j, e)
	}
	countRAM(t, db, 0)
}

func TestRAMProfileIsolation(t *testing.T) {
	ordinary := t.TempDir()
	c, err := Open(ordinary)
	if err != nil {
		t.Fatal(err)
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	cfg := mb.Config{Node: "mac", Read: frame}
	if bad, e := OpenExperimental(ordinary, cfg); e == nil {
		bad.Close()
		t.Fatal("experiment opened regular database")
	}
	dir := t.TempDir()
	c = experiment(t, dir, frame)
	if bad, e := OpenExperimental(dir, cfg); e == nil {
		bad.Close()
		t.Fatal("concurrent recovery")
	}
	if e := c.Close(); e != nil {
		t.Fatal(e)
	}
	cfg.Node = "other"
	if bad, e := OpenExperimental(dir, cfg); e == nil {
		bad.Close()
		t.Fatal("changed node")
	}
}

func TestRAMReleaseFailure(t *testing.T) {
	dir := profile(t, "2m", "30s")
	c := experiment(t, dir, frame)
	defer c.Close()
	db := ramDB(t, dir)
	if _, e := db.Exec(`CREATE TRIGGER blocked BEFORE DELETE ON ram_reservations
	 BEGIN SELECT RAISE(FAIL,'blocked'); END`); e != nil {
		t.Fatal(e)
	}
	r, e := c.Submit(command(t, "/usr/bin/true"))
	if e != nil {
		t.Fatal(e)
	}
	if j, e := c.Wait(t.Context(), r.ID, 4*time.Second); e != nil || j.State != job.Succeeded || !j.CleanupPending {
		t.Fatal(j, e)
	}
	countRAM(t, db, 1)
	q := offerRAM(t, c, "left")
	if g, e := c.Leases.Confirm(q.ID); e != nil || g.Reason != "ram_low_headroom" {
		t.Fatal(g.Status, e)
	}
	if _, e = db.Exec("DROP TRIGGER blocked"); e != nil {
		t.Fatal(e)
	}
	for until := time.Now().Add(4 * time.Second); ; {
		j, e := c.Status(r.ID)
		if e != nil || time.Now().After(until) {
			t.Fatal(j, e)
		}
		if !j.CleanupPending {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	countRAM(t, db, 0)
	if g, e := c.Leases.Confirm(q.ID); e != nil || g.State != "granted" {
		t.Fatal(g.Status, e)
	}
}
