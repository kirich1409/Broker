package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/pelletier/go-toml/v2"
)

func regular(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular() && st.Size() > 0
}

func sameBinary(path, other string) bool {
	if !filepath.IsAbs(path) || !filepath.IsAbs(other) {
		return false
	}
	a, err := os.Stat(path)
	b, e := os.Stat(other)
	return err == nil && e == nil && a.Mode().IsRegular() && a.Mode().Perm()&0111 != 0 && os.SameFile(a, b)
}

func limitedFile(path string) ([]byte, error) {
	const limit = 1 << 20
	if !filepath.IsAbs(path) {
		return nil, os.ErrInvalid
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > limit || st.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
		return nil, os.ErrInvalid
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if len(b) > limit || !utf8.Valid(b) {
		return nil, os.ErrInvalid
	}
	return b, err
}

func (a agent) integrations(r *Report) {
	codex := codexDir(a.home)
	a.client(r, "codex", filepath.Join(codex, "config.toml"))
	opencode := filepath.Join(openCodeDir(a.home), "opencode.json")
	_, plain := os.Lstat(opencode)
	_, jsoncErr := os.Lstat(opencode + "c")
	if os.Getenv("OPENCODE_CONFIG") != "" || os.Getenv("OPENCODE_CONFIG_CONTENT") != "" || os.Getenv("OPENCODE_CONFIG_DIR") != "" ||
		(!os.IsNotExist(plain) && !os.IsNotExist(jsoncErr)) {
		r.add("opencode_ambiguous", "warning", "Есть несколько источников или переопределение настроек OpenCode.", "Сверьте итоговую запись MCP в клиенте и источники OPENCODE_CONFIG.")
	} else {
		if !os.IsNotExist(jsoncErr) {
			opencode += "c"
		}
		a.client(r, "opencode", opencode)
	}
	data, err := limitedFile(filepath.Join(a.home, ".agents/skills/resource-broker/SKILL.md"))
	switch {
	case os.IsNotExist(err):
		r.add("skill_missing", "info", "Пользовательский навык отсутствует.", "При необходимости скопируйте SKILL.md в ~/.agents/skills/resource-broker.")
	case err != nil || !skillPresent(data):
		r.add("skill_invalid", "warning", "Не удалось проверить файл навыка.", "Сверьте права, заголовок и текст с поставляемым SKILL.md.")
	default:
		r.add("skill_found", "ok", "Обнаружен пользовательский навык resource-broker.", "")
	}
	a.hook(r, filepath.Join(codex, "hooks.json"))
}

// Recognize the supplied single-line metadata without interpreting YAML.
func skillPresent(data []byte) bool {
	header, body, ok := strings.Cut(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n---\n")
	if !ok || !strings.HasPrefix(header, "---\n") || strings.TrimSpace(body) == "" {
		return false
	}
	var named, described bool
	for line := range strings.SplitSeq(header, "\n") {
		if strings.HasPrefix(line, "name:") {
			if named || strings.TrimSpace(line) != "name: resource-broker" {
				return false
			}
			named = true
		}
		if desc, found := strings.CutPrefix(line, "description: "); found {
			desc = strings.TrimSpace(strings.Trim(strings.TrimSpace(desc), "\"'"))
			if described || desc == "" || strings.ContainsAny(desc[:1], "#|>~") || strings.EqualFold(desc, "null") {
				return false
			}
			described = true
		}
	}
	return named && described
}

// Skip comments and trailing commas only outside JSON strings. No includes,
// substitutions or evaluation of OpenCode expressions.
const jsonString = `"(?:[^"\\]|\\.)*"`

var comments = regexp.MustCompile(jsonString + `|//[^\r\n]*|(?s:/\*.*?\*/)`)
var trailingComma = regexp.MustCompile(jsonString + `|,\s*[}\]]`)

func jsonc(b []byte) []byte {
	// Preserve byte offsets so setup can insert into the original file.
	b = comments.ReplaceAllFunc(b, func(m []byte) []byte {
		if m[0] == '/' {
			return bytes.Repeat([]byte{' '}, len(m))
		}
		return m
	})
	for _, match := range trailingComma.FindAllIndex(b, -1) {
		i := match[0]
		if b[i] != ',' {
			continue
		}
		// A trailing comma can follow only a value. In particular {,}
		// and [,] are invalid even with comments before the comma.
		j := i - 1
		for j >= 0 && bytes.IndexByte([]byte(" \t\r\n"), b[j]) >= 0 {
			j--
		}
		if j >= 0 && strings.ContainsRune("\"}]0123456789el", rune(b[j])) {
			b[i] = ' '
		}
	}
	return b
}

func (a agent) client(r *Report, name, path string) {
	b, err := limitedFile(path)
	label, keys := "Codex", []string{"mcp_servers", "resource_broker"}
	if name == "opencode" {
		label, keys = "OpenCode", []string{"mcp", "servers", "resource_broker"}
	}
	missing := func() {
		r.add(name+"_missing", "info", label+" — нет стандартной записи MCP.", "Для подключения добавьте пример resource_broker из README.")
	}
	invalid := func() {
		r.add(name+"_invalid", "warning", label+" — не удалось проверить конфигурацию MCP.", "Сверьте формат файла и структуру записи resource_broker с README.")
	}
	if errors.Is(err, os.ErrNotExist) {
		missing()
		return
	}
	if err != nil {
		invalid()
		return
	}
	var entry map[string]any
	if name == "codex" {
		err = toml.Unmarshal(b, &entry)
		if profiles, _ := entry["profiles"].(map[string]any); len(profiles) > 0 {
			for _, profile := range profiles {
				m, _ := profile.(map[string]any)
				if _, ok := m["mcp_servers"]; ok {
					r.add("codex_ambiguous", "warning", "Есть настройки MCP в профилях Codex.", "Сверьте запись активного профиля в клиенте.")
					return
				}
			}
		}
	} else {
		if strings.HasSuffix(path, ".jsonc") {
			b = jsonc(b)
		}
		err = json.Unmarshal(b, &entry)
	}
	if err != nil || entry == nil {
		invalid()
		return
	}
	for _, k := range keys {
		value, found := entry[k]
		if !found {
			missing()
			return
		}
		entry, found = value.(map[string]any)
		if !found {
			invalid()
			return
		}
	}
	flag, unsupported := "enabled", "disabled"
	if name == "opencode" {
		flag, unsupported = unsupported, flag
	}
	if _, found := entry[unsupported]; found {
		invalid()
		return
	}
	if v, ok := entry[flag]; ok {
		set, valid := v.(bool)
		if !valid {
			invalid()
			return
		}
		if set == (flag == "disabled") {
			r.add(name+"_disabled", "info", label+" — запись MCP отключена.", "Если нужен MCP, проверьте "+flag+" и перезапустите клиент.")
			return
		}
	}
	var cmd string
	var args []any
	var ok bool
	if name == "codex" {
		cmd, _ = entry["command"].(string)
		args, ok = entry["args"].([]any)
		if _, remote := entry["url"]; remote {
			invalid()
			return
		}
	} else {
		args, ok = entry["command"].([]any)
		if entry["type"] != "local" || len(args) == 0 {
			invalid()
			return
		}
		cmd, _ = args[0].(string)
		args = args[1:]
	}
	if !ok || cmd == "" || len(args) == 0 || args[0] != "mcp" {
		invalid()
		return
	}
	if !sameBinary(a.binary, cmd) {
		r.add(name+"_binary", "warning", label+" — запись указывает на другой или недоступный CLI.", "Укажите абсолютный путь к этому broker с первым аргументом mcp.")
		return
	}
	home := a.home
	for _, key := range []string{"env", "environment"} {
		if value, exists := entry[key]; exists {
			m, valid := value.(map[string]any)
			if !valid {
				invalid()
				return
			}
			if raw, exists := m["HOME"]; exists {
				home, _ = raw.(string)
			}
		}
	}
	target, observe, valid := mcpFlags(args[1:])
	if !valid {
		invalid()
		return
	}
	if target == "" {
		target = filepath.Join(home, ".resource-broker")
	}
	if !filepath.IsAbs(target) || filepath.Clean(target) != a.dir {
		r.add(name+"_profile", "warning", label+" — запись выбирает другой профиль.", "Укажите после mcp аргументы --state-dir и абсолютный путь выбранного профиля.")
		return
	}
	if observe {
		r.add(name+"_observe", "info", label+" — запись MCP только для наблюдения.", "Для отправки задач доверенным клиентом проверьте --observe-only.")
		return
	}
	r.add(name+"_configured", "ok", label+" — бинарник и профиль в записи MCP совпадают.", "")
}

// Accept only the documented local MCP flags. Never invoke a shell or expand
// client-controlled expressions to guess what will actually be executed.
func mcpFlags(args []any) (dir string, observe, valid bool) {
	seen := false
	for len(args) > 0 {
		arg, _ := args[0].(string)
		args = args[1:]
		key, value, has := strings.Cut(arg, "=")
		switch key {
		case "--state-dir":
			if dir != "" {
				return
			}
			if !has && len(args) > 0 {
				value, _ = args[0].(string)
				args = args[1:]
			}
			if value == "" {
				return
			}
			dir = value
		case "--observe-only":
			if seen || (has && value != "true" && value != "false") {
				return
			}
			seen = true
			observe = !has || value == "true"
		default:
			return
		}
	}
	return dir, observe, true
}

type hookFile struct {
	Hooks struct {
		Pre []struct {
			Matcher string                           `json:"matcher"`
			Hooks   []struct{ Type, Command string } `json:"hooks"`
		} `json:"PreToolUse"`
	} `json:"hooks"`
}

var guardCommand = regexp.MustCompile(`^((?:/[^\s'";&|$<>]+/)?python3) +('(?:[^']|'\\'')+'|"[^"$]+"|/[^\s'";&|$<>]+)( --project-only)?$`)

func (a agent) hook(r *Report, path string) {
	data, err := limitedFile(path)
	var cfg hookFile
	if !os.IsNotExist(err) && (err != nil || json.Unmarshal(data, &cfg) != nil || bytes.Equal(bytes.TrimSpace(data), []byte("null"))) {
		r.add("hook_invalid", "warning", "Не удалось проверить hooks.json.", "Сверьте права и формат файла Codex.")
		return
	}
	found := false
	for _, group := range cfg.Hooks.Pre {
		for _, hook := range group.Hooks {
			if !strings.Contains(hook.Command, "gradle_guard.py") {
				continue
			}
			found = true
			m := guardCommand.FindStringSubmatch(hook.Command)
			if m == nil || hook.Type != "command" || (group.Matcher != "^Bash$" && group.Matcher != "Bash" && group.Matcher != "") {
				continue
			}
			script := strings.ReplaceAll(strings.Trim(m[2], "'\""), `'\''`, "'")
			if !filepath.IsAbs(script) || filepath.Base(script) != "gradle_guard.py" || !regular(script) {
				continue
			}
			if _, err := exec.LookPath(m[1]); err != nil {
				continue
			}
			if m[3] != "" {
				r.add("hook_project", "info", "Хук указан с --project-only.", "Проверьте навык в проекте и доверие в Codex.")
			} else {
				r.add("hook_configured", "ok", "В PreToolUse найден вызов скрипта Gradle.", "Проверьте доверие к хуку в Codex.")
			}
			return
		}
	}
	if found {
		r.add("hook_unverified", "warning", "Не удалось подтвердить команду хука Gradle.", "Проверьте matcher Bash, python3 и абсолютный путь к gradle_guard.py.")
		return
	}
	root := filepath.Dir(providerPath(a.home, a.binary))
	if regular(filepath.Join(root, "gradle_guard.py")) || regular(filepath.Join(root, "examples/codex-hooks/gradle_guard.py")) {
		r.add("hook_inactive", "info", "Скрипт Gradle найден без стандартной записи PreToolUse.", "При необходимости добавьте запись из examples/codex-hooks/hooks.json.")
	} else {
		r.add("hook_missing", "info", "Хук Gradle не обнаружен.", "Для блокировки прямых вызовов проверьте установку скрипта и настройку PreToolUse.")
	}
}
