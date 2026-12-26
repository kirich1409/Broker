package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"resourcebroker/internal/api"
	"resourcebroker/internal/leases"
)

// No host SDK, pressure sensor, AVDs or ADB server are used.
func emulatorBroker(t *testing.T) (string, *exec.Cmd, *api.Client, string) {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("requires Python 3")
	}
	drivers, err := filepath.Abs("../../providers")
	if err != nil {
		t.Fatal(err)
	}
	sdk := t.TempDir()
	put := func(path, data string) {
		p := filepath.Join(sdk, path)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0700); err != nil {
			t.Fatal(err)
		}
	}
	abi := "x86_64"
	if runtime.GOARCH == "arm64" {
		abi = "arm64-v8a"
	}
	for _, version := range []string{"33", "36"} {
		put("system-images/android-"+version+"/google_apis/"+abi+"/system.img", "")
	}
	put("test.ini", "path="+sdk+"\n")
	put("config.ini", "hw.device.name=pixel_7\nimage.sysdir.1=system-images/android-33/google_apis/"+abi+"/\n")
	put("driver.py", fmt.Sprintf(`import sys
sys.path.insert(0,%q)
import android_emulator as driver
driver.normal_pressure = lambda: not (driver.Path(__file__).parent / "pressure").exists()
driver.main()
`, drivers))
	put("cmdline-tools/latest/bin/avdmanager", `#!/bin/sh
echo "$@" > "$ANDROID_HOME/created"
`)
	put("emulator/emulator", `#!/bin/sh
echo "$4" > "$ANDROID_HOME/port"
echo "$2" > "$ANDROID_HOME/name"
exec sleep 45
`)
	put("platform-tools/adb", `#!/bin/sh
cd "$(dirname "$0")/.." || exit 1
[ ! -f block ] || exit 1
case "$*" in
 "-s emulator-"*" emu avd name") cat name ;;
 "devices -l") echo "emulator-$(cat port) device transport_id:5" ;;
 "-t 5 shell "*) echo 1; echo 11111111-2222-4333-8444-555555555555 ;;
 *) exit 1 ;;
esac
`)
	profile := twoSlots + fmt.Sprintf("[providers.vm]\ncommand=%q\nargs=[%q,'--sdk',%q,'--avd-home',%q]\n", python, filepath.Join(sdk, "driver.py"), sdk, sdk)
	dir := stateDir(t, profile)
	server := startServer(t, dir)
	return dir, server, connect(t, dir), sdk
}

func TestEmulatorVariants(t *testing.T) {
	dir, server, c, sdk := emulatorBroker(t)
	request := func(tags ...string) leases.Status { return acq(t, c, leases.Need{Type: "android", Tags: tags}) }
	for _, tags := range [][]string{{"android-36", "avd:test"}, {"physical"}, {"android-33", "android-36"}} {
		q := request(tags...)
		if q.State != "queued" {
			t.Fatal(q)
		}
		if err := c.Call("v1.cancel", api.StatusParams{AcquireID: q.ID}, new(leases.Status)); err != nil {
			t.Fatal(err)
		}
	}
	q := request("emulator", "android-33", "avd:test")
	if q.State != "offered" {
		t.Fatal(q)
	}
	next := request("new", "android-36")
	if next.State != "queued" {
		t.Fatal(next)
	}
	if _, err := os.Stat(filepath.Join(sdk, "created")); !os.IsNotExist(err) {
		t.Fatal("launched before confirm")
	}
	g := confirm(t, c, q.ID)
	if data, err := os.ReadFile(filepath.Join(sdk, "created")); err != nil || !strings.Contains(string(data), "system-images;android-33;google_apis;") || !strings.Contains(string(data), "-d pixel_7") {
		t.Fatal(err, string(data))
	}
	if err := server.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	server.Wait()
	startServer(t, dir)
	c = connect(t, dir)
	var restored leases.Grant
	if err := c.Call("v1.access", api.TokenParams{LeaseID: g.LeaseID}, &restored); err != nil {
		t.Fatal(err)
	}
	waitLease(t, c, next.ID, "interrupted")
	next = request("new", "android-36")
	release(t, c, g)
	waitLease(t, c, next.ID, "offered")
	release(t, c, confirm(t, c, next.ID))
	checkEmptyVM(t, dir)
}

func checkEmptyVM(t *testing.T, dir string) {
	t.Helper()
	files, err := os.ReadDir(filepath.Join(dir, "providers", "vm"))
	if err != nil || len(files) != 0 {
		t.Fatal(err, files)
	}
}

func TestEmulatorCancelBoot(t *testing.T) {
	dir, _, c, sdk := emulatorBroker(t)
	if err := os.WriteFile(filepath.Join(sdk, "block"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	q := acq(t, c, leases.Need{Type: "android", Tags: []string{"emulator"}})
	other := connect(t, dir)
	done := make(chan error, 1)
	go func() { done <- other.Call("v1.confirm", api.AcquireID{ID: q.ID}, new(leases.Grant)) }()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(sdk, "name")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("emulator did not start")
		}
	}
	if err := c.Call("v1.cancel", api.StatusParams{AcquireID: q.ID}, new(leases.Status)); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	waitLease(t, c, q.ID, "cancelled")
	checkEmptyVM(t, dir)
}

func TestEmulatorPressure(t *testing.T) {
	_, _, c, sdk := emulatorBroker(t)
	if err := os.WriteFile(filepath.Join(sdk, "pressure"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if q := acq(t, c, leases.Need{Type: "android"}); q.State != "queued" {
		t.Fatal(q)
	}
}
