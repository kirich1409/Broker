package service

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"resourcebroker/internal/api"
	"resourcebroker/internal/config"
	"resourcebroker/internal/store"
)

type Status struct {
	api.ServiceStatus
	Running   bool   `json:"running"`
	Enabled   bool   `json:"enabled"`
	Loaded    bool   `json:"loaded"`
	Label     string `json:"label"`
	Supported int    `json:"supported-schema"`
}

func binaryPath() (string, error) {
	// os.Executable may resolve an opt or current symlink to one version.
	bin, err := exec.LookPath(os.Args[0])
	if err != nil {
		return "", err
	}
	return filepath.Abs(bin)
}

func Run(home, dir, action string) (Status, error) {
	bin, err := binaryPath()
	if err != nil {
		return Status{}, err
	}
	if !filepath.IsAbs(home) || !safe(home+bin+dir) {
		return Status{}, errors.New("expected absolute single-line service paths")
	}
	return newAgent(home, dir, bin).run(action)
}

func probe(dir string) (*api.Client, api.ServiceStatus, error) {
	var s api.ServiceStatus
	info, err := os.Lstat(filepath.Join(dir, "broker.sock"))
	if os.IsNotExist(err) {
		return nil, s, nil
	}
	if err != nil || info.Mode()&os.ModeSocket == 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
		return nil, s, errors.New("expected a local socket owned by the current user")
	}
	c, err := api.Connect(dir)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
		return nil, s, nil
	}
	if err != nil {
		return nil, s, err
	}
	if err := c.Call("v1.service-status", struct{}{}, &s); err != nil {
		c.Close()
		var rpc *api.RPCError
		if errors.As(err, &rpc) && rpc.Code == -32601 {
			return nil, s, errors.New("running broker does not support service management; check jobs and leases before stopping the old version manually")
		}
		return nil, s, err
	}
	if s.PID <= 0 || s.Schema < 1 {
		c.Close()
		return nil, s, errors.New("invalid broker service status")
	}
	return c, s, nil
}

func recovering(err error) bool {
	var rpc *api.RPCError
	return errors.As(err, &rpc) && rpc.Data.Reason == "recovering"
}

const startupLimit = 2 * time.Minute

func lockService(dir string) (*os.File, error) {
	lock, err := os.OpenFile(filepath.Join(dir, "service.lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, fmt.Errorf("another service operation in progress: %w", err)
	}
	return lock, nil
}

func (a agent) run(action string) (Status, error) {
	s := Status{Label: a.label, Supported: store.SchemaVersion}
	switch action {
	case "status", "start", "stop", "enable", "disable":
	default:
		return s, errors.New("usage: broker service start|status|stop|enable|disable [--state-dir DIR]")
	}
	if _, err := os.Lstat(a.dir); os.IsNotExist(err) && action == "status" {
		_, err = a.owner()
		return s, err
	}
	if err := api.EnsurePrivateDir(a.dir); err != nil {
		return s, err
	}
	if action != "status" {
		// Serialize changes even across the gap between a clean exit and
		// bootout. Do not retry a stale command against a new incarnation.
		lock, err := lockService(a.dir)
		if err != nil {
			return s, err
		}
		defer lock.Close()
	}
	o, err := a.owner()
	if err != nil {
		return s, err
	}
	s.Enabled = o.Binary != ""
	var reg registration
	if s.Enabled || action == "enable" {
		reg, err = a.registration(o)
		if err != nil {
			return s, err
		}
		s.Loaded = reg.loaded
	}
	client, live, err := probe(a.dir)
	if action == "start" || action == "enable" {
		for until := time.Now().Add(startupLimit); recovering(err) && time.Now().Before(until); {
			client, live, err = probe(a.dir)
		}
	}
	if err != nil {
		return s, err
	}
	if client != nil {
		defer client.Close()
		s.ServiceStatus, s.Running = live, true
		if action == "status" {
			return s, nil
		}
	}
	switch action {
	case "start", "enable":
		if s.Enabled && o.Binary != a.binary {
			return s, errors.New("LaunchAgent uses a different binary path; disable it before changing paths")
		}
		if s.Running {
			if (action == "enable" || s.Enabled) && live.PID != reg.pid {
				return s, errors.New("manual coordinator running; use service stop before enabling autostart")
			}
			return s, nil
		}
		return a.start(s, action == "enable", o, reg)
	case "disable":
		if s.Running && live.PID != reg.pid {
			return s, errors.New("manual coordinator running; use service stop")
		}
	}
	if client != nil {
		// Keep the same connection. Never send a signal or reconnect to
		// another server on loss of the acknowledgement.
		if err := client.Call("v1.shutdown", struct{}{}, &live); err != nil {
			return s, err
		}
	}
	return a.stopped(s, action, o)
}

func (a agent) stopped(s Status, action string, o ownership) (Status, error) {
	until := time.Now().Add(10 * time.Second)
	for {
		lock, err := api.LockDir(a.dir)
		if err == nil {
			defer lock.Close()
			break
		}
		if !s.Running || !errors.Is(err, syscall.EWOULDBLOCK) || time.Now().After(until) {
			return s, err
		}
		time.Sleep(50 * time.Millisecond)
	}
	s.ServiceStatus, s.Running = api.ServiceStatus{}, false
	var err error
	s.Schema, s.Jobs, s.Leases, err = store.StoppedStatus(a.dir)
	if err != nil || action == "status" {
		return s, err
	}
	if s.Jobs+s.Leases > 0 {
		return s, errors.New("unfinished work after interrupted shutdown; start the broker for recovery first")
	}
	if !s.Enabled {
		return s, nil
	}
	// The coordinator releases broker.lock just before exit. Wait until
	// launchd has also observed the exit before permitting another start.
	for {
		if now, err := a.owner(); err != nil || now != o {
			return s, unmanaged
		}
		reg, err := a.registration(o)
		if err != nil {
			return s, err
		}
		s.Loaded = reg.loaded
		if reg.pid == 0 {
			break
		}
		if time.Now().After(until) {
			return s, errors.New("LaunchAgent still running; refusing to unload")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if action == "stop" {
		return s, nil
	}
	if s.Loaded {
		if _, err := a.ctl("bootout", a.domain, a.plist); err != nil {
			return s, err
		}
		if current, err := a.registration(o); err != nil || current.loaded {
			return s, errors.New("could not confirm LaunchAgent removal")
		}
		s.Loaded = false
	}
	if err := a.remove(o); err != nil {
		return s, err
	}
	s.Enabled = false
	return s, nil
}

func (a agent) remove(o ownership) error {
	if now, err := a.owner(); err != nil || now != o {
		return unmanaged
	}
	if err := os.Remove(a.plist); err != nil {
		return err
	}
	if !o.legacy {
		return os.Remove(a.marker)
	}
	return nil
}

// launchd opens StandardErrorPath itself. Before giving it a path, check
// the same destination constraints as for a manually started coordinator.
func openLog(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 ||
		info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) || info.Mode().Perm()&0022 != 0 {
		f.Close()
		return nil, errors.New("expected an owned, regular service log without links")
	}
	return f, nil
}

func (a agent) start(s Status, enable bool, o ownership, reg registration) (Status, error) {
	creating := enable && !s.Enabled
	if reg.pid == 0 {
		lock, err := api.LockDir(a.dir)
		if err != nil {
			return s, err
		}
		if len(filepath.Join(a.dir, "broker.sock")) >= 104 {
			err = errors.New("socket path too long: use a shorter --state-dir")
		} else if err = config.Load(a.dir); err == nil {
			_, _, _, err = store.StoppedStatus(a.dir)
		}
		if err == nil && (enable || s.Enabled) {
			var log *os.File
			if log, err = openLog(filepath.Join(a.dir, "launchd.stderr.log")); err == nil {
				err = log.Close()
			}
		}
		if err == nil && creating {
			o, err = a.install()
			s.Enabled = err == nil
		}
		lock.Close()
		if err != nil {
			return s, err
		}
	}
	pid := reg.pid
	var exited chan struct{}
	if s.Enabled {
		if now, err := a.owner(); err != nil || now != o {
			return s, unmanaged
		}
		if current, err := a.registration(o); err != nil || current != reg {
			return s, unmanaged
		}
		if !reg.loaded {
			_, err := a.ctl("bootstrap", a.domain, a.plist)
			if err != nil {
				if creating {
					current, e := a.registration(o)
					if e != nil || current.loaded || a.remove(o) != nil {
						return s, fmt.Errorf("%w; autostart may remain enabled, check service status", err)
					}
					s.Enabled = false
				}
				return s, err
			}
		} else if pid == 0 {
			if _, err := a.ctl("kickstart", a.domain+"/"+a.label); err != nil {
				return s, err
			}
		}
		s.Loaded = true
	} else {
		log, err := openLog(filepath.Join(a.dir, "service.stderr.log"))
		if err != nil {
			return s, err
		}
		defer log.Close()
		cmd := exec.Command(a.binary, "serve", "--state-dir", a.dir)
		cmd.Dir, cmd.Stderr, cmd.SysProcAttr = a.dir, log, &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			return s, err
		}
		pid = cmd.Process.Pid
		exited = make(chan struct{})
		go func() { _ = cmd.Wait(); close(exited) }()
	}
	until := time.Now().Add(startupLimit)
	for time.Now().Before(until) {
		select {
		case <-exited:
			return s, errors.New("coordinator exited during startup; check service.stderr.log")
		case <-time.After(100 * time.Millisecond):
		}
		c, live, err := probe(a.dir)
		if recovering(err) {
			continue
		}
		if err != nil {
			return s, err
		}
		if c == nil {
			if s.Enabled && time.Until(until) < startupLimit-5*time.Second {
				current, err := a.registration(o)
				if err != nil {
					return s, err
				}
				if current.pid == 0 {
					return s, errors.New("LaunchAgent failed to start; check launchd.stderr.log")
				}
			}
			continue
		}
		c.Close()
		if s.Enabled {
			current, err := a.registration(o)
			if err != nil {
				return s, err
			}
			pid = current.pid
		}
		if live.PID != pid {
			return s, errors.New("coordinator is not the expected service")
		}
		s.Running, s.ServiceStatus = true, live
		return s, nil
	}
	return s, errors.New("coordinator did not become ready; check the profile's service.stderr.log or launchd.stderr.log")
}
