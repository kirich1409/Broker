package service

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	hooks "resourcebroker/examples/codex-hooks"
	skill "resourcebroker/skills/resource-broker"
)

const setupUsage = `broker setup list
broker setup codex (--user | --project DIR) [--mcp] [--hook]
broker setup opencode (--user | --project DIR) --mcp
broker setup shared (--user | --project DIR) --skill

Дополнительно: [--state-dir DIR] [--full-access] [--undo] [--apply SHA256]
По умолчанию только просмотр. Укажите абсолютный каталог проекта.
MCP по умолчанию только для наблюдения. Полный доступ разрешает запуск команд
с правами пользователя во всех рабочих каталогах брокера.
Для смены доступа сначала просмотрите и примените --undo.
При отмене не указывайте --full-access, он несовместим с --undo.`

func codexDir(home string) string {
	if v := os.Getenv("CODEX_HOME"); v != "" {
		return v
	}
	return filepath.Join(home, ".codex")
}

func openCodeDir(home string) string {
	xdg := os.Getenv("XDG_CONFIG_HOME")
	if xdg == "" {
		xdg = filepath.Join(home, ".config")
	}
	return filepath.Join(xdg, "opencode")
}

func setupList(home string, out io.Writer) {
	fmt.Fprintln(out, "Поддерживаемые клиенты. Проверяются только PATH и наличие пользовательских файлов.")
	for _, name := range []string{"codex", "opencode"} {
		path := filepath.Join(codexDir(home), "config.toml")
		parts := "MCP, PreToolUse"
		if name == "opencode" {
			path = filepath.Join(openCodeDir(home), "opencode.json")
			parts = "MCP"
		}
		_, err := exec.LookPath(name)
		configured := "не найден"
		paths := []string{path}
		if name == "opencode" {
			paths = append(paths, path+"c")
		}
		for _, f := range paths {
			if _, e := os.Lstat(f); e == nil {
				configured = "найден"
				break
			} else if !os.IsNotExist(e) {
				configured = "не проверен"
			}
		}
		bin := "не найден"
		if err == nil {
			bin = "найден"
		}
		fmt.Fprintf(out, "%s — %s. CLI %s, файл настроек %s.\n", name, parts, bin, configured)
	}
	fmt.Fprintln(out, "shared — общий навык для обоих клиентов.")
	fmt.Fprintln(out, setupUsage)
}

func Setup(home string, args []string, out io.Writer) error {
	if len(args) == 0 || len(args) == 1 && args[0] == "list" {
		setupList(home, out)
		return nil
	}
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Fprintln(out, setupUsage)
		return nil
	}
	opt := setupOptions{Client: args[0]}
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.BoolVar(&opt.User, "user", false, "")
	fs.StringVar(&opt.Project, "project", "", "")
	fs.StringVar(&opt.State, "state-dir", filepath.Join(home, ".resource-broker"), "")
	fs.BoolVar(&opt.MCP, "mcp", false, "")
	fs.BoolVar(&opt.Full, "full-access", false, "")
	fs.BoolVar(&opt.Skill, "skill", false, "")
	fs.BoolVar(&opt.Hook, "hook", false, "")
	fs.BoolVar(&opt.Undo, "undo", false, "")
	apply := fs.String("apply", "", "")
	err := fs.Parse(args[1:])
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(out, setupUsage)
		return nil
	}
	valid := err == nil && fs.NArg() == 0 && opt.User != (opt.Project != "") &&
		(opt.MCP || opt.Hook || opt.Skill) && (!opt.Full || opt.MCP && !opt.Undo) &&
		(opt.Client == "codex" && !opt.Skill || opt.Client == "opencode" && opt.MCP && !opt.Hook && !opt.Skill ||
			opt.Client == "shared" && opt.Skill && !opt.MCP && !opt.Hook)
	fs.Visit(func(f *flag.Flag) {
		if f.Value.String() == "" || f.Name == "state-dir" && !opt.MCP {
			valid = false
		}
	})
	if !valid {
		return errors.New(setupUsage)
	}
	bin := ""
	if opt.MCP && !opt.Undo {
		bin, err = binaryPath()
		if err != nil || !safe(bin+opt.State) || !filepath.IsAbs(opt.State) || filepath.Clean(opt.State) != opt.State ||
			len(filepath.Join(opt.State, "broker.sock")) >= 104 {
			return errors.New("проверьте путь CLI и короткий абсолютный --state-dir")
		}
	}
	p, err := makePlan(home, bin, opt)
	if err != nil {
		return err
	}
	if *apply != "" && *apply != p.digest() {
		return staleSetup
	}
	fmt.Fprint(out, p.notes.String())
	if len(p.Edits) == 0 {
		fmt.Fprintln(out, "Изменений нет.")
		return nil
	}
	fmt.Fprintf(out, "Приватный журнал и резервные копии в %q могут содержать секреты. Не публикуйте их.\n", p.Store)
	if *apply == "" {
		fmt.Fprintf(out, "Предпросмотр. Для подтверждения повторите те же аргументы и добавьте --apply %s\n", p.digest())
		return nil
	}
	if err = p.apply(); err != nil {
		return err
	}
	fmt.Fprintln(out, "Изменения записаны. Перезапустите клиент самостоятельно и проверьте настройки доверия.")
	return nil
}

func (p *setupPlan) components() error {
	o := p.Options
	if o.Undo {
		p.note("Отмена только своих изменений.")
	}
	if o.Skill {
		root := p.Home
		if !o.User {
			root = o.Project
		}
		p.note("Общий навык обоих клиентов. Добавляет инструкции, не выдаёт права MCP.")
		return p.component("shared.skill", filepath.Join(root, ".agents/skills/resource-broker/SKILL.md"), func(old setupImage) (string, error) {
			if old.Mode != 0 && old.Data != skill.Markdown {
				return "", existingEntry
			}
			return skill.Markdown, nil
		})
	}
	args := []string{"mcp", "--state-dir", o.State}
	if o.MCP && !o.Undo {
		if o.Full {
			p.note("ПОЛНЫЙ ДОСТУП — команды, файлы и аренды с правами служебного пользователя. Права не ограничены проектом.")
		} else {
			args = append(args, "--observe-only")
			p.note("Только наблюдение — capabilities, status и wait. Доступны сведения и статусы общих ресурсов.")
		}
		p.note("resource_broker — %q %q, таймаут инструмента 1800 с.", p.Binary, args)
	}
	if o.Client == "opencode" {
		return p.openCode(args)
	}
	dir := codexDir(p.Home)
	if !o.User {
		if !o.Undo {
			if err := p.codexLayers(dir, true); err != nil {
				return err
			}
		}
		dir = filepath.Join(o.Project, ".codex")
	}
	if !o.Undo && o.Hook {
		if err := p.codexLayers(dir, false); err != nil {
			return err
		}
	}
	if o.MCP {
		err := p.component("codex.mcp", filepath.Join(dir, "config.toml"), func(old setupImage) (string, error) {
			return codexMCP(old.Data, p.Binary, args)
		})
		if err != nil {
			return err
		}
	}
	if !o.Hook {
		return nil
	}
	return p.component("codex.hook", filepath.Join(dir, "hooks.json"), func(old setupImage) (string, error) {
		path := filepath.Join(p.Store, fingerprint(hooks.GradleGuard), "gradle_guard.py")
		if err := p.keep(path, hooks.GradleGuard); err != nil {
			return "", err
		}
		cmd := "python3 '" + strings.ReplaceAll(path, "'", `'\''`) + "'"
		if o.User {
			cmd += " --project-only"
			p.note("Хук действует только при наличии проектного .agents/skills/resource-broker/SKILL.md. Без него запрета нет.")
		}
		p.note("PreToolUse ^Bash$ — %q. Для запрета прямых вызовов Gradle нужен Python 3. Доверие к проекту и хуку подтвердите лично.", cmd)
		data := old.Data
		if old.Mode == 0 {
			data = "{}"
		}
		return codexHook(data, cmd)
	})
}

func (p *setupPlan) codexLayers(dir string, userLayer bool) error {
	conf, err := p.read(filepath.Join(dir, "config.toml"))
	if err != nil {
		return err
	}
	if err = parseCodex(conf.Data, userLayer && p.Options.MCP, p.Options.Hook); err != nil {
		return err
	}
	if userLayer && p.Options.Hook {
		f, err := p.read(filepath.Join(dir, "hooks.json"))
		if err != nil {
			return err
		}
		if f.Mode != 0 {
			d, err := parseDocument(f.Data, false)
			if err != nil {
				return err
			}
			if d.guard {
				return existingEntry
			}
		}
	}
	return nil
}

func (p *setupPlan) opencodePath(root string) (string, error) {
	path := filepath.Join(root, "opencode.json")
	plain, err := p.read(path)
	if err != nil {
		return "", err
	}
	withComments, err := p.read(path + "c")
	if err != nil {
		return "", err
	}
	if withComments.Mode != 0 {
		if plain.Mode != 0 {
			return "", existingEntry
		}
		path += "c"
	}
	return path, nil
}

func (p *setupPlan) openCode(args []string) error {
	o := p.Options
	if os.Getenv("OPENCODE_CONFIG") != "" || os.Getenv("OPENCODE_CONFIG_CONTENT") != "" || os.Getenv("OPENCODE_CONFIG_DIR") != "" {
		return existingEntry
	}
	if !o.Undo && (strings.Contains(p.Binary+o.State, "{env:") || strings.Contains(p.Binary+o.State, "{file:")) {
		return errors.New("подстановки в путях OpenCode запрещены")
	}
	dir := openCodeDir(p.Home)
	if !o.User {
		if !o.Undo {
			for _, prefix := range []string{dir, filepath.Join(o.Project, ".opencode")} {
				file, err := p.opencodePath(prefix)
				if err != nil {
					return err
				}
				current, err := p.read(file)
				if err != nil {
					return err
				}
				if current.Mode != 0 {
					if _, err := openCodeMCP(current.Data, strings.HasSuffix(file, ".jsonc"), nil); err != nil {
						return err
					}
				}
			}
		}
		dir = o.Project
	}
	path, err := p.opencodePath(dir)
	if err != nil {
		return err
	}
	return p.component("opencode.mcp", path, func(old setupImage) (string, error) {
		data := old.Data
		if old.Mode == 0 {
			data = "{}"
		}
		return openCodeMCP(data, strings.HasSuffix(path, ".jsonc"), append([]string{p.Binary}, args...))
	})
}
