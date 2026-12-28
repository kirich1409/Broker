package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"resourcebroker/internal/api"
	"resourcebroker/internal/leases"
	"resourcebroker/internal/providers"
)

func TestVM(t *testing.T) {
	const uid = "12345678-1234-1234-1234-123456789ABC"
	driver, err := filepath.Abs("../../providers/utm.py")
	if err != nil {
		t.Fatal(err)
	}
	fake := filepath.Join(t.TempDir(), "fake")
	script := `#!/bin/sh
set -eu
state=$(cat "$0.status")
mib=1024
if [ "$state" = large ]; then state=stopped; mib=8193; fi
case "$1" in
 -l) echo '[{"uuid":"` + uid + `","name":"private VM","status":"'$state'","backend":"qemu","arch":"aarch64","memory":'$mib'}]';;
 status) echo "$state";;
 start) test "$3" = "` + uid + `"; echo started > "$0.status";;
 stop) test "$3" = --request; echo stopped > "$0.status";;
 exec) test "$state" = started;;
 *) exit 1;;
esac
echo "$1" >> "$0.calls"
if [ "$1" = start ]; then echo "$*" >> "$0.calls"; fi
`
	if err = os.WriteFile(fake, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	set := func(s string) {
		if err := os.WriteFile(fake+".status", []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	set("started")
	dir := stateDir(t, twoSlots+fmt.Sprintf("[providers.vm]\ncommand='python3'\nargs=[%q,'--utmctl',%q,'--osascript',%q]\n", driver, fake, fake))
	server := startServer(t, dir)
	c := connect(t, dir)
	admin := func(params ...string) providers.VM {
		t.Helper()
		cmd := exec.Command(os.Args[0], append(append([]string{"vm"}, params...), "--state-dir", dir)...)
		data, err := cmd.CombinedOutput()
		var rows []providers.VM
		if err != nil || json.Unmarshal(data, &rows) != nil || len(rows) != 1 {
			t.Fatal(err, string(data))
		}
		return rows[0]
	}
	capacity := func(want string) {
		t.Helper()
		var caps leases.Snapshot
		if err := c.Call("v1.capabilities", struct{}{}, &caps); err != nil || len(caps.Resources) != 1 || caps.Resources[0].State != want {
			t.Fatal(err, caps)
		}
	}
	if row := admin("list"); row.UUID != uid || row.Allowed || row.Memory != 1024 {
		t.Fatal(row)
	}
	capacity("empty")
	allow := func() {
		if !admin("allow", uid, "--tag", "linux", "--mode", "disposable").Allowed {
			t.Fatal("not allowed")
		}
	}
	allow()
	capacity("unavailable")
	set("large")
	allow()
	capacity("unavailable")
	set("stopped")
	allow()
	capacity("cold")
	need := leases.Need{Type: "vm", Tags: []string{"linux", "arm64", "disposable"}}
	g := confirm(t, c, acq(t, c, need).ID)
	if g.Targets[0].Connection["address"] != uid {
		t.Fatal("wrong VM")
	}
	if admin("deny", uid).Allowed {
		t.Fatal("deny")
	}
	if err := server.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	server.Wait()
	startServer(t, dir)
	c = connect(t, dir)
	var restored leases.Grant
	if err := c.Call("v1.access", api.TokenParams{LeaseID: g.LeaseID}, &restored); err != nil || restored.Targets[0].Connection["address"] != uid {
		t.Fatal("restore", err)
	}
	release(t, c, g)
	capacity("empty")
	calls, err := os.ReadFile(fake + ".calls")
	if err != nil || !strings.Contains(string(calls), "start --hide "+uid+" --disposable") || strings.Count(string(calls), "stop\n") != 1 {
		t.Fatal(err, string(calls))
	}

	// A fixed SSH destination checks the service banner without logging in.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		if conn, err := l.Accept(); err == nil {
			defer conn.Close()
			fmt.Fprint(conn, "SSH-2.0-test\r\n")
		}
	}()
	admin("allow", strings.ToLower(uid), "--ssh", "tester@"+l.Addr().String())
	g = confirm(t, c, acq(t, c, leases.Need{Type: "vm", Tags: []string{"utm", "persistent", "ssh"}}).ID)
	if conn := g.Targets[0].Connection; conn["kind"] != "ssh" || conn["user"] != "tester" || conn["address"] != "127.0.0.1" {
		t.Fatal("SSH endpoint")
	}
	release(t, c, g)
	capacity("cold")
}
