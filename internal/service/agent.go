// Package service manages one user's local coordinator without signalling PIDs.
package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

type agent struct {
	home, dir, binary, label, plist, marker, domain string
	ctl                                             func(...string) ([]byte, error)
}

func newAgent(home, dir, binary string) agent {
	label := "local.resource-broker"
	if dir != filepath.Join(home, ".resource-broker") {
		key := sha256.Sum256([]byte(dir))
		label += fmt.Sprintf(".%x", key[:6])
	}
	return agent{home: home, dir: dir, binary: binary, label: label,
		plist:  filepath.Join(home, "Library/LaunchAgents", label+".plist"),
		marker: filepath.Join(dir, "launchagent.json"),
		domain: fmt.Sprintf("gui/%d", os.Getuid()), ctl: launchctl}
}

func safe(value string) bool {
	return utf8.ValidString(value) && strings.IndexFunc(value, unicode.IsControl) == -1
}

func launchctl(args ...string) ([]byte, error) {
	timeout := 10 * time.Second
	if args[0] == "kickstart" {
		// Current and legacy agents both have ThrottleInterval=10.
		timeout = 30 * time.Second
	}
	return runLaunchctl(timeout, args...)
}

func runLaunchctl(timeout time.Duration, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/launchctl", args...)
	var out cappedOutput
	cmd.Stdout = &out
	err := cmd.Run()
	if err != nil {
		var exit *exec.ExitError
		if args[0] == "print" && errors.As(err, &exit) && exit.ExitCode() == 113 {
			return nil, nil // service not found
		}
		return nil, fmt.Errorf("launchctl %s: %w (check your GUI login session)", args[0], err)
	}
	return out.buf.Bytes(), nil
}

type cappedOutput struct{ buf bytes.Buffer }

func (b *cappedOutput) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > 1<<20 {
		return 0, errors.New("launchctl output limit exceeded")
	}
	return b.buf.Write(p)
}

func (a agent) args(binary string, legacy bool) []string {
	args := []string{binary, "serve"}
	if !legacy {
		args = append(args, "--state-dir", a.dir)
	}
	return args
}

// Match the former plistlib output byte for byte for a legacy default install.
// New profiles also set HOME and include the absolute stable binary directory.
func (a agent) render(legacy bool) []byte {
	paths := []string{filepath.Join(a.home, ".local/bin"), "/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin"}
	if !legacy && !slices.Contains(paths, filepath.Dir(a.binary)) {
		paths = append([]string{filepath.Dir(a.binary)}, paths...)
	}
	if java := os.Getenv("JAVA_HOME"); java != "" {
		paths = append([]string{filepath.Join(java, "bin")}, paths...)
	}
	sdk := os.Getenv("ANDROID_HOME")
	if sdk == "" {
		sdk = os.Getenv("ANDROID_SDK_ROOT")
	}
	if sdk != "" {
		paths = append(paths, filepath.Join(sdk, "platform-tools"), filepath.Join(sdk, "emulator"))
	}
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>EnvironmentVariables</key>
	<dict>
`)
	escape := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	put := func(indent, key, value string) {
		if key != "" {
			fmt.Fprintf(&b, "%s<key>%s</key>\n", indent, key)
		}
		fmt.Fprintf(&b, "%s<string>%s</string>\n", indent, escape.Replace(value))
	}
	for _, k := range []string{"ANDROID_HOME", "ANDROID_SDK_ROOT", "GRADLE_USER_HOME", "HOME", "JAVA_HOME"} {
		if v := os.Getenv(k); v != "" && (k != "HOME" || !legacy) {
			put("\t\t", k, v)
		}
	}
	put("\t\t", "PATH", strings.Join(paths, ":"))
	b.WriteString("\t</dict>\n\t<key>KeepAlive</key>\n\t<dict>\n")
	if legacy {
		b.WriteString("\t\t<key>SuccessfulExit</key>\n\t\t<false/>\n")
	} else {
		// An invalid profile returns an error, not a crash. Retrying that
		// forever would leave a broken service after login.
		b.WriteString("\t\t<key>Crashed</key>\n\t\t<true/>\n")
	}
	b.WriteString("\t</dict>\n")
	put("\t", "Label", a.label)
	b.WriteString("\t<key>ProgramArguments</key>\n\t<array>\n")
	for _, arg := range a.args(a.binary, legacy) {
		put("\t\t", "", arg)
	}
	b.WriteString("\t</array>\n\t<key>RunAtLoad</key>\n\t<true/>\n")
	put("\t", "StandardErrorPath", filepath.Join(a.dir, "launchd.stderr.log"))
	b.WriteString("\t<key>ThrottleInterval</key>\n\t<integer>10</integer>\n")
	put("\t", "WorkingDirectory", a.dir)
	b.WriteString("</dict>\n</plist>\n")
	return []byte(b.String())
}

type ownership struct {
	Binary string
	SHA256 string
	legacy bool
}

var unmanaged = errors.New("unmanaged or edited LaunchAgent; refusing to change it")

func readPrivate(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > 1<<20 || info.Mode().Perm()&0022 != 0 ||
		info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
		return nil, unmanaged
	}
	return limitedFile(path)
}

func (a agent) owner() (ownership, error) {
	data, err := readPrivate(a.plist)
	record, e := readPrivate(a.marker)
	if os.IsNotExist(err) && os.IsNotExist(e) {
		return ownership{}, nil
	}
	if err != nil {
		return ownership{}, unmanaged
	}
	if os.IsNotExist(e) && a.label == "local.resource-broker" {
		a.binary = filepath.Join(a.home, ".local/bin/broker")
		if bytes.Equal(data, a.render(true)) {
			return ownership{Binary: a.binary, legacy: true}, nil
		}
	}
	var o ownership
	if e != nil || json.Unmarshal(record, &o) != nil || !filepath.IsAbs(o.Binary) || !safe(o.Binary) ||
		o.SHA256 != fmt.Sprintf("%x", sha256.Sum256(data)) {
		return ownership{}, unmanaged
	}
	return o, nil
}

func createPrivate(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Close())
}

func (a agent) install() (ownership, error) {
	for _, k := range []string{"JAVA_HOME", "ANDROID_HOME", "ANDROID_SDK_ROOT", "GRADLE_USER_HOME"} {
		if !safe(os.Getenv(k)) {
			return ownership{}, fmt.Errorf("invalid control character in %s", k)
		}
	}
	if err := os.MkdirAll(filepath.Dir(a.plist), 0700); err != nil {
		return ownership{}, err
	}
	data := a.render(false)
	o := ownership{Binary: a.binary, SHA256: fmt.Sprintf("%x", sha256.Sum256(data))}
	record, _ := json.Marshal(o)
	if err := createPrivate(a.marker, record); err != nil {
		return ownership{}, err
	}
	if err := createPrivate(a.plist, data); err != nil {
		if current, e := readPrivate(a.marker); e == nil && bytes.Equal(current, record) {
			_ = os.Remove(a.marker)
		}
		return ownership{}, err
	}
	return o, nil
}

type registration struct {
	loaded bool
	pid    int
}

// A matching label alone never authorizes a kickstart or bootout.
func (a agent) registration(o ownership) (registration, error) {
	out, err := a.ctl("print", a.domain+"/"+a.label)
	if err != nil || len(out) == 0 {
		return registration{}, err
	}
	if o.Binary == "" {
		return registration{}, unmanaged
	}
	lines := strings.Split(string(out), "\n")
	if lines[0] != a.domain+"/"+a.label+" = {" {
		return registration{}, unmanaged
	}
	var args []string
	var pid int
	var path, program string
	inArgs := false
	for _, line := range lines[1:] {
		if inArgs {
			if line == "\t}" {
				inArgs = false
			} else {
				args = append(args, strings.TrimPrefix(line, "\t\t"))
			}
			continue
		}
		switch {
		case strings.HasPrefix(line, "\tpath = "):
			path = strings.TrimPrefix(line, "\tpath = ")
		case strings.HasPrefix(line, "\tprogram = "):
			program = strings.TrimPrefix(line, "\tprogram = ")
		case strings.HasPrefix(line, "\tpid = "):
			pid, err = strconv.Atoi(strings.TrimPrefix(line, "\tpid = "))
			if err != nil || pid <= 0 {
				return registration{}, unmanaged
			}
		case line == "\targuments = {":
			inArgs = true
		}
	}
	if inArgs || path != a.plist || program != o.Binary || !slices.Equal(args, a.args(o.Binary, o.legacy)) {
		return registration{}, unmanaged
	}
	return registration{loaded: true, pid: pid}, nil
}
