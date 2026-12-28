package service

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"resourcebroker/internal/api"
)

func expectChecks(t *testing.T, r Report, codes ...string) {
	t.Helper()
	for _, code := range codes {
		found := false
		for _, c := range r.Checks {
			if c.Code == code {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing %s: %v", code, r)
		}
	}
}

func TestDoctorFiles(t *testing.T) {
	a := fixture(t)
	for _, k := range []string{"CODEX_HOME", "XDG_CONFIG_HOME", "OPENCODE_CONFIG", "OPENCODE_CONFIG_CONTENT", "OPENCODE_CONFIG_DIR"} {
		t.Setenv(k, "")
	}
	expectChecks(t, a.doctor(), "profile_missing", "socket_missing", "database_missing", "launchagent_absent")
	if _, err := os.Lstat(a.dir); !os.IsNotExist(err) {
		t.Fatal("created profile")
	}
	if err := api.EnsurePrivateDir(a.dir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(a.dir, "broker.sqlite")
	data := make([]byte, 4096)
	copy(data, "SQLite format 3\x00")
	binary.BigEndian.PutUint16(data[16:], 4096)
	for n, code := range map[uint32]string{7: "schema_upgrade", 8: "schema_ok", 999: "schema_incompatible"} {
		binary.BigEndian.PutUint32(data[60:], n)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		expectChecks(t, a.doctor(), code)
		if items, err := os.ReadDir(a.dir); err != nil || len(items) != 1 {
			t.Fatal("unexpected sidecars", items)
		}
	}
	if err := os.WriteFile(path+"-wal", []byte("WAL"), 0600); err != nil {
		t.Fatal(err)
	}
	expectChecks(t, a.doctor(), "schema_unknown")
	if err := os.WriteFile(filepath.Join(a.dir, "broker.sock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	expectChecks(t, a.doctor(), "socket_invalid")
	if err := os.MkdirAll(filepath.Dir(a.binary), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a.binary, []byte("fixture"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := a.install(); err != nil {
		t.Fatal(err)
	}
	a.ctl = func(args ...string) ([]byte, error) {
		if len(args) != 2 || args[0] != "print" || args[1] != a.domain+"/"+a.label {
			t.Fatal(args)
		}
		return a.printed(0), nil
	}
	expectChecks(t, a.doctor(), "launchagent_idle")
	if err := os.WriteFile(a.plist, []byte("edited"), 0600); err != nil {
		t.Fatal(err)
	}
	expectChecks(t, a.doctor(), "launchagent_unmanaged")
}

func TestDoctorClients(t *testing.T) {
	a := fixture(t)
	codex := filepath.Join(a.home, "client")
	xdg := filepath.Join(a.home, "settings")
	t.Setenv("CODEX_HOME", codex)
	t.Setenv("XDG_CONFIG_HOME", xdg)
	for _, k := range []string{"OPENCODE_CONFIG", "OPENCODE_CONFIG_CONTENT", "OPENCODE_CONFIG_DIR"} {
		t.Setenv(k, "")
	}
	write := func(path, value string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(value), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write(a.binary, "test")
	bindir := filepath.Dir(a.binary)
	t.Setenv("PATH", bindir)
	write(filepath.Join(bindir, "python3"), "must not run")
	hook := filepath.Join(a.home, "gradle_guard.py")
	write(hook, "test")
	write(filepath.Join(codex, "hooks.json"), fmt.Sprintf(`{"hooks":{"PreToolUse":[{"matcher":"^Bash$","hooks":[{"type":"command","command":"python3 '%s' --project-only"}]}]}}`, hook))
	conf := filepath.Join(codex, "config.toml")
	write(conf, fmt.Sprintf("[mcp_servers.resource_broker]\ncommand=%q\nargs=['mcp','--observe-only','--state-dir',%q]", a.binary, a.dir+"/"))
	open := filepath.Join(xdg, "opencode/opencode.json")
	write(open, fmt.Sprintf(`{"mcp":{"servers":{"resource_broker":{"type":"local","command":[%q,"mcp","--state-dir",%q]}}}}`, a.binary, a.dir))
	expectChecks(t, a.doctor(), "codex_observe", "opencode_configured", "hook_project")
	for flag, code := range map[string]string{
		`"disabled":true`:  "opencode_disabled",
		`"disabled":false`: "opencode_configured",
		`"enabled":true`:   "opencode_invalid",
		`"disabled":"no"`:  "opencode_invalid",
	} {
		write(open, fmt.Sprintf(`{"mcp":{"servers":{"resource_broker":{%s,"type":"local","command":[%q,"mcp","--state-dir",%q]}}}}`, flag, a.binary, a.dir))
		expectChecks(t, a.doctor(), code)
	}
	write(open+"c", "{}")
	write(conf, "[profiles.other.mcp_servers.resource_broker]\nenabled=false")
	expectChecks(t, a.doctor(), "codex_ambiguous", "opencode_ambiguous")
	if err := os.Remove(open + "c"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENCODE_CONFIG_CONTENT", "not-public")
	write(filepath.Join(codex, "hooks.json"), `{"hooks":{"PreToolUse":[{"hooks":[{"type":"command","command":"echo not-public/gradle_guard.py"}]}]}}`)
	r := a.doctor()
	expectChecks(t, r, "hook_unverified", "opencode_ambiguous")
	if strings.Contains(r.String(), "not-public") {
		t.Fatal("private details")
	}
}
