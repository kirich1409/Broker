package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

type setupOptions struct {
	Client, Project, State             string
	User, MCP, Skill, Hook, Full, Undo bool
}

type setupPlan struct {
	Options             setupOptions
	Home, Binary, Store string
	ScopeID             string
	Inputs              map[string]string
	Edits               []setupEdit
	notes               strings.Builder
}

func (p *setupPlan) note(format string, args ...any) {
	fmt.Fprintf(&p.notes, format+"\n", args...)
}

func (p *setupPlan) read(path string) (setupImage, error) {
	img, err := readSetup(path)
	if err != nil {
		return setupImage{}, err
	}
	key := fmt.Sprintf("%o:%s", img.Mode, fingerprint(img.Data))
	if prior, ok := p.Inputs[path]; ok && prior != key {
		return setupImage{}, staleSetup
	}
	p.Inputs[path] = key
	return img, nil
}

func (p *setupPlan) digest() string {
	b, _ := json.Marshal(p)
	return fingerprint(string(b))
}

// The immutable copies remain private after undo. A separate, checksummed
// active receipt binds each destination to exactly one before/after pair.
type setupReceipt struct {
	Key, Target   string
	Before, After string
	Mode          uint32
}

func (r setupReceipt) encode() string {
	b, _ := json.Marshal(r)
	return fingerprint(string(b)) + "\n" + string(b)
}

var editedSetup = errors.New("файл, квитанция или копия изменены, сохраните ручные правки и проверьте состояние")
var foreignSetup = errors.New("нет квитанции на этот файл, отмена чужих настроек запрещена")

func (p *setupPlan) keep(path, contents string) error {
	img, err := p.read(path)
	if err != nil {
		return err
	}
	want := setupImage{contents, 0600}
	if img.Mode == 0 {
		for _, edit := range p.Edits {
			if edit.Path == path && edit.New == want {
				return nil
			}
		}
		p.Edits = append(p.Edits, setupEdit{path, img, want})
	} else if img != want {
		return editedSetup
	}
	return nil
}

func (p *setupPlan) component(label, path string, render func(setupImage) (string, error)) error {
	cur, err := p.read(path)
	if err != nil {
		return err
	}
	target := physicalPath(path)
	ownerPath := target
	// Moving or deleting opencode.jsonc must not silently switch to a new
	// unowned opencode.json while a receipt for the old file is active.
	if label == "opencode.mcp" {
		ownerPath = strings.TrimSuffix(target, "c")
	}
	key := fingerprint(p.ScopeID + "\n" + label + "\n" + ownerPath)
	marker := filepath.Join(p.Store, key+".json")
	saved, err := p.read(marker)
	if err != nil {
		return err
	}
	var receipt setupReceipt
	before := cur
	if saved.Mode != 0 {
		_, data, _ := strings.Cut(saved.Data, "\n")
		if saved.Mode != 0600 || json.Unmarshal([]byte(data), &receipt) != nil || saved.Data != receipt.encode() ||
			receipt.Key != key || receipt.Target != target || receipt.After != fingerprint(cur.Data) || cur.Mode != fileMode(receipt.Mode) {
			return editedSetup
		}
		before = setupImage{}
		if receipt.Mode != 0 {
			if len(receipt.Before) != 64 || strings.ContainsAny(receipt.Before, "/\x00") {
				return editedSetup
			}
			bak, err := p.read(filepath.Join(p.Store, receipt.Before+".bak"))
			if err != nil || bak.Mode != 0600 || fingerprint(bak.Data) != receipt.Before {
				return editedSetup
			}
			before = setupImage{bak.Data, receipt.Mode}
		}
		if p.Options.Undo {
			action := "восстановить исходные байты"
			if before.Mode == 0 {
				action = "удалить созданный файл"
			}
			p.note("%s — %s %q", label, action, path)
			p.Edits = append(p.Edits, setupEdit{path, cur, before}, setupEdit{marker, saved, setupImage{}})
			return nil
		}
	}
	if p.Options.Undo {
		if cur.Mode != 0 {
			return foreignSetup
		}
		p.note("%s — файл отсутствует, изменений нет: %q", label, path)
		return nil
	}
	data, err := render(before)
	if err != nil {
		return err
	}
	if len(data) > setupLimit {
		return unsafeSetup
	}
	next := setupImage{data, fileMode(before.Mode)}
	if next == cur {
		if saved.Mode == 0 {
			p.note("%s — совпадающий сторонний файл остаётся без управления: %q", label, path)
		} else {
			p.note("%s — уже настроено: %q", label, path)
		}
		return nil
	}
	if saved.Mode != 0 {
		return errors.New("другая управляемая настройка, сначала просмотрите и примените --undo")
	}
	receipt = setupReceipt{Key: key, Target: target, Before: fingerprint(before.Data), After: fingerprint(next.Data), Mode: before.Mode}
	action := "создать"
	if before.Mode != 0 {
		action = "дополнить"
		if err := p.keep(filepath.Join(p.Store, receipt.Before+".bak"), before.Data); err != nil {
			return err
		}
	}
	p.note("%s — %s %q", label, action, path)
	p.Edits = append(p.Edits, setupEdit{marker, saved, setupImage{receipt.encode(), 0600}}, setupEdit{path, cur, next})
	return nil
}

func fileMode(previous uint32) uint32 {
	if previous == 0 {
		return 0600
	}
	return previous
}

func setupRoot(path string) (unix.Stat_t, error) {
	fd, err := setupDirectory(path, false)
	if err != nil {
		return unix.Stat_t{}, unsafeSetup
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil {
		return st, unsafeSetup
	}
	return st, nil
}

func (p *setupPlan) storeDir(create bool) (int, error) {
	fd, err := setupDirectory(p.Store, create)
	if err == unix.ENOENT && !create {
		return -1, nil
	}
	if err != nil {
		return -1, unsafeSetup
	}
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Mode&0777 != 0700 {
		unix.Close(fd)
		return -1, unsafeSetup
	}
	return fd, nil
}

func makePlan(home, binary string, opt setupOptions) (*setupPlan, error) {
	p := &setupPlan{Options: opt, Home: home, Binary: binary, Store: filepath.Join(home, ".local/state/resource-broker/setup"), Inputs: make(map[string]string)}
	h, err := setupRoot(home)
	if err != nil {
		return nil, err
	}
	if opt.User {
		p.ScopeID = fmt.Sprintf("user:%d:%d", h.Dev, h.Ino)
		p.note("Область — пользователь %q.", home)
	} else {
		d, err := setupRoot(opt.Project)
		proj, store := strings.ToLower(physicalPath(opt.Project))+"/", strings.ToLower(physicalPath(p.Store))+"/"
		if err != nil || d.Dev == h.Dev && d.Ino == h.Ino || strings.HasPrefix(store, proj) || strings.HasPrefix(proj, store) {
			return nil, errors.New("укажите существующий собственный проект отдельно от HOME, без ссылок")
		}
		p.ScopeID = fmt.Sprintf("project:%d:%d", d.Dev, d.Ino)
		if opt.Client == "codex" && strings.EqualFold(physicalPath(filepath.Join(opt.Project, ".codex")), physicalPath(filepath.Clean(codexDir(home)))) ||
			opt.Client == "opencode" && strings.EqualFold(physicalPath(opt.Project), physicalPath(openCodeDir(home))) {
			return nil, errors.New("проект совпадает с пользовательской конфигурацией")
		}
		p.note("Область — проект %q. Проверьте локальные абсолютные пути перед публикацией изменений.", opt.Project)
	}
	fd, err := p.storeDir(false)
	if err != nil {
		return nil, err
	}
	if fd >= 0 {
		unix.Close(fd)
	}
	if err = p.components(); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *setupPlan) apply() error {
	fd, err := p.storeDir(true)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB) != nil {
		return errors.New("другая настройка выполняется, повторите просмотр")
	}
	next, err := makePlan(p.Home, p.Binary, p.Options)
	if err != nil {
		return err
	}
	if p.digest() != next.digest() {
		return staleSetup
	}
	return commitSetup(next.Edits)
}
