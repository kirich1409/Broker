package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"resourcebroker/internal/config"
)

func TestInitCLI(t *testing.T) {
	home, err := os.MkdirTemp("/tmp", "rb-init-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", home)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	for _, name := range []string{"ANDROID_SERIAL", "ANDROID_HOME", "NODE_PATH", "GITHUB_TOKEN"} {
		t.Setenv(name, "unrelated-secret")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".resource-broker")
	path := filepath.Join(dir, "broker.toml")
	run := func(ok bool, args ...string) (string, string) {
		t.Helper()
		cmd := exec.Command(exe, append([]string{"init"}, args...)...)
		cmd.Dir = home
		var notes bytes.Buffer
		cmd.Stderr = &notes
		out, err := cmd.Output()
		if ok != (err == nil) {
			t.Fatalf("init %q: %v %s", args, err, notes.String())
		}
		if strings.Contains(string(out)+notes.String(), "unrelated-secret") {
			t.Fatal("secret copied")
		}
		return string(out), notes.String()
	}
	first, notes := run(true)
	if !strings.Contains(notes, "--apply") || !strings.Contains(first, "[workloads.build]") {
		t.Fatal(first, notes)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatal("preview created state")
	}
	if saved, _ := run(true, "minimal", "--apply"); saved != first {
		t.Fatal(saved)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != first {
		t.Fatal(err, string(data))
	}
	if s, err := os.Stat(dir); err != nil || s.Mode().Perm() != 0700 {
		t.Fatal("bad profile permissions")
	}
	before, _ := os.Stat(path)
	run(true, "--apply")
	if after, err := os.Stat(path); err != nil || !os.SameFile(before, after) || after.Mode().Perm() != 0600 {
		t.Fatal("unexpected rewrite or permissions")
	}
	old := []byte("# unrelated-secret\nunknown = [")
	if err := os.WriteFile(path, old, 0600); err != nil {
		t.Fatal(err)
	}
	sha := fmt.Sprintf("%x", sha256.Sum256(old))
	next, hint := run(true, "xcode", "--capacity", "2")
	if !strings.Contains(hint, "--apply --replace "+sha) {
		t.Fatal(hint)
	}
	run(false, "xcode", "--replace", sha)
	run(false, "xcode", "--apply")
	run(false, "xcode", "--apply", "--replace", strings.Repeat("0", 64))
	if data, err := os.ReadFile(path); err != nil || !bytes.Equal(data, old) {
		t.Fatal("replaced file before confirmation")
	}
	if applied, _ := run(true, "xcode", "--capacity", "2", "--apply", "--replace", sha); applied != next {
		t.Fatal(applied)
	}
	if c, err := config.Read(dir); err != nil || c.Pools["compute"].Capacity != 2 || c.Timeouts.Execution != "120m" || c.Timeouts.MaxExecution != "120m" {
		t.Fatal(err, c)
	}
	files, _ := filepath.Glob(path + ".backup-*")
	if len(files) != 1 {
		t.Fatal(files)
	}
	if data, err := os.ReadFile(files[0]); err != nil || !bytes.Equal(data, old) {
		t.Fatal("lost backup")
	}
	if info, err := os.Stat(files[0]); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("unsafe backup")
	}
	for _, args := range [][]string{{"unsupported"}, {"--capacity", "257"}, {"--capacity", "0"}, {"--serial", "sample"}, {"gradle-android", "--serial", ""}, {"xcode", "--providers-dir", "drivers"}, {"--state-dir", ""}} {
		run(false, args...)
	}

	// Explicit paths are relative to the init process. Never execute providers.
	drivers := "Набор 'one' & \"two\""
	if err := os.Mkdir(filepath.Join(home, drivers), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"android_adb.py", "chrome.cjs", "preview.cjs", "local-slot.cjs"} {
		if err := os.WriteFile(filepath.Join(home, drivers, name), []byte("invalid script"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for i, template := range []string{"gradle-android", "gradle-android", "node-playwright"} {
		profile := fmt.Sprintf("profile %d", i)
		args := []string{template, "--state-dir", profile, "--providers-dir", drivers}
		if i == 1 {
			args = append(args, "--serial", "TEST_42")
		}
		text, notes := run(true, args...)
		if data, _ := run(true, append(args, "--apply")...); text != data {
			t.Fatal("preview changed")
		}
		c, err := config.Read(filepath.Join(home, profile))
		if err != nil || len(c.Providers) != i {
			t.Fatal(c, err)
		}
		if i == 1 && (!strings.Contains(notes, "Private") || strings.Contains(notes, "TEST_42") || c.Providers["adb"].Args[2] != "TEST_42") {
			t.Fatal(notes)
		}
		for name, p := range c.Providers {
			script := map[string]string{"adb": "android_adb.py", "preview": "preview.cjs", "chrome": "chrome.cjs"}[name]
			if p.Args[0] != filepath.Join(home, drivers, script) {
				t.Fatal(p)
			}
		}
	}
}
