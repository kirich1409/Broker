package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"resourcebroker/internal/service"
)

func TestDoctorPassive(t *testing.T) {
	dir := stateDir(t, twoSlots)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", dir)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	for _, k := range []string{"CODEX_HOME", "XDG_CONFIG_HOME", "OPENCODE_CONFIG", "OPENCODE_CONFIG_DIR", "OPENCODE_CONFIG_CONTENT"} {
		t.Setenv(k, "")
	}
	cli, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	secret := "HIDDEN-token-serial-127.0.0.1"
	for _, bad := range []string{"--json=" + secret, "--invalid-" + secret} {
		out, err := exec.Command(cli, "doctor", bad).CombinedOutput()
		if e, ok := err.(*exec.ExitError); !ok || e.ExitCode() != 125 || strings.TrimSpace(string(out)) != doctorUsage {
			t.Fatal("unredacted doctor usage")
		}
	}
	write := func(path, contents string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	call := func(code int, asJSON bool, want ...string) {
		t.Helper()
		args := []string{"doctor", "--state-dir", dir + "/"}
		if asJSON {
			args = append(args, "--json")
		}
		c := exec.Command(cli, args...)
		data, err := c.CombinedOutput()
		var e *exec.ExitError
		if code == 0 && err != nil || code != 0 && (!errors.As(err, &e) || e.ExitCode() != code) {
			t.Fatalf("expected %d, got %v", code, err)
		}
		for _, private := range []string{secret, dir, home, cli} {
			if bytes.Contains(data, []byte(private)) {
				t.Fatal("private details in report")
			}
		}
		if asJSON {
			var r service.Report
			if err := json.Unmarshal(data, &r); err != nil || r.Format != 1 || r.ExitCode() != code || r.Schema == 0 {
				t.Fatal(err, r)
			}
			for _, check := range r.Checks {
				if check.Level == "error" && check.Next == "" {
					t.Fatal("no recovery action")
				}
			}
		}
		for _, s := range want {
			if !bytes.Contains(data, []byte(s)) {
				t.Fatalf("missing %s: %s", s, data)
			}
		}
	}
	config := filepath.Join(dir, "broker.toml")
	write(config, "[invalid\n"+secret)
	call(1, true, "socket_missing", "config_invalid", "skill_missing", "database_missing")
	call(1, false, "socket_missing", "config_invalid", "skill_missing")
	if files, err := os.ReadDir(dir); err != nil || len(files) != 1 {
		t.Fatalf("doctor created files: %v", files)
	}
	trap := filepath.Join(dir, "trap")
	write(trap, "#!/bin/sh\ntouch \"$HOME/ran\"\n")
	if err = os.Chmod(trap, 0700); err != nil {
		t.Fatal(err)
	}
	write(config, twoSlots+fmt.Sprintf("[providers.%q]\ncommand=%q\nargs=[%q]\n", secret, trap, secret))
	startServer(t, dir)
	call(0, true, "socket_ready", "version_match", "schema_ok", "providers_unknown", "skill_missing", "codex_missing", "opencode_missing")
	call(0, false, "socket_ready", "providers_unknown")
	if _, err := os.Lstat(filepath.Join(home, "ran")); !os.IsNotExist(err) {
		t.Fatal("started driver")
	}
	skill := filepath.Join(home, ".agents/skills/resource-broker/SKILL.md")
	write(skill, "---\nname: resource-broker\n---\n"+secret)
	call(0, true, "skill_invalid")
	write(skill, "---\nname: resource-broker\ndescription: "+secret+"\n---\n"+secret)
	codex := filepath.Join(home, ".codex/config.toml")
	write(codex, fmt.Sprintf("secret=%q\n[mcp_servers.resource_broker]\ncommand=%q\nargs=['mcp','--state-dir',%q]", secret, cli, dir+"/"))
	open := filepath.Join(home, ".config/opencode/opencode.jsonc")
	write(open, fmt.Sprintf(`{"private":"https://%s",// comment
"mcp":{"servers":{"resource_broker":{"type":"local","command":[%q,"mcp","--state-dir=%s","--observe-only",],},},},}`, secret, cli, dir))
	call(0, true, "skill_found", "codex_configured", "opencode_observe")
	write(codex, fmt.Sprintf("[mcp_servers.resource_broker]\ncommand=%q\nargs=['mcp']", cli))
	write(open, fmt.Sprintf(`{"mcp":{"servers":{"resource_broker":{"type":"local","command":[%q,"mcp"]}}}}`, trap))
	call(0, true, "codex_profile", "opencode_binary")
	write(codex, "[mcp_servers.resource_broker]\nenabled=false\n")
	write(open, strings.Repeat("x", 1<<20+1))
	call(0, true, "codex_disabled", "opencode_invalid")
	write(config, twoSlots+"[providers.missing]\ncommand='/missing/command'\nargs=['/missing/driver.py']\n")
	call(0, true, "provider_command_missing", "provider_script_missing", "config_changed")
	write(config, "bad = [")
	call(1, true, "config_invalid", "socket_ready")
	if _, err := os.Lstat(filepath.Join(home, "ran")); !os.IsNotExist(err) {
		t.Fatal("executed client or driver")
	}
}
