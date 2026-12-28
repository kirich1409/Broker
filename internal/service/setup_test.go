package service

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"golang.org/x/sys/unix"
)

func setupFixture(t *testing.T) (agent, string) {
	t.Helper()
	a := fixture(t)
	for _, k := range []string{"CODEX_HOME", "XDG_CONFIG_HOME", "OPENCODE_CONFIG", "OPENCODE_CONFIG_CONTENT", "OPENCODE_CONFIG_DIR"} {
		t.Setenv(k, "")
	}
	project := filepath.Join(filepath.Dir(a.home), "Проект & spaces")
	for _, d := range []string{a.home, project} {
		if err := os.Mkdir(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	return a, project
}

func setupWrite(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0644); err != nil {
		t.Fatal(err)
	}
}

func setupCall(t *testing.T, a agent, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	if err := Setup(a.home, args, &out); err != nil {
		t.Fatal(args, err, out.String())
	}
	if strings.Contains(out.String(), "CANARY") {
		t.Fatal("private data exposed")
	}
	return out.String()
}

func setupConfirm(t *testing.T, a agent, args ...string) []string {
	t.Helper()
	plan := setupCall(t, a, args...)
	m := regexp.MustCompile(`--apply ([a-f0-9]{64})`).FindStringSubmatch(plan)
	if m == nil {
		t.Fatal("no preview digest", plan)
	}
	return append(append([]string{}, args...), "--apply", m[1])
}

func setupReject(t *testing.T, a agent, args ...string) {
	t.Helper()
	var out bytes.Buffer
	err := Setup(a.home, args, &out)
	if err == nil || strings.Contains(out.String()+err.Error(), "CANARY") {
		t.Fatalf("expected private rejection for %v", args)
	}
}

func TestSetupCodex(t *testing.T) {
	a, project := setupFixture(t)
	cfg := filepath.Join(project, ".codex/config.toml")
	hooks := filepath.Join(project, ".codex/hooks.json")
	content := "# Keep CANARY\n[mcp_servers]\n[mcp_servers.other]\ncommand='test'"
	initialHook := `{ "hooks" : { "PreToolUse" : [ {"matcher":"CANARY","hooks":[]} ] } }`
	setupWrite(t, cfg, content)
	setupWrite(t, hooks, initialHook)
	args := []string{"codex", "--project", project, "--mcp", "--hook"}
	apply := setupConfirm(t, a, args...)
	if _, err := os.Stat(filepath.Join(a.home, ".local")); !os.IsNotExist(err) {
		t.Fatal("preview wrote state")
	}
	setupCall(t, a, apply...)
	for _, path := range []string{cfg, hooks} {
		f, err := readSetup(path)
		if err != nil || f.Mode != 0644 {
			t.Fatal(path, err, f.Mode)
		}
		if path == cfg && (!strings.HasPrefix(f.Data, content) || !strings.Contains(f.Data, "--observe-only") || !strings.Contains(f.Data, "tool_timeout_sec = 1800")) {
			t.Fatal("TOML merge")
		}
		if path == hooks && (!strings.Contains(f.Data, "CANARY") || strings.Contains(f.Data, "--project-only") || !strings.Contains(f.Data, "gradle_guard.py")) {
			t.Fatal("hook merge")
		}
	}
	if !strings.Contains(setupCall(t, a, args...), "Изменений нет") {
		t.Fatal("not idempotent")
	}
	setupReject(t, a, append(args, "--full-access")...)
	undo := setupConfirm(t, a, append(args, "--undo")...)
	h, _ := readSetup(hooks)
	setupWrite(t, hooks, h.Data+" ")
	setupReject(t, a, undo...)
	if c, _ := readSetup(cfg); c.Data == content {
		t.Fatal("partial undo")
	}
	setupWrite(t, hooks, h.Data)
	setupCall(t, a, undo...)
	for path, before := range map[string]string{cfg: content, hooks: initialHook} {
		if f, e := readSetup(path); e != nil || f.Data != before || f.Mode != 0644 {
			t.Fatal("inexact undo")
		}
	}
	setupCall(t, a, setupConfirm(t, a, append(args, "--full-access")...)...)
	if f, _ := readSetup(cfg); strings.Contains(f.Data, "--observe-only") {
		t.Fatal("full access omitted")
	}
}

func TestSetupOpenCode(t *testing.T) {
	a, project := setupFixture(t)
	file := filepath.Join(project, "opencode.jsonc")
	src := "{/* CANARY */\n\"mcp\":{\"servers\":{ // keep\n\"other\":{\"url\":\"https://CANARY,}\"},},},}"
	setupWrite(t, file, src)
	args := []string{"opencode", "--project", project, "--mcp"}
	apply := setupConfirm(t, a, args...)
	setupWrite(t, file, src+" ")
	setupReject(t, a, apply...)
	setupWrite(t, file, src)
	setupCall(t, a, apply...)
	f, err := readSetup(file)
	if err != nil || !strings.Contains(f.Data, `"resource_broker"`) || !strings.Contains(f.Data, "--observe-only") || !strings.Contains(f.Data, "// keep") {
		t.Fatal("bad JSONC merge")
	}
	if _, err := parseDocument(f.Data, true); err != nil {
		t.Fatal(err)
	}
	undo := setupConfirm(t, a, append(args, "--undo")...)
	if err := os.Rename(project, project+".old"); err != nil {
		t.Fatal(err)
	}
	setupWrite(t, file, f.Data)
	setupReject(t, a, undo...)
	setupReject(t, a, append(args, "--undo")...)
	if err := os.Rename(project, project+".new"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(project+".old", project); err != nil {
		t.Fatal(err)
	}
	setupCall(t, a, undo...)
	if f, _ = readSetup(file); f.Data != src {
		t.Fatal("lost comments")
	}
	for _, s := range []string{`{"mcp":{}, "m\u0063p":{}}`, `{"mcp":{"servers":{"resource_broker":{}}}}`, `{"mcp":[]}`, `[]`, `not json`,
		`{,}`, `{"mcp":{"servers":{,}}}`, `{"a":[,]}`, `{"a":[/*comment*/,]}`, `{"a":[1,,]}`} {
		setupWrite(t, file, s)
		setupReject(t, a, args...)
	}
	setupWrite(t, file, src)
	setupReject(t, a, append(args, "--state-dir", "/tmp/{file:CANARY}")...)
	setupWrite(t, filepath.Join(project, ".opencode/opencode.json"), `{"mcp":{"servers":{"resource_broker":{}}}}`)
	setupReject(t, a, args...)
}

func TestSetupConflicts(t *testing.T) {
	a, project := setupFixture(t)
	for _, args := range [][]string{{"codex", "--mcp"}, {"codex", "--user", "--hook", "--full-access"}, {"shared", "--user", "--mcp"}, {"codex", "--project", a.home, "--mcp"}, {"opencode", "--user", "--hook"}, {"shared", "--user", "--skill", "--project", project}} {
		setupReject(t, a, args...)
	}
	cfg := filepath.Join(a.home, ".codex/config.toml")
	setupWrite(t, cfg, "[hooks]\ncommand='python3 /CANARY/gradle_guard.py'")
	setupReject(t, a, "codex", "--user", "--hook")
	setupReject(t, a, "codex", "--project", project, "--hook")
	setupWrite(t, cfg, "#"+strings.Repeat("x", setupLimit-2))
	setupReject(t, a, "codex", "--user", "--mcp")
	setupWrite(t, cfg, "")
	if err := os.Symlink(filepath.Dir(cfg), filepath.Join(project, ".codex")); err != nil {
		t.Fatal(err)
	}
	setupReject(t, a, "codex", "--project", project, "--mcp")
	if err := os.Link(cfg, filepath.Join(project, "hard")); err != nil {
		t.Fatal(err)
	}
	setupReject(t, a, "codex", "--user", "--mcp")
}

func TestSetupRollback(t *testing.T) {
	a, project := setupFixture(t)
	path := filepath.Join(project, "one")
	setupWrite(t, path, "old")
	old, _ := readSetup(path)
	img := setupImage{"new", 0600}
	if err := commitSetup([]setupEdit{{path, old, img}, {path, old, img}}); !errors.Is(err, staleSetup) {
		t.Fatal(err)
	}
	if f, err := readSetup(path); err != nil || f != old {
		t.Fatal("partial write")
	}
	args := []string{"shared", "--user", "--skill"}
	apply := setupConfirm(t, a, args...)
	var wg sync.WaitGroup
	results := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() { defer wg.Done(); results <- Setup(a.home, apply, &bytes.Buffer{}) }()
	}
	wg.Wait()
	close(results)
	count := 0
	for r := range results {
		if r == nil {
			count++
		}
	}
	if count != 1 {
		t.Fatal("concurrent writers", count)
	}
	skillPath := filepath.Join(a.home, ".agents/skills/resource-broker/SKILL.md")
	managed, _ := readSetup(skillPath)
	setupCall(t, a, setupConfirm(t, a, append(args, "--undo")...)...)
	if _, err := os.Stat(skillPath); !os.IsNotExist(err) {
		t.Fatal("skill left behind")
	}
	setupWrite(t, skillPath, managed.Data)
	if !strings.Contains(setupCall(t, a, args...), "сторонний") {
		t.Fatal("skill taken over")
	}
	setupReject(t, a, append(args, "--undo")...)
}

func TestSetupReceipt(t *testing.T) {
	a, _ := setupFixture(t)
	for _, name := range []string{"config.toml", "hooks.json"} {
		setupWrite(t, filepath.Join(a.home, ".codex", name), "{}")
	}
	setupWrite(t, filepath.Join(a.home, ".codex/config.toml"), "# CANARY")
	args := []string{"codex", "--user", "--mcp", "--hook"}
	setupCall(t, a, setupConfirm(t, a, args...)...)
	store := filepath.Join(a.home, ".local/state/resource-broker/setup")
	for _, pattern := range []string{"*.bak", "*.json", "*/gradle_guard.py"} {
		files, _ := filepath.Glob(filepath.Join(store, pattern))
		if len(files) == 0 {
			t.Fatal(pattern)
		}
		for _, name := range files {
			img, err := readSetup(name)
			if err != nil || img.Mode != 0600 {
				t.Fatal(fmt.Sprintf("non-private %s", pattern))
			}
			setupWrite(t, name, img.Data+"!")
			setupReject(t, a, args...)
			setupWrite(t, name, img.Data)
		}
	}
}

func TestSetupMetadata(t *testing.T) {
	for _, test := range []string{"xattr", "acl"} {
		t.Run(test, func(t *testing.T) {
			a, _ := setupFixture(t)
			path := filepath.Join(a.home, ".codex/config.toml")
			setupWrite(t, path, "# private")
			args := []string{"codex", "--user", "--mcp"}
			add := func() {
				t.Helper()
				if test == "acl" {
					if err := exec.Command("/bin/chmod", "+a", "everyone deny write", path).Run(); err != nil {
						t.Fatal(err)
					}
				} else if err := unix.Setxattr(path, "test.resource-broker.fixture", []byte("value"), 0); err != nil {
					t.Fatal(err)
				}
			}
			add()
			setupReject(t, a, args...)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			setupWrite(t, path, "# private")
			setupCall(t, a, setupConfirm(t, a, args...)...)
			add()
			setupReject(t, a, append(args, "--undo")...)
			if _, err := readSetup(path); !errors.Is(err, setupMetadata) {
				t.Fatal(err)
			}
		})
	}
}
