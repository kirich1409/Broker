package service

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"resourcebroker/internal/api"
	"resourcebroker/internal/config"
	"resourcebroker/internal/store"
)

type InitOptions struct {
	Template, Providers, Serial, Replace string
	Capacity                             int
	Apply                                bool
}

func providerPath(home, bin string) string {
	bindir := filepath.Dir(bin)
	if bin == filepath.Join(home, ".local/bin/broker") {
		return filepath.Join(home, ".local/share/resource-broker/providers")
	}
	if filepath.Base(bindir) == "bin" {
		prefix := filepath.Dir(bindir)
		if filepath.Base(prefix) == "resource-broker" && filepath.Base(filepath.Dir(prefix)) == "opt" {
			return filepath.Join(prefix, "libexec/providers")
		}
		// Also recognize a linked Homebrew bin entry, without pinning a keg.
		opt := filepath.Join(prefix, "opt/resource-broker")
		a, err := os.Stat(bin)
		b, e := os.Stat(filepath.Join(opt, "bin/broker"))
		if err == nil && e == nil && os.SameFile(a, b) {
			return filepath.Join(opt, "libexec/providers")
		}
	}
	return filepath.Join(bindir, "providers")
}

func Init(home, dir string, opt InitOptions, output, notes io.Writer) error {
	if !filepath.IsAbs(home) || !safe(home+dir+opt.Providers) || len(filepath.Join(dir, "broker.sock")) >= 104 {
		return errors.New("expected single-line paths, absolute HOME and socket path shorter than 104 bytes")
	}
	if opt.Replace != "" && !opt.Apply {
		return errors.New("--replace requires --apply")
	}
	withDrivers := opt.Template == "gradle-android" || opt.Template == "node-playwright"
	if opt.Providers != "" {
		if !withDrivers {
			return errors.New("--providers-dir requires a template with providers")
		}
		abs, err := filepath.Abs(opt.Providers)
		if err != nil {
			return err
		}
		opt.Providers = abs
	} else if withDrivers {
		bin, err := binaryPath()
		if err != nil {
			return err
		}
		opt.Providers = providerPath(home, bin)
	}
	if !safe(opt.Providers) {
		return errors.New("invalid provider path")
	}
	data, required, err := config.Initial(opt.Template, opt.Capacity, opt.Providers, opt.Serial)
	if err != nil {
		return err
	}
	if err := api.CheckPrivateDir(dir); err != nil && !os.IsNotExist(err) {
		return err
	}
	old, version, err := config.Snapshot(dir)
	if err != nil {
		return err
	}
	if opt.Serial != "" {
		fmt.Fprintln(notes, "Private output: the TOML includes your explicit device serial.")
	}
	if _, err = output.Write(data); err != nil {
		return err
	}
	switch opt.Template {
	case "gradle-android":
		fmt.Fprintln(notes, "Use build with ./gradlew --no-daemon. ADB requires --serial, Python 3 and adb on the coordinator PATH.")
	case "node-playwright":
		fmt.Fprintln(notes, "Use Node 22+, Chrome and Playwright visible to chrome.cjs. LaunchAgent does not copy NODE_PATH.")
	case "xcode":
		fmt.Fprintln(notes, "Use build with xcodebuild. The example timeout is 120m.")
	}
	same := bytes.Equal(old, data)
	if version != "" && !same && opt.Replace == "" {
		fmt.Fprintf(notes, "Full replacement of broker.toml. Review existing settings locally before repeating with --apply --replace %s\n", version)
	}
	if !opt.Apply {
		switch {
		case same:
			fmt.Fprintln(notes, "Preview only. Already identical.")
		case version == "":
			fmt.Fprintln(notes, "Preview only. Repeat with --apply to create broker.toml.")
		}
		return nil
	}
	if opt.Replace != "" && opt.Replace != version {
		return config.ErrStale
	}
	if version != "" && !same && opt.Replace == "" {
		return errors.New("existing profile preserved")
	}
	for _, name := range required {
		path := filepath.Join(opt.Providers, name)
		f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			return fmt.Errorf("missing or unreadable provider %s: check --providers-dir", name)
		}
		st, err := f.Stat()
		f.Close()
		if err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
			return fmt.Errorf("incomplete provider %s: check --providers-dir", name)
		}
	}
	if err = api.EnsurePrivateDir(dir); err != nil {
		return err
	}
	service, err := lockService(dir)
	if err != nil {
		return err
	}
	defer service.Close()
	lock, err := api.LockDir(dir)
	if err != nil {
		return fmt.Errorf("stop the profile before applying: %w", err)
	}
	defer lock.Close()
	_, jobs, leases, err := store.StoppedStatus(dir)
	if err != nil {
		return err
	}
	if jobs+leases != 0 {
		return errors.New("unfinished work: recover the profile and finish jobs and leases before applying")
	}
	backup, err := config.PublishInitial(dir, data, version)
	if backup != "" {
		fmt.Fprintln(notes, "Private backup:", filepath.Base(backup))
	}
	if err != nil {
		return err
	}
	if same {
		fmt.Fprintln(notes, "Unchanged broker.toml.")
	} else {
		fmt.Fprintln(notes, "Saved broker.toml.")
	}
	fmt.Fprintln(notes, "Start the coordinator with the same profile (broker service start or broker serve), then check broker capabilities.")
	return nil
}
