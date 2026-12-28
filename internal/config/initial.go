package config

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"syscall"

	"github.com/pelletier/go-toml/v2"
)

// Same allowlist as providers/android_adb.py. Never infer a device from the
// caller's environment or from attached hardware.
var serialPattern = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,127}$`)

// Initial builds the exact file shown to the user. Driver paths must be
// absolute because serve and a LaunchAgent may start in different directories.
func Initial(template string, capacity int, providers, serial string) (data []byte, required []string, err error) {
	if serial != "" && (template != "gradle-android" || !serialPattern.MatchString(serial)) {
		return nil, nil, errors.New("expected a dedicated ADB serial for gradle-android")
	}
	data = fmt.Appendf(nil, "[pools.compute]\ncapacity = %d\n\n[workloads.build]\npool = \"compute\"\n", capacity)
	drivers := map[string]Provider{}
	switch template {
	case "minimal":
	case "xcode":
		data = append(data, '\n')
		data = append(data, "[timeouts]\nexecution = \"120m\"\nmax-execution = \"120m\"\n"...)
	case "gradle-android":
		if serial == "" {
			serial = "YOUR_SERIAL"
		} else {
			required = []string{"android_adb.py"}
		}
		drivers["adb"] = Provider{Command: "python3", Args: []string{filepath.Join(providers, "android_adb.py"), "--serial", serial}}
	case "node-playwright":
		required = []string{"preview.cjs", "chrome.cjs", "local-slot.cjs"}
		for _, name := range []string{"chrome", "preview"} {
			drivers[name] = Provider{Command: "node", Args: []string{filepath.Join(providers, name+".cjs")}}
		}
	default:
		return nil, nil, errors.New("expected minimal, gradle-android, xcode or node-playwright")
	}
	if len(drivers) > 0 {
		section, err := toml.Marshal(map[string]map[string]Provider{"providers": drivers})
		if err != nil {
			return nil, nil, err
		}
		data = append(data, '\n')
		if len(required) == 0 {
			data = append(data, "# Disabled. Pass --serial for a dedicated ADB device.\n# "...)
			section = bytes.ReplaceAll(bytes.TrimSuffix(section, []byte("\n")), []byte("\n"), []byte("\n# "))
			section = append(section, '\n')
		}
		data = append(data, section...)
	}
	_, err = parse(data, "preview")
	return data, required, err
}

// Snapshot reads even malformed TOML without printing or parsing its contents.
// An absent file has an empty version, distinct from the digest of an empty file.
func Snapshot(dir string) ([]byte, string, error) {
	f, err := os.OpenFile(filepath.Join(dir, filename), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if os.IsNotExist(err) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, "", err
	}
	if !st.Mode().IsRegular() || st.Sys().(*syscall.Stat_t).Nlink != 1 || st.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
		return nil, "", errors.New("expected an owned regular broker.toml without links")
	}
	const limit = 1 << 20
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) > limit {
		return nil, "", errors.New("broker.toml exceeds the 1 MiB init limit")
	}
	return data, fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

// Inspect uses the same bounded, no-follow snapshot as init, including when
// there is no profile yet. Its parse errors must not be printed by doctor.
func Inspect(dir string) (Profile, error) {
	data, version, err := Snapshot(dir)
	if err != nil {
		return Profile{}, err
	}
	if version == "" {
		version = "default"
	}
	return parse(data, version)
}

// PublishInitial runs under service.lock and broker.lock. Creation never
// clobbers a newly appeared file. Keep the backup private and byte-exact.
func PublishInitial(dir string, data []byte, version string) (string, error) {
	old, current, err := Snapshot(dir)
	if err != nil {
		return "", err
	}
	if current != version {
		return "", ErrStale
	}
	if bytes.Equal(data, old) {
		return "", nil
	}
	tmp, err := writePrivate(dir, ".profile-*", data)
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp)
	path := filepath.Join(dir, filename)
	if version == "" {
		return "", os.Link(tmp, path)
	}
	backup, err := writePrivate(dir, "broker.toml.backup-*", old)
	if err != nil {
		return "", err
	}
	if _, current, err = Snapshot(dir); err != nil || current != version {
		return backup, ErrStale
	}
	return backup, os.Rename(tmp, path)
}
