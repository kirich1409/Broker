package job

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"
)

type SubmitRequest struct {
	RequestID   string            `json:"request-id"`
	TaskID      string            `json:"task-id,omitempty"`
	Workload    string            `json:"workload"`
	Root        string            `json:"root"`
	CWD         string            `json:"cwd"`
	Argv        []string          `json:"argv"`
	Env         map[string]string `json:"env,omitempty"`
	Timeout     string            `json:"timeout,omitempty"`
	Artifacts   []string          `json:"artifacts,omitempty"`
	LeaseID     string            `json:"lease-id,omitempty"`
	Temperature string            `json:"temperature,omitempty"`
}

func validID(s string) bool {
	return utf8.RuneCountInString(s) <= 128 && !strings.ContainsAny(s, "\x00\r\n")
}

func (r *SubmitRequest) Normalize() ([]byte, error) {
	if r.RequestID == "" || !validID(r.RequestID) || !validID(r.TaskID) {
		return nil, fmt.Errorf("%w: request-id or task-id", ErrInvalid)
	}
	if r.Workload != "build" && r.Root == "" && filepath.IsAbs(r.CWD) {
		r.Root = r.CWD
	}
	if r.Workload == "" || !filepath.IsAbs(r.Root) || r.CWD == "" || len(r.Argv) == 0 || r.Argv[0] == "" {
		return nil, fmt.Errorf("%w: expected workload, absolute root, cwd and argv", ErrInvalid)
	}
	if r.Temperature != "" && r.Temperature != "hot" && r.Temperature != "cold" {
		return nil, ErrInvalid
	}
	if len(r.Artifacts) > 64 || len(r.Argv) > 4096 || len(r.Env) > 512 || len(filepath.Base(r.Argv[0])) > 255 {
		return nil, ErrInvalid
	}
	names := map[string]bool{}
	for i, name := range r.Artifacts {
		name = filepath.Clean(name)
		if !filepath.IsLocal(name) || name == "." || len(name) > 1024 || names[name] || strings.ContainsRune(name, 0) {
			return nil, fmt.Errorf("%w: expected distinct artifact paths inside cwd", ErrInvalid)
		}
		names[name] = true
		r.Artifacts[i] = name
	}
	for _, v := range r.Argv {
		if strings.ContainsRune(v, 0) {
			return nil, ErrInvalid
		}
	}
	for k, v := range r.Env {
		if k == "" || strings.ContainsAny(k, "=\x00") || strings.ContainsRune(v, 0) {
			return nil, ErrInvalid
		}
	}
	r.Root = filepath.Clean(r.Root)
	r.CWD = filepath.Clean(r.CWD)
	if !filepath.IsAbs(r.CWD) {
		r.CWD = filepath.Join(r.Root, r.CWD)
	}
	canonical := *r
	canonical.RequestID = ""
	data, err := json.Marshal(canonical)
	if err != nil {
		return nil, err
	}
	hash := sha256.Sum256(append([]byte("v1:"), data...))
	return hash[:], nil
}

// Directory IDs survive different symlink spellings, case and path aliases.
// File contents stay live; a directory replacement invalidates the request.
type Workspace struct{ Root, CWD string }

func (r SubmitRequest) Resolve() (SubmitRequest, Workspace, error) {
	var ids Workspace
	for _, pair := range []struct{ path, key *string }{{&r.Root, &ids.Root}, {&r.CWD, &ids.CWD}} {
		real, err := filepath.EvalSymlinks(*pair.path)
		if err != nil {
			return r, ids, fmt.Errorf("%w: cannot resolve directory", ErrInvalid)
		}
		info, err := os.Stat(real)
		if err != nil || !info.IsDir() {
			return r, ids, fmt.Errorf("%w: expected directory", ErrInvalid)
		}
		stat := info.Sys().(*syscall.Stat_t)
		*pair.key = fmt.Sprintf("%d:%d", stat.Dev, stat.Ino)
		*pair.path = real
	}
	return r, ids, nil
}

// Footprint is a conservative budget for the command data held while queued.
func (r SubmitRequest) Footprint() int {
	n := 512 + len(r.RequestID) + len(r.TaskID) + len(r.Root) + len(r.CWD) + len(r.Workload) + len(r.LeaseID) + len(r.Timeout)
	for _, arg := range r.Argv {
		n += len(arg) + 32
	}
	for _, a := range r.Artifacts {
		n += len(a) + 32
	}
	for k, v := range r.Env {
		n += len(k) + len(v) + 96
	}
	return n
}
