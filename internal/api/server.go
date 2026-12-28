package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"resourcebroker/internal/config"
	"resourcebroker/internal/coordinator"
	"resourcebroker/internal/job"
	"resourcebroker/internal/leases"
	"resourcebroker/internal/providers"
	"resourcebroker/internal/store"
	"resourcebroker/internal/version"
)

func EnsurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	return CheckPrivateDir(dir)
}

func CheckPrivateDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
		return fmt.Errorf("state directory must be private (0700) and owned by current user: %s", dir)
	}
	return nil
}

// LockDir also lets the service CLI wait for all server cleanup before updates.
func LockDir(dir string) (*os.File, error) {
	if err := EnsurePrivateDir(dir); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "broker.lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("broker already running: %w", err)
	}
	return f, nil
}

func socket(dir string) string { return filepath.Join(dir, "broker.sock") }

func Serve(ctx context.Context, dir string) error {
	lock, err := LockDir(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	path := socket(dir)
	if len(path) >= 104 {
		return fmt.Errorf("socket path too long: use a shorter --state-dir")
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("not a socket: %s", path)
		}
		conn, dialErr := net.DialTimeout("unix", path, time.Second)
		if dialErr == nil {
			conn.Close()
			return errors.New("broker already running")
		}
		if !errors.Is(dialErr, syscall.ECONNREFUSED) {
			return dialErr
		}
		if err = os.Remove(path); err != nil {
			return err
		}
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(ctx)
	var active atomic.Pointer[coordinator.Coordinator]
	var startupErr error
	initialized := make(chan struct{})
	go func() {
		defer close(initialized)
		c, err := coordinator.Open(dir)
		if err != nil {
			startupErr = err
			cancel()
			return
		}
		active.Store(c)
	}()
	defer func() {
		cancel()
		<-initialized
		if c := active.Load(); c != nil {
			c.Close()
		}
	}()
	stop := context.AfterFunc(ctx, func() { listener.Close() })
	defer stop()
	var handlers sync.WaitGroup
	defer func() {
		cancel()
		<-initialized
		if c := active.Load(); c != nil {
			c.Stop()
		}
		handlers.Wait()
	}()
	slots := make(chan struct{}, 32)
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				<-initialized
				return startupErr
			}
			return err
		}
		select {
		case slots <- struct{}{}:
			handlers.Add(1)
			go func() {
				defer handlers.Done()
				defer func() { <-slots }()
				defer conn.Close()
				closeOnStop := context.AfterFunc(ctx, func() { conn.Close() })
				defer closeOnStop()
				handle(ctx, conn, &active, cancel)
			}()
		default:
			conn.Close()
		}
	}
}

func handle(ctx context.Context, conn net.Conn, active *atomic.Pointer[coordinator.Coordinator], shutdown context.CancelFunc) {
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 4096), maxRequest+1)
	enc := json.NewEncoder(conn)
	greeted := false
	for {
		conn.SetReadDeadline(time.Now().Add(30 * time.Second))
		if !scanner.Scan() {
			return
		}
		line := scanner.Bytes()
		reply := Reply{JSONRPC: "2.0"}
		var req Request
		switch {
		case !utf8.Valid(line) || !json.Valid(line):
			reply.Error = fault(-32700, "parse_error", "invalid JSON")
		case !decode(line, &req) || req.JSONRPC != "2.0" || req.Method == "" || len(req.ID) == 0 || !validID(req.ID):
			reply.Error = fault(-32600, "invalid_request", "invalid JSON-RPC envelope")
		default:
			reply.ID = req.ID
			if !greeted && req.Method != "v1.hello" {
				reply.Error = fault(-32600, "hello_required", "call v1.hello first")
			} else {
				reply.Result, reply.Error = dispatch(ctx, active.Load(), req)
				if req.Method == "v1.hello" && reply.Error == nil {
					greeted = true
				}
			}
		}
		conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if req.Method == "v1.shutdown" && reply.Error == nil {
			// Admission is already closed. Even a disconnected caller must
			// not leave a non-serving process behind.
			_ = enc.Encode(reply)
			shutdown()
			return
		}
		if enc.Encode(reply) != nil {
			return
		}
	}
}

func validID(id json.RawMessage) bool {
	return id[0] == '"' || id[0] == '-' || id[0] >= '0' && id[0] <= '9'
}

func dispatch(ctx context.Context, c *coordinator.Coordinator, r Request) (any, *RPCError) {
	if c == nil && r.Method != "v1.hello" {
		return nil, recovering()
	}
	var result any
	var err error
	switch r.Method {
	case "v1.hello":
		var h struct {
			Version int `json:"version,omitempty"`
		}
		if len(r.Params) > 0 && !decode(r.Params, &h) {
			return nil, failure(job.ErrInvalid)
		}
		if h.Version != 0 && h.Version != 1 {
			return nil, fault(-32010, "incompatible_version", "unsupported protocol version")
		}
		return hello(c != nil), nil
	case "v1.service-status", "v1.shutdown":
		if !decode(r.Params, &struct{}{}) {
			return nil, failure(job.ErrInvalid)
		}
		jobs, pending, e := c.Service(r.Method == "v1.shutdown")
		if e != nil {
			return nil, failure(e)
		}
		return ServiceStatus{PID: os.Getpid(), Version: version.Name, Commit: version.Commit,
			Schema: store.SchemaVersion, Jobs: jobs, Leases: pending}, nil
	case "v1.doctor":
		if !decode(r.Params, &struct{}{}) {
			return nil, failure(job.ErrInvalid)
		}
		current, health := c.Diagnose()
		return DoctorResult{PID: os.Getpid(), Version: version.Name, Commit: version.Commit,
			Schema: store.SchemaVersion, Current: current, Providers: health}, nil
	case "v1.overview", "v1.settings":
		if !decode(r.Params, &struct{}{}) {
			return nil, failure(job.ErrInvalid)
		}
		if r.Method == "v1.overview" {
			result, err = c.Overview(ctx)
		} else {
			result, err = c.Settings()
		}
	case "v1.apply":
		var p config.Patch
		if !decode(r.Params, &p) {
			return nil, failure(job.ErrInvalid)
		}
		result, err = c.Apply(p)
	case "v1.jobs", "v1.metrics":
		var p store.Filter
		if !decode(r.Params, &p) {
			return nil, failure(job.ErrInvalid)
		}
		if r.Method == "v1.jobs" {
			result, err = c.Jobs(ctx, p)
		} else {
			result, err = c.Metrics(ctx, p)
		}
	case "v1.leases":
		var p store.LeaseFilter
		if !decode(r.Params, &p) {
			return nil, failure(job.ErrInvalid)
		}
		result, err = c.LeaseHistory(ctx, p)
	case "v1.lease-events":
		var p store.TimelineFilter
		if !decode(r.Params, &p) {
			return nil, failure(job.ErrInvalid)
		}
		result, err = c.LeaseEvents(ctx, p)
	case "v1.watch":
		var p WatchParams
		if !decode(r.Params, &p) {
			return nil, failure(job.ErrInvalid)
		}
		result, err = c.Watch(ctx, p.After)
	case "v1.capabilities":
		if !decode(r.Params, &struct{}{}) {
			return nil, failure(job.ErrInvalid)
		}
		result, err = c.Capabilities()
	case "v1.vm":
		var p providers.VMRequest
		if !decode(r.Params, &p) {
			return nil, failure(job.ErrInvalid)
		}
		result, err = c.Leases.VM(p)
	case "v1.register-existing":
		var p RegisterParams
		if !decode(r.Params, &p) {
			return nil, failure(job.ErrInvalid)
		}
		result, err = c.Leases.Register(p.Provider, p.Address)
	case "v1.acquire":
		var p leases.Request
		if !decode(r.Params, &p) {
			return nil, failure(job.ErrInvalid)
		}
		result, err = c.Leases.Acquire(p)
	case "v1.confirm":
		var p AcquireID
		if !decode(r.Params, &p) || p.ID == "" {
			return nil, failure(job.ErrInvalid)
		}
		result, err = c.Leases.Confirm(p.ID)
	case "v1.access", "v1.release":
		var p TokenParams
		if !decode(r.Params, &p) {
			return nil, failure(job.ErrInvalid)
		}
		if r.Method == "v1.access" {
			result, err = c.Leases.Access(p.LeaseID)
		} else {
			result, err = c.Leases.Release(p.LeaseID)
		}
	case "v1.renew":
		var p RenewParams
		if !decode(r.Params, &p) {
			return nil, failure(job.ErrInvalid)
		}
		result, err = c.Leases.Renew(p.LeaseID, p.RequestID)
	case "v1.submit":
		var p job.SubmitRequest
		if !decode(r.Params, &p) {
			return nil, failure(job.ErrInvalid)
		}
		result, err = c.Submit(p)
	case "v1.status":
		var p StatusParams
		if !decode(r.Params, &p) {
			return nil, failure(job.ErrInvalid)
		}
		if (p.ID == "") == (p.AcquireID == "") {
			return nil, failure(job.ErrInvalid)
		}
		if p.AcquireID != "" {
			result, err = c.Leases.Status(p.AcquireID)
		} else {
			result, err = c.Status(p.ID)
		}
	case "v1.wait":
		var p WaitParams
		if !decode(r.Params, &p) || p.TimeoutMS < 1 || p.TimeoutMS > 8000 {
			return nil, failure(job.ErrInvalid)
		}
		if (p.ID == "") == (p.AcquireID == "") {
			return nil, failure(job.ErrInvalid)
		}
		d := time.Duration(p.TimeoutMS) * time.Millisecond
		if p.AcquireID != "" {
			result, err = c.WaitLease(ctx, p.AcquireID, d)
		} else {
			result, err = c.Wait(ctx, p.ID, d)
		}
	case "v1.cancel":
		var p StatusParams
		if !decode(r.Params, &p) {
			return nil, failure(job.ErrInvalid)
		}
		if (p.ID == "") == (p.AcquireID == "") {
			return nil, failure(job.ErrInvalid)
		}
		if p.AcquireID != "" {
			result, err = c.Leases.Cancel(p.AcquireID)
		} else {
			result, err = c.Cancel(p.ID)
		}
	case "v1.artifact":
		var p ArtifactParams
		if !decode(r.Params, &p) {
			return nil, failure(job.ErrInvalid)
		}
		result, err = c.Fetch(ctx, p.ID, p.Destination)
	case "v1.logs":
		var p LogParams
		if !decode(r.Params, &p) {
			return nil, failure(job.ErrInvalid)
		}
		result, err = c.Logs(p.ID, p.Stream, p.Offset, p.Limit)
	default:
		return nil, fault(-32601, "method_not_found", "unsupported method")
	}
	if err != nil {
		return nil, failure(err)
	}
	return result, nil
}
