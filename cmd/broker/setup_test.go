package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestSetupCLI(t *testing.T) {
	root, err := os.MkdirTemp("/tmp", "rbc-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	home := filepath.Join(root, "A's $home")
	bin := filepath.Join(home, "opt/resource-broker/bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(bin, "broker")
	if err = os.Symlink(executable, cli); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"python3", "codex", "opencode"} {
		if err = os.WriteFile(filepath.Join(bin, tool), []byte("#!/bin/sh\n: > \"$HOME/ran\"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	call := func(code int, args ...string) string {
		t.Helper()
		cmd := exec.Command(cli, args...)
		cmd.Env = []string{"HOME=" + home, "PATH=" + bin, "TMPDIR=" + root, "GORACE=atexit_sleep_ms=0"}
		b, err := cmd.CombinedOutput()
		var e *exec.ExitError
		if code == 0 && err != nil || code != 0 && (!errors.As(err, &e) || e.ExitCode() != code) || bytes.Contains(b, []byte("CANARY")) {
			t.Fatalf("exit %d expected, got %v", code, err)
		}
		return string(b)
	}
	for _, args := range [][]string{{"setup"}, {"setup", "list"}, {"setup", "--help"}} {
		if s := call(0, args...); !strings.Contains(s, "codex") || !strings.Contains(s, "opencode") {
			t.Fatal(s)
		}
	}
	call(125, "setup", "codex", "--user", "--CANARY")
	args := []string{"setup", "codex", "--user", "--mcp", "--hook"}
	plan := call(0, args...)
	if !strings.Contains(plan, "--observe-only") || !strings.Contains(plan, "--project-only") {
		t.Fatal("missing rights")
	}
	if names, err := os.ReadDir(home); err != nil || len(names) != 1 {
		t.Fatal("preview created files")
	}
	hash := regexp.MustCompile(`--apply ([a-f0-9]{64})`).FindStringSubmatch(plan)
	if len(hash) != 2 {
		t.Fatal(plan)
	}
	call(125, append(args, "--full-access", "--apply", hash[1])...)
	call(0, append(args, "--apply", hash[1])...)
	if !strings.Contains(call(0, args...), "Изменений нет") {
		t.Fatal("duplicate setup")
	}
	out := call(1, "doctor", "--json")
	for _, code := range []string{"codex_observe", "hook_project", "profile_missing", "socket_missing"} {
		if !strings.Contains(out, code) {
			t.Fatal(out)
		}
	}
	for _, name := range []string{".resource-broker", "ran"} {
		if _, err := os.Stat(filepath.Join(home, name)); !os.IsNotExist(err) {
			t.Fatal("unexpected side effect", name)
		}
	}
}
