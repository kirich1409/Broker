package service

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"resourcebroker/internal/api"
	"resourcebroker/internal/config"
	"resourcebroker/internal/leases"
	"resourcebroker/internal/store"
	"resourcebroker/internal/version"
)

// Only constants and aggregate counts can enter a report. In particular,
// never include error text from files, subprocesses or the local socket.
type Check struct {
	Code    string `json:"code"`
	Level   string `json:"level"`
	Message string `json:"message"`
	Next    string `json:"next,omitempty"`
	Count   int    `json:"count,omitempty"`
}

type Report struct {
	Format  int     `json:"format"`
	Version string  `json:"version"`
	Commit  string  `json:"commit"`
	Schema  int     `json:"schema"`
	Checks  []Check `json:"checks"`
}

func (r *Report) add(code, level, message, next string) {
	r.Checks = append(r.Checks, Check{Code: code, Level: level, Message: message, Next: next})
}

func (r Report) ExitCode() int {
	for _, check := range r.Checks {
		if check.Level == "error" {
			return 1
		}
	}
	return 0
}

func (r Report) String() string {
	var out strings.Builder
	fmt.Fprintf(&out, "Resource Broker %s (%s) · поддерживаемая схема SQLite %d\n", r.Version, r.Commit, r.Schema)
	levels := map[string]string{"ok": "ОК", "info": "Справка", "warning": "Внимание", "error": "Ошибка"}
	for _, c := range r.Checks {
		fmt.Fprintf(&out, "%s [%s] %s", levels[c.Level], c.Code, c.Message)
		if c.Count > 0 {
			fmt.Fprintf(&out, " (%d)", c.Count)
		}
		out.WriteByte('\n')
		if c.Next != "" {
			fmt.Fprintf(&out, "  → %s\n", c.Next)
		}
	}
	return out.String()
}

func Doctor(home, dir string) Report {
	bin, err := binaryPath()
	if err != nil {
		bin = ""
	}
	a := newAgent(home, dir, bin)
	a.ctl = func(args ...string) ([]byte, error) { return runLaunchctl(2*time.Second, args...) }
	return a.doctor()
}

func (a agent) doctor() Report {
	r := Report{Format: 1, Version: version.Name, Commit: version.Commit, Schema: store.SchemaVersion}
	if !filepath.IsAbs(a.home) || !filepath.IsAbs(a.dir) || !safe(a.home+a.dir) {
		r.add("path_invalid", "error", "Неподходящий путь профиля.", "Проверьте HOME и --state-dir.")
		return r
	}
	err := api.CheckPrivateDir(a.dir)
	if err != nil && !os.IsNotExist(err) {
		r.add("profile_unsafe", "error", "Каталог профиля недоступен или небезопасен.", "Проверьте владельца, режим 0700 и отсутствие ссылки.")
	} else {
		if os.IsNotExist(err) {
			r.add("profile_missing", "info", "Каталог профиля ещё не создан.", "Для выбора настроек посмотрите broker init.")
		}
		p, err := config.Inspect(a.dir)
		if err != nil {
			r.add("config_invalid", "error", "Не удалось прочитать или проверить broker.toml.", "Сверьте права, синтаксис и поля с broker init. Не заменяйте файл без проверки.")
			p = config.Profile{}
		} else if p.Version == "default" {
			r.add("config_default", "ok", "Используется стандартный профиль без broker.toml.", "")
		} else {
			r.add("config_ok", "ok", "Файл broker.toml прошёл проверку.", "")
		}
		state, passive := a.socketCheck(&r)
		if state.Schema > 0 {
			r.schema(state.Schema)
			if state.Version != version.Name || state.Commit != version.Commit {
				r.add("version_mismatch", "warning", "Версии или сборки CLI и координатора различаются.", "Сверьте установку и смените версию после завершения работ.")
			} else {
				r.add("version_match", "ok", "Метки версии CLI и координатора совпадают.", "")
			}
		} else {
			r.diskSchema(a.dir)
		}
		if err == nil {
			r.scripts(p)
			if passive && !state.Current {
				r.add("config_changed", "warning", "Содержимое профиля отличается от загруженного.", "Дождитесь перечитывания. После смены провайдеров перезапустите службу в период простоя.")
			}
			if len(p.Providers) > 0 && !passive {
				r.add("providers_unknown", "info", "Нет пассивного снимка провайдеров.", "Проверьте версию и готовность координатора.")
			}
		}
		if passive {
			r.cache(state.Providers)
		}
		a.launchCheck(&r, state.PID)
	}
	a.integrations(&r)
	return r
}

func (a agent) socketCheck(r *Report) (api.DoctorResult, bool) {
	path := filepath.Join(a.dir, "broker.sock")
	st, err := os.Lstat(path)
	switch {
	case len(path) >= 104:
		r.add("socket_path_long", "error", "Путь сокета длиннее допустимого.", "Выберите более короткий --state-dir во всех клиентах.")
	case os.IsNotExist(err):
		r.add("socket_missing", "error", "Сокет координатора отсутствует.", "Сверьте профиль и при необходимости выполните broker service start.")
	case err != nil || st.Mode()&os.ModeSocket == 0 || st.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()):
		r.add("socket_invalid", "error", "Не найден безопасный Unix-сокет текущего пользователя.", "Проверьте владельца и тип broker.sock, не удаляйте файлы работающей службы.")
	default:
		state, passive, e := api.Inspect(a.dir)
		var rpc *api.RPCError
		switch {
		case recovering(e):
			r.add("server_recovering", "error", "Координатор ещё восстанавливает состояние.", "Дождитесь готовности и повторите broker doctor.")
		case errors.As(e, &rpc) && rpc.Data.Reason == "incompatible_version":
			r.add("protocol_incompatible", "error", "Протокол сервера несовместим с v1.", "Сверьте версии координатора и клиентов.")
		case e != nil:
			r.add("socket_unreachable", "error", "Нет корректного ответа координатора.", "Сверьте профиль, проверьте состояние службы и её локальный журнал.")
		default:
			r.add("socket_ready", "ok", "Координатор ответил по протоколу v1.", "")
			if !passive {
				r.add("server_legacy", "warning", "Координатор не поддерживает полную диагностику.", "Проверьте версию и обновите службу в период простоя.")
			}
			return state, passive
		}
	}
	return api.DoctorResult{}, false
}

// Opening SQLite in read-only mode can still create WAL sidecars. Inspect only
// the fixed database header when there is no evidence of a pending journal.
func (r *Report) diskSchema(dir string) {
	path := filepath.Join(dir, "broker.sqlite")
	for _, suffix := range []string{"-wal", "-journal"} {
		if st, err := os.Lstat(path + suffix); !os.IsNotExist(err) && (err != nil || !st.Mode().IsRegular() || st.Size() > 0) {
			r.add("schema_unknown", "warning", "Журнал SQLite не позволяет подтвердить версию по заголовку.", "Сохраните профиль вместе с журналами и проверьте восстановление совместимой версией.")
			return
		}
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if os.IsNotExist(err) {
		r.add("database_missing", "info", "База профиля ещё не найдена.", "")
		return
	}
	if err == nil {
		defer f.Close()
		var header [100]byte
		if info, e := f.Stat(); e == nil && info.Mode().IsRegular() && info.Sys().(*syscall.Stat_t).Uid == uint32(os.Getuid()) {
			if _, e = io.ReadFull(f, header[:]); e == nil && string(header[:16]) == "SQLite format 3\x00" {
				page := int(binary.BigEndian.Uint16(header[16:18]))
				if page == 1 {
					page = 65536
				}
				if page >= 512 && page&(page-1) == 0 && info.Size() >= int64(page) && info.Size()%int64(page) == 0 {
					r.schema(int(binary.BigEndian.Uint32(header[60:64])))
					return
				}
			}
		}
	}
	r.add("database_invalid", "error", "Заголовок базы недоступен или повреждён.", "Проверьте права и резервную копию. Сохраните исходные файлы.")
}

func (r *Report) schema(n int) {
	switch {
	case n == r.Schema:
		r.add("schema_ok", "ok", "Номер схемы соответствует CLI.", "")
	case n > 0 && n < r.Schema:
		r.add("schema_upgrade", "warning", "Обнаружена более ранняя схема SQLite.", "Перед запуском сохраните копию остановленного профиля.")
	default:
		r.add("schema_incompatible", "error", "Номер схемы SQLite не поддерживается.", "Используйте совместимую версию брокера. Не открывайте базу старым бинарником.")
	}
}

func (a agent) launchCheck(r *Report, pid int) {
	o, err := a.owner()
	switch {
	case err != nil:
		r.add("launchagent_unmanaged", "warning", "Не удалось подтвердить принадлежность настроек LaunchAgent.", "Сверьте plist и запись установки, сохраните ручные правки.")
	case o.Binary == "":
		r.add("launchagent_absent", "info", "Автозапуск не настроен.", "Для ручного запуска действий не требуется.")
	case !sameBinary(a.binary, o.Binary):
		r.add("launchagent_binary", "warning", "Для автозапуска указан другой или недоступный CLI.", "Сверьте путь запуска службы и клиентов.")
	default:
		reg, e := a.registration(o)
		switch {
		case e != nil:
			r.add("launchagent_unknown", "warning", "Не удалось проверить регистрацию LaunchAgent.", "Сверьте регистрацию в своей графической сессии.")
		case !reg.loaded:
			r.add("launchagent_unloaded", "warning", "Файл LaunchAgent есть, регистрация отсутствует.", "Проверьте вход в систему и broker service status.")
		case reg.pid == 0:
			r.add("launchagent_idle", "info", "LaunchAgent загружен и остановлен.", "При необходимости выполните broker service start.")
		case reg.pid != pid:
			r.add("launchagent_mismatch", "warning", "Процесс LaunchAgent не подтверждён сокетом.", "Сверьте путь профиля и состояние службы.")
		default:
			r.add("launchagent_running", "ok", "Регистрация LaunchAgent соответствует координатору.", "")
		}
	}
}

func (r *Report) scripts(p config.Profile) {
	if len(p.Providers) == 0 {
		r.add("providers_none", "info", "В профиле нет внешних провайдеров.", "Для локальных сборок они необязательны.")
		return
	}
	var command, script, relative int
	for _, d := range p.Providers {
		if strings.ContainsRune(d.Command, '/') && !filepath.IsAbs(d.Command) {
			relative++
			continue
		}
		if _, err := exec.LookPath(d.Command); err != nil {
			command++
		}
		if len(d.Args) == 0 {
			continue
		}
		arg := d.Args[0]
		switch filepath.Ext(arg) {
		case ".py", ".cjs", ".js", ".mjs", ".sh":
			if !filepath.IsAbs(arg) {
				relative++
				continue
			}
			if !regular(arg) {
				script++
				continue
			}
			if (filepath.Base(arg) == "chrome.cjs" || filepath.Base(arg) == "preview.cjs") && !regular(filepath.Join(filepath.Dir(arg), "local-slot.cjs")) {
				script++
			}
		}
	}
	r.count(command, "provider_command_missing", "warning", "Не найдена программа провайдера в окружении CLI.", "Проверьте интерпретатор и PATH службы или задайте абсолютный путь.")
	r.count(script, "provider_script_missing", "warning", "Не найден скрипт или общий модуль провайдера.", "Проверьте наличие файлов из комплекта установки.")
	r.count(relative, "provider_relative", "warning", "Путь провайдера зависит от рабочего каталога serve.", "Используйте абсолютный путь к программе и скрипту.")
	if command+script+relative == 0 {
		r.count(len(p.Providers), "providers_configured", "ok", "Провайдеры объявлены, явных проблем с путями в окружении CLI нет.", "")
	}
}

func (r *Report) count(n int, code, level, message, next string) {
	if n <= 0 {
		return
	}
	r.Checks = append(r.Checks, Check{code, level, message, next, n})
}

func (r *Report) cache(h leases.ProviderHealth) {
	r.count(h.Unknown, "providers_unknown", "info", "У провайдеров нет свежего снимка.", "Проверьте после следующего штатного обращения.")
	r.count(h.Offline, "providers_offline", "warning", "Последняя проверка провайдера завершилась ошибкой.", "Сверьте программу, зависимости и окружение службы.")
	r.count(h.Empty, "providers_empty", "info", "Провайдеры вернули пустой каталог.", "Сверьте настройки доступных ресурсов.")
	r.count(h.Unavailable, "providers_unavailable", "warning", "В последних списках все ресурсы недоступны.", "Проверьте подключение и готовность ресурсов.")
	r.count(h.Online, "providers_online", "ok", "Провайдеры ответили и перечислили ресурсы.", "")
}
