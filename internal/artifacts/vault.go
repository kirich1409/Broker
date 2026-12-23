// Package artifacts stores immutable local bundles. Files are staged on the
// vault volume and become addressable only via a committed SQLite manifest.
package artifacts

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"resourcebroker/internal/disk"
	"resourcebroker/internal/job"
	"resourcebroker/internal/store"
)

var (
	ErrQuota   = errors.New("artifact_quota_exceeded")
	ErrMissing = errors.New("artifact_missing")
	ErrChanged = errors.New("artifact_changed")
	ErrSpace   = disk.ErrSpace
)

type Vault struct {
	dir             string
	db              *store.Store
	mu              sync.Mutex
	quota, reserved int64
	readers         map[string]int
}

var owned = regexp.MustCompile(`^job_[0-9a-f]{32}$`)

func Open(dir string, db *store.Store, quota int64) (*Vault, error) {
	v := &Vault{dir: filepath.Join(dir, "artifacts"), db: db, quota: quota, readers: map[string]int{}}
	if err := os.MkdirAll(v.dir, 0700); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(v.dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		id := strings.TrimPrefix(entry.Name(), ".staging-")
		if !owned.MatchString(id) || !entry.IsDir() {
			continue
		}
		j, err := db.Status(id)
		if errors.Is(err, job.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if len(j.Artifacts) == 0 || id != entry.Name() {
			if err = os.RemoveAll(filepath.Join(v.dir, entry.Name())); err != nil {
				return nil, err
			}
		}
	}
	return v, v.Collect()
}

func (v *Vault) Collect() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.collectLocked()
}

func (v *Vault) collectLocked() error {
	for _, logs := range []bool{false, true} {
		ids, err := v.db.Expired(logs)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if !owned.MatchString(id) || (!logs && v.readers[id] > 0) {
				continue
			}
			base := v.dir
			if logs {
				base = filepath.Join(filepath.Dir(v.dir), "jobs")
			}
			if err = os.RemoveAll(filepath.Join(base, id)); err != nil {
				return err
			}
			if err = v.db.Deleted(id, logs); err != nil {
				return err
			}
		}
	}
	return nil
}

// CheckQuota serializes profile replacement with quota reservations.
func (v *Vault) CheckQuota(limit int64, preview bool, save func() error) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.collectLocked(); err != nil {
		return err
	}
	used, err := v.db.ArtifactBytes()
	if err != nil {
		return err
	}
	if limit < used+v.reserved {
		return ErrQuota
	}
	if preview {
		return nil
	}
	if err := save(); err != nil {
		return err
	}
	v.quota = limit
	return nil
}

func (v *Vault) reserve(n int64) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.collectLocked(); err != nil {
		return err
	}
	used, err := v.db.ArtifactBytes()
	if err != nil {
		return err
	}
	if n > v.quota-used-v.reserved {
		return ErrQuota
	}
	if err := disk.Check(v.dir, n+v.reserved); err != nil {
		return err
	}
	v.reserved += n
	return nil
}

type Bundle struct {
	Files []job.Artifact
	size  int64
	vault *Vault
	path  string
}

// CheckPending rejects missing or expired staged files after a storage outage.
func (b *Bundle) CheckPending() error {
	for _, f := range b.Files {
		info, err := os.Lstat(filepath.Join(b.path, f.ID))
		if err != nil || f.ExpiresAt <= time.Now().UnixMilli() {
			return ErrMissing
		}
		if !info.Mode().IsRegular() || info.Size() != f.Size {
			return ErrChanged
		}
	}
	return nil
}

// Finish converts a staging reservation into a manifest under the same
// quota lock, preventing transient double billing by concurrent publishers.
func (v *Vault) Finish(id string, state job.State, o job.Outcome, b *Bundle, logs time.Duration) error {
	if b == nil || state != job.Succeeded {
		b.discard()
		return v.db.Finish(id, state, o, nil, logs)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.db.Finish(id, state, o, b.Files, logs); err != nil {
		// Keep the reservation until restart resolves an ambiguous commit.
		return err
	}
	v.reserved -= b.size
	b.vault = nil
	return nil
}
func (b *Bundle) discard() {
	if b == nil || b.vault == nil {
		return
	}
	os.RemoveAll(b.path)
	v := b.vault
	v.mu.Lock()
	v.reserved -= b.size
	v.mu.Unlock()
	b.vault = nil
}

type checkedReader struct {
	ctx context.Context
	src io.Reader
}

func (r checkedReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.src.Read(p)
}

func copyChecked(ctx context.Context, dst, src *os.File, n int64) (string, error) {
	hash := sha256.New()
	written, err := io.Copy(io.MultiWriter(dst, hash), checkedReader{ctx, io.LimitReader(src, n)})
	if err != nil {
		return "", err
	}
	if written != n {
		return "", ErrChanged
	}
	if err = dst.Sync(); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func (v *Vault) Stage(ctx context.Context, id string, r job.SubmitRequest, retention time.Duration) (*Bundle, error) {
	root, err := os.OpenRoot(r.CWD)
	if err != nil {
		return nil, ErrMissing
	}
	defer root.Close()
	b := &Bundle{path: filepath.Join(v.dir, ".staging-"+id)}
	var sources []*os.File
	var stats []os.FileInfo
	for _, name := range r.Artifacts {
		info, err := root.Stat(name)
		if err != nil || !info.Mode().IsRegular() {
			return nil, ErrMissing
		}
		src, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			return nil, ErrMissing
		}
		defer src.Close()
		actual, err := src.Stat()
		if err != nil || !os.SameFile(info, actual) || !actual.Mode().IsRegular() {
			return nil, ErrChanged
		}
		if actual.Size() > (1<<63-1)-b.size {
			return nil, ErrQuota
		}
		b.size += actual.Size()
		sources = append(sources, src)
		stats = append(stats, actual)
		b.Files = append(b.Files, job.Artifact{ID: job.ID("art"), JobID: id, Name: name, Size: actual.Size()})
	}
	if err = v.reserve(b.size); err != nil {
		return nil, err
	}
	b.vault = v
	ok := false
	defer func() {
		if !ok {
			b.discard()
		}
	}()
	if err = os.Mkdir(b.path, 0700); err != nil {
		return nil, err
	}
	for i, src := range sources {
		f := &b.Files[i]
		dst, err := os.OpenFile(filepath.Join(b.path, f.ID), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0400)
		if err != nil {
			return nil, err
		}
		f.SHA256, err = copyChecked(ctx, dst, src, f.Size)
		if e := dst.Close(); err == nil {
			err = e
		}
		if err != nil {
			return nil, err
		}
	}
	for i, src := range sources {
		now, err := src.Stat()
		if err != nil || now.Size() != stats[i].Size() || now.ModTime() != stats[i].ModTime() {
			return nil, ErrChanged
		}
	}
	final := filepath.Join(v.dir, id)
	if err = os.Rename(b.path, final); err != nil {
		return nil, err
	}
	b.path = final
	expires := time.Now().Add(retention).UnixMilli()
	for i := range b.Files {
		b.Files[i].ExpiresAt = expires
	}
	ok = true
	return b, nil
}

// Fetch copies to a new caller-selected path. Linking a verified temp file
// avoids exposing partial results or overwriting a pre-existing destination.
func (v *Vault) Fetch(ctx context.Context, id, dest string) (job.Artifact, error) {
	if id == "" || !filepath.IsAbs(dest) {
		return job.Artifact{}, job.ErrInvalid
	}
	v.mu.Lock()
	f, err := v.db.Artifact(id)
	if err == nil {
		v.readers[f.JobID]++
	}
	v.mu.Unlock()
	if err != nil {
		return f, err
	}
	defer func() {
		v.mu.Lock()
		v.readers[f.JobID]--
		if v.readers[f.JobID] == 0 {
			delete(v.readers, f.JobID)
		}
		v.mu.Unlock()
	}()
	src, err := os.Open(filepath.Join(v.dir, f.JobID, f.ID))
	if err != nil {
		return f, err
	}
	defer src.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".broker-*")
	if err != nil {
		return f, fmt.Errorf("%w: destination directory unavailable", job.ErrInvalid)
	}
	defer os.Remove(tmp.Name())
	digest, err := copyChecked(ctx, tmp, src, f.Size)
	if e := tmp.Close(); err == nil {
		err = e
	}
	if err != nil {
		return f, err
	}
	if digest != f.SHA256 {
		return f, ErrChanged
	}
	if err = os.Link(tmp.Name(), dest); err != nil {
		return f, fmt.Errorf("%w: destination exists or cannot be created", job.ErrInvalid)
	}
	return f, nil
}

func Reason(err error) string {
	for _, e := range []error{ErrQuota, ErrMissing, ErrChanged, ErrSpace} {
		if errors.Is(err, e) {
			return e.Error()
		}
	}
	return "artifact_publication_failed"
}
