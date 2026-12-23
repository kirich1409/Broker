package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"resourcebroker/internal/api"
	"resourcebroker/internal/job"
	"resourcebroker/internal/leases"
)

// The subprocess boundary is real. Only the SDK executable is replaced.
// Never fall back to a host's ADB server or attached phones during tests.
func adbBroker(t *testing.T, ttl string) (string, *exec.Cmd, *api.Client, func(string)) {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("requires Python 3")
	}
	provider, err := filepath.Abs("../../providers/android_adb.py")
	if err != nil {
		t.Fatal(err)
	}
	fixture := t.TempDir()
	fake := filepath.Join(fixture, "adb-test")
	script := `#!/bin/sh
set -eu
read transport state ready < "$0.state"
if [ "$*" = "devices -l" ]; then
 echo "List of devices attached"
 echo "OTHER device transport_id:999"
 echo "USB123 $state model:Pixel transport_id:$transport"
 echo "emulator-5554 device transport_id:22"
 exit 0
fi
[ "$1" = "-t" ] && [ "$3" = "shell" ] && [ "$4" = "getprop sys.boot_completed; cat /proc/sys/kernel/random/boot_id" ] || exit 1
case "$2" in
  22) echo 1 ;;
  "$transport") echo "$ready" ;;
  *) exit 1 ;;
esac
echo 11111111-2222-4333-8444-555555555555
`
	if err = os.WriteFile(fake, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	set := func(row string) {
		t.Helper()
		if err := os.WriteFile(fake+".state", []byte(row+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	set("11 device 1")
	profile := twoSlots + "[leases]\nttl='" + ttl + "'\n"
	for _, d := range []struct{ name, serial, label string }{{"usb", "USB123", "Строка 1"}, {"avd", "emulator-5554", "x:y/2"}} {
		profile += fmt.Sprintf("[providers.%s]\ntags=[%q]\ncommand=%q\nargs=[%q,'--adb',%q,'--serial',%q,'--tag','qa']\n", d.name, d.label, python, provider, fake, d.serial)
	}
	dir := stateDir(t, profile)
	server := startServer(t, dir)
	return dir, server, connect(t, dir), set
}

func TestAndroidADBArbitraryTags(t *testing.T) {
	_, _, c, _ := adbBroker(t, "1m")
	var caps leases.Snapshot
	if err := c.Call("v1.capabilities", struct{}{}, &caps); err != nil || len(caps.Resources) != 2 {
		t.Fatal(err, caps)
	}
	for _, r := range caps.Resources {
		if len(r.Tags) != 2 {
			t.Fatal("unexpected automatic tags", r.Tags)
		}
	}
	for _, tags := range [][]string{{"Строка 1", "x:y/2"}, {"строка 1"}} {
		q := acq(t, c, leases.Need{Type: "android", Tags: tags})
		if q.State != "queued" {
			t.Fatal(q)
		}
		if err := c.Call("v1.cancel", api.StatusParams{AcquireID: q.ID}, new(leases.Status)); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ tag, serial string }{{"x:y/2", "emulator-5554"}, {"Строка 1", "USB123"}} {
		q := acq(t, c, leases.Need{Type: "android", Tags: []string{tc.tag}})
		g := confirm(t, c, q.ID)
		if g.Targets[0].Connection["ANDROID_SERIAL"] != tc.serial {
			t.Fatal("wrong tag match")
		}
		release(t, c, g)
	}
}

func TestAndroidADBLease(t *testing.T) {
	_, _, c, _ := adbBroker(t, "2s")
	usb := leases.Need{Type: "android", Tags: []string{"Строка 1", "qa"}}
	avd := leases.Need{Type: "android", Tags: []string{"x:y/2"}}
	first := confirm(t, c, acq(t, c, usb).ID)
	if first.Targets[0].Connection["ANDROID_SERIAL"] != "USB123" {
		t.Fatal("wrong phone")
	}
	next := acq(t, c, usb)
	if next.State != "queued" {
		t.Fatal(next)
	}
	other := confirm(t, c, acq(t, c, avd).ID)
	if other.Targets[0].Connection["address"] != "emulator-5554" {
		t.Fatal("wrong emulator")
	}
	r := command(t.TempDir(), `python3 -c 'import json,os; c=json.loads(os.environ["BROKER_TARGETS"])[0]["connection"]; assert c["transport_id"]=="11" and c["address"]=="USB123"'`)
	r.LeaseID = first.LeaseID
	if j := waitFor(t, c, submit(t, c, r).ID, finished); j.State != job.Succeeded {
		t.Fatal(j)
	}
	release(t, c, other)
	release(t, c, first)
	waitLease(t, c, next.ID, "offered")
	again := confirm(t, c, next.ID)
	rpcError(t, c, "v1.access", api.TokenParams{LeaseID: first.LeaseID}, "lease_inactive")
	if s := waitLease(t, c, again.ID, "released"); s.Reason != "ttl_expired" {
		t.Fatal(s)
	}
	rpcError(t, c, "v1.access", api.TokenParams{LeaseID: again.LeaseID}, "lease_inactive")
}

func TestAndroidADBRecovery(t *testing.T) {
	dir, server, c, set := adbBroker(t, "1m")
	need := leases.Need{Type: "android", Provider: "usb"}
	g := confirm(t, c, acq(t, c, need).ID)
	restart := func() {
		t.Helper()
		if err := server.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		server.Wait()
		server = startServer(t, dir)
		c = connect(t, dir)
	}
	restart()
	var restored leases.Grant
	if err := c.Call("v1.access", api.TokenParams{LeaseID: g.LeaseID}, &restored); err != nil || restored.ExpiresAt != g.ExpiresAt {
		t.Fatal("lost original grant", err)
	}
	set("12 device 1")
	restart()
	rpcError(t, c, "v1.access", api.TokenParams{LeaseID: g.LeaseID}, "lease_inactive")
	waitLease(t, c, g.ID, "released")
	fresh := confirm(t, c, waitLease(t, c, acq(t, c, need).ID, "offered").ID)
	if fresh.Targets[0].Connection["transport_id"] != "12" {
		t.Fatal("stale transport")
	}
	release(t, c, fresh)
}

func TestAndroidADBUnavailable(t *testing.T) {
	for _, row := range []string{"11 unauthorized 1", "11 offline 1", "11 device 0"} {
		t.Run(row, func(t *testing.T) {
			_, _, c, set := adbBroker(t, "10s")
			set(row)
			if q := acq(t, c, leases.Need{Type: "android", Tags: []string{"Строка 1"}}); q.State != "queued" {
				t.Fatal(q)
			}
		})
	}
}

func TestAndroidADBChangedDuringOffer(t *testing.T) {
	_, _, c, set := adbBroker(t, "1m")
	s := acq(t, c, leases.Need{Type: "android", Provider: "usb"})
	if s.State != "offered" {
		t.Fatal(s)
	}
	set("13 device 1")
	var grant leases.Grant
	if err := c.Call("v1.confirm", api.AcquireID{ID: s.ID}, &grant); err != nil || grant.LeaseID != "" || grant.State == "granted" {
		t.Fatal("replacement must not receive the previous offer", err)
	}
	waitLease(t, c, s.ID, "failed")
}

func TestAndroidADBDisconnect(t *testing.T) {
	_, _, c, set := adbBroker(t, "1m")
	usb := leases.Need{Type: "android", Provider: "usb"}
	g := confirm(t, c, acq(t, c, usb).ID)
	set("11 offline 1")
	next := acq(t, c, usb)
	if next.State != "queued" {
		t.Fatal(next)
	}
	if s := waitLease(t, c, g.ID, "released"); s.Reason != "provider_lost" {
		t.Fatal(s)
	}
	rpcError(t, c, "v1.access", api.TokenParams{LeaseID: g.LeaseID}, "lease_inactive")
	set("14 device 1")
	fresh := confirm(t, c, waitLease(t, c, next.ID, "offered").ID)
	if fresh.Targets[0].Connection["transport_id"] != "14" {
		t.Fatal("old connection returned")
	}
	release(t, c, fresh)
}
