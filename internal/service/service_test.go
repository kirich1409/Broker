package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"resourcebroker/internal/api"
	"resourcebroker/internal/leases"
	"resourcebroker/internal/store"
)

func fixture(t *testing.T) agent {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "rbs-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	home, dir := filepath.Join(root, "Демо & test"), filepath.Join(root, "state")
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", root)
	for _, k := range []string{"JAVA_HOME", "ANDROID_HOME", "ANDROID_SDK_ROOT", "GRADLE_USER_HOME"} {
		t.Setenv(k, "")
	}
	a := newAgent(home, dir, filepath.Join(home, "opt/broker/bin/broker"))
	a.ctl = func(args ...string) ([]byte, error) { t.Fatalf("unexpected launchctl %q", args); return nil, nil }
	return a
}

func (a agent) must(t *testing.T, action string) Status {
	t.Helper()
	status, err := a.run(action)
	if err != nil {
		t.Fatalf("%s: %v", action, err)
	}
	return status
}

func (a agent) printed(pid int) []byte {
	p := ""
	if pid > 0 {
		p = fmt.Sprintf("\tpid = %d\n", pid)
	}
	return fmt.Appendf(nil, "%s/%s = {\n\tpath = %s\n\tprogram = %s\n\targuments = {\n\t\t%s\n\t}\n%s}\n", a.domain, a.label, a.plist, a.binary, strings.Join(a.args(a.binary, false), "\n\t\t"), p)
}

func TestAgentLifecycle(t *testing.T) {
	a := fixture(t)
	expected := fmt.Sprintf("local.resource-broker.%x", sha256.Sum256([]byte(a.dir)))[:len("local.resource-broker.")+12]
	if s := a.must(t, "status"); s.Label != expected || s.Schema != 0 || s.Running {
		t.Fatal(s)
	}
	if err := api.EnsurePrivateDir(a.dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.dir, "broker.toml"), []byte("[pools.p]\ncapacity=1\n[workloads.build]\npool='p'\n[providers.mock]\ncommand='/usr/bin/false'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JAVA_HOME", "/jdk & test")
	t.Setenv("SECRET_TOKEN", "must-not-survive")
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	t.Cleanup(func() { cancel(); wg.Wait() })
	var loaded bool
	var launches, bootouts, wrongPID int
	a.ctl = func(args ...string) ([]byte, error) {
		switch args[0] {
		case "print":
			if !loaded {
				return nil, nil
			}
			pid := 0
			if _, err := os.Stat(filepath.Join(a.dir, "broker.sock")); err == nil {
				pid = os.Getpid() + wrongPID
			}
			return a.printed(pid), nil
		case "bootstrap", "kickstart":
			if loaded != (args[0] == "kickstart") {
				t.Fatal(args)
			}
			loaded = true
			launches++
			wg.Go(func() {
				if err := api.Serve(ctx, a.dir); err != nil {
					t.Error(err)
				}
			})
		case "bootout":
			if !loaded || len(args) != 3 || args[1] != a.domain || args[2] != a.plist {
				t.Fatal(args)
			}
			bootouts++
			loaded = false
		default:
			t.Fatal(args)
		}
		return nil, nil
	}
	s := a.must(t, "enable")
	if !s.Running || !s.Enabled || !s.Loaded || s.PID != os.Getpid() || s.Schema != store.SchemaVersion {
		t.Fatal(s)
	}
	data, err := os.ReadFile(a.plist)
	if err != nil || !bytes.Contains(data, []byte("Демо &amp; test")) || !bytes.Contains(data, []byte("/jdk &amp; test/bin")) || !bytes.Contains(data, []byte("<key>Crashed</key>")) || bytes.Contains(data, []byte("must-not-survive")) {
		t.Fatalf("bad plist %v\n%s", err, data)
	}
	if s != a.must(t, "start") || s != a.must(t, "enable") || launches != 1 {
		t.Fatal("second coordinator")
	}
	wrongPID = 1
	if _, err = a.run("disable"); err == nil {
		t.Fatal("disabled registration with different pid")
	}
	wrongPID = 0
	if err = os.WriteFile(a.plist, append(bytes.Clone(data), ' '), 0600); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"status", "stop", "disable"} {
		if _, err = a.run(action); !errors.Is(err, unmanaged) {
			t.Fatal(action, err)
		}
	}
	if err = os.WriteFile(a.plist, data, 0600); err != nil {
		t.Fatal(err)
	}
	c, err := api.Connect(a.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var lease leases.Status
	if err = c.Call("v1.acquire", leases.Request{RequestID: "queue", Needs: []leases.Need{{Type: "fixture"}}}, &lease); err != nil || lease.State != "queued" {
		t.Fatal(lease, err)
	}
	for _, action := range []string{"stop", "disable"} {
		var rpc *api.RPCError
		if _, err = a.run(action); !errors.As(err, &rpc) || rpc.Data.Reason != "busy" || bootouts != 0 || a.must(t, "status").Leases != 1 {
			t.Fatal(action, err)
		}
	}
	if err = c.Call("v1.cancel", api.StatusParams{AcquireID: lease.ID}, &lease); err != nil {
		t.Fatal(err)
	}
	if s = a.must(t, "stop"); s.Running || !s.Loaded || !s.Enabled {
		t.Fatal(s)
	}
	if !a.must(t, "start").Running || launches != 2 {
		t.Fatal("kickstart")
	}
	a.must(t, "stop")
	loaded = false // new login session
	if !a.must(t, "enable").Running || launches != 3 {
		t.Fatal("bootstrap")
	}
	s = a.must(t, "disable")
	if s.Running || s.Enabled || s.Loaded || bootouts != 1 || s != a.must(t, "disable") {
		t.Fatal(s)
	}
	for _, p := range []string{a.plist, a.marker} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatal(p, err)
		}
	}
}

func TestAgentOwnership(t *testing.T) {
	a := fixture(t)
	if err := api.EnsurePrivateDir(a.dir); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JAVA_HOME", "/bad\npath")
	if _, err := a.install(); err == nil {
		t.Fatal("accepted controls")
	}
	t.Setenv("JAVA_HOME", "")
	o, err := a.install()
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{a.label, "path = ", "program = ", "serve", "--state-dir", "pid = "} {
		a.ctl = func(args ...string) ([]byte, error) {
			if args[0] != "print" {
				t.Fatal(args)
			}
			return bytes.Replace(a.printed(123), []byte(field), []byte(field+"x"), 1), nil
		}
		for _, action := range []string{"stop", "disable"} {
			if _, err = a.run(action); !errors.Is(err, unmanaged) {
				t.Fatal(field, err)
			}
		}
		if current, err := a.owner(); err != nil || o != current {
			t.Fatal(err)
		}
	}
	a.dir = filepath.Join(a.home, ".resource-broker")
	legacy := newAgent(a.home, a.dir, filepath.Join(a.home, ".local/bin/broker"))
	if err = createPrivate(legacy.plist, legacy.render(true)); err != nil {
		t.Fatal(err)
	}
	if old, err := legacy.owner(); err != nil || !old.legacy || old.Binary != legacy.binary {
		t.Fatal(old, err)
	}
	t.Setenv("GRADLE_USER_HOME", "/different")
	if _, err := legacy.owner(); !errors.Is(err, unmanaged) {
		t.Fatal(err)
	}
}

func TestEnablePreflight(t *testing.T) {
	a := fixture(t)
	a.ctl = func(args ...string) ([]byte, error) {
		if args[0] != "print" {
			t.Fatal(args)
		}
		return nil, nil
	}
	if err := api.EnsurePrivateDir(a.dir); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(a.dir, "broker.toml")
	if err := os.WriteFile(file, []byte("bad ="), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.run("enable"); err == nil {
		t.Fatal("bad config")
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(a.dir, "launchd.stderr.log")
	if err := os.Symlink(file, log); err != nil {
		t.Fatal(err)
	}
	if _, err := a.run("enable"); err == nil {
		t.Fatal("accepted log symlink")
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("created log target", err)
	}
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", filepath.Join(a.dir, "broker.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("PRAGMA user_version=999"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.run("enable"); err == nil || !strings.Contains(err.Error(), "999") {
		t.Fatal(err)
	}
	for _, p := range []string{a.plist, a.marker} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatal(p, err)
		}
	}
}

func TestBootstrapRollback(t *testing.T) {
	for _, situation := range []string{"absent", "edited", "loaded"} {
		t.Run(situation, func(t *testing.T) {
			a := fixture(t)
			var attempted bool
			a.ctl = func(args ...string) ([]byte, error) {
				switch args[0] {
				case "print":
					if attempted && situation == "loaded" {
						return a.printed(0), nil
					}
					return nil, nil
				case "bootstrap":
					attempted = true
					if situation == "edited" {
						if err := os.WriteFile(a.plist, []byte("edited"), 0600); err != nil {
							t.Fatal(err)
						}
					}
					return nil, errors.New("bootstrap failed")
				default:
					t.Fatal(args)
				}
				return nil, nil
			}
			if _, err := a.run("enable"); err == nil || !attempted || strings.Contains(err.Error(), "may remain") != (situation != "absent") {
				t.Fatal(err)
			}
			for _, p := range []string{a.plist, a.marker} {
				if _, err := os.Stat(p); os.IsNotExist(err) != (situation == "absent") {
					t.Fatal(p, err)
				}
			}
		})
	}
}
