package service

import (
	"bytes"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"resourcebroker/internal/api"
	"resourcebroker/internal/config"
)

func TestInitInstallPaths(t *testing.T) {
	a := fixture(t)
	opt := filepath.Join(a.home, "brew/opt/resource-broker")
	linked := filepath.Join(a.home, "brew/bin/broker")
	exe := filepath.Join(opt, "bin/broker")
	for _, p := range []string{exe, linked} {
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(exe, []byte("fake"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, linked); err != nil {
		t.Fatal(err)
	}
	for bin, expected := range map[string]string{
		".local/bin/broker":                   ".local/share/resource-broker/providers",
		"current/broker":                      "current/providers",
		"brew/bin/broker":                     "brew/opt/resource-broker/libexec/providers",
		"brew/opt/resource-broker/bin/broker": "brew/opt/resource-broker/libexec/providers",
	} {
		if got := providerPath(a.home, filepath.Join(a.home, bin)); got != filepath.Join(a.home, expected) {
			t.Fatal(bin, got)
		}
	}
}

func TestInitProviders(t *testing.T) {
	a := fixture(t)
	opt := InitOptions{Template: "gradle-android", Capacity: 1, Apply: true, Providers: filepath.Dir(a.dir)}
	for _, serial := range []string{"-one", "A B", "a:b", "a\n", "телефон", strings.Repeat("x", 129)} {
		opt.Serial = serial
		opt.Apply = false
		if err := Init(a.home, a.dir, opt, io.Discard, io.Discard); err == nil {
			t.Fatal(serial)
		}
	}
	opt.Serial = strings.Repeat("x", 128)
	if err := Init(a.home, a.dir, opt, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	opt.Apply = true
	if err := Init(a.home, a.dir, opt, io.Discard, io.Discard); err == nil {
		t.Fatal("missing ADB driver")
	}
	opt.Template, opt.Serial = "node-playwright", ""
	for _, name := range []string{"preview.cjs", "chrome.cjs", "local-slot.cjs"} {
		b := []byte("not executable")
		if name == "local-slot.cjs" {
			b = nil
		}
		if err := os.WriteFile(filepath.Join(opt.Providers, name), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := Init(a.home, a.dir, opt, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "local-slot.cjs") {
		t.Fatal(err)
	}
	if _, err := os.Lstat(a.dir); !os.IsNotExist(err) {
		t.Fatal("incomplete installation wrote to profile")
	}
}

type editDuringPreview func()

func (edit editDuringPreview) Write(p []byte) (int, error) { edit(); return len(p), nil }

func TestInitPreservesLocalEdits(t *testing.T) {
	a := fixture(t)
	opt := InitOptions{Template: "minimal", Capacity: 1, Apply: true}
	if err := api.EnsurePrivateDir(a.dir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(a.dir, "broker.toml")
	for _, change := range []string{"first write", "later edit"} {
		_, version, err := config.Snapshot(a.dir)
		if err != nil {
			t.Fatal(err)
		}
		opt.Replace = version
		edit := editDuringPreview(func() {
			if err := os.WriteFile(path, []byte(change), 0600); err != nil {
				t.Fatal(err)
			}
		})
		if err := Init(a.home, a.dir, opt, edit, io.Discard); !errors.Is(err, config.ErrStale) {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(path); err != nil || string(b) != change {
			t.Fatal(err, string(b))
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("absent", path); err != nil {
		t.Fatal(err)
	}
	opt.Replace = ""
	if err := Init(a.home, a.dir, opt, io.Discard, io.Discard); err == nil {
		t.Fatal("followed symlink")
	}
	if target, err := os.Readlink(path); err != nil || target != "absent" {
		t.Fatal(target, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(a.dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := Init(a.home, a.dir, opt, io.Discard, io.Discard); err == nil {
		t.Fatal("accepted non-private profile")
	}
}

func TestInitStoppedProfile(t *testing.T) {
	a := fixture(t)
	if err := api.EnsurePrivateDir(a.dir); err != nil {
		t.Fatal(err)
	}
	opt := InitOptions{Template: "minimal", Capacity: 1, Apply: true}
	path := filepath.Join(a.dir, "broker.toml")
	for _, lock := range []func(string) (*os.File, error){lockService, api.LockDir} {
		file, err := lock(a.dir)
		if err != nil {
			t.Fatal(err)
		}
		var preview bytes.Buffer
		if err := Init(a.home, a.dir, opt, &preview, io.Discard); err == nil || preview.Len() == 0 {
			t.Fatal("expected preview and refusal", err)
		}
		file.Close()
	}
	db, err := sql.Open("sqlite3", filepath.Join(a.dir, "broker.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, stmt := range []string{
		"PRAGMA user_version=3; CREATE TABLE jobs(released_at_ms); CREATE TABLE leases(state); INSERT INTO jobs VALUES(NULL)",
		"DELETE FROM jobs; INSERT INTO leases VALUES('quarantined')",
		"DELETE FROM leases; PRAGMA user_version=999",
	} {
		if _, err = db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
		if err := Init(a.home, a.dir, opt, io.Discard, io.Discard); err == nil {
			t.Fatal(stmt)
		}
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("changed a busy profile")
	}
}
