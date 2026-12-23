package executor

import (
	"errors"
	"io"
	"os"
	"path/filepath"

	"resourcebroker/internal/disk"
	"resourcebroker/internal/job"
)

const MaxLogChunk = 65536
const logLimit = 8 << 20

type logWriter struct {
	f         *os.File
	written   int
	nextCheck int
	truncated bool
	err       error
}

// Keep draining the child even when the file is full or the disk fails.
func (w *logWriter) Write(p []byte) (int, error) {
	size := len(p)
	if w.err != nil {
		return size, nil
	}
	if size > logLimit-w.written {
		w.truncated = true
		p = p[:logLimit-w.written]
	}
	if len(p) > 0 {
		if w.written >= w.nextCheck {
			if err := disk.Check(w.f.Name(), int64(len(p))); err != nil {
				w.err = err
				w.truncated = true
				return size, nil
			}
			w.nextCheck = w.written + (512 << 10)
		}
		n, err := w.f.Write(p)
		w.written += n
		w.err = err
	}
	return size, nil
}

func Read(dir string, j job.Job, stream string, offset int64, limit int) (job.LogChunk, error) {
	var c job.LogChunk
	if stream != "stdout" && stream != "stderr" || limit < 1 || limit > MaxLogChunk || offset < 0 || offset > logLimit {
		return c, job.ErrInvalid
	}
	c.Data = []byte{}
	c.Next = offset
	c.Truncated = j.StdoutTruncated
	if stream == "stderr" {
		c.Truncated = j.StderrTruncated
	}
	f, err := os.Open(filepath.Join(dir, "jobs", j.ID, stream))
	if errors.Is(err, os.ErrNotExist) && j.Finished != nil && j.LogExpiresAt == nil {
		return c, job.ErrNotFound
	}
	if errors.Is(err, os.ErrNotExist) && (j.Started == nil || j.State == job.Interrupted) {
		c.EOF = j.Finished != nil
		return c, nil
	}
	if err != nil {
		return c, err
	}
	defer f.Close()
	// Most polls on long builds have no new output. Only allocate the bytes
	// already written, including when a client polls both streams.
	info, err := f.Stat()
	if err != nil {
		return c, err
	}
	if offset >= info.Size() {
		c.EOF = j.Finished != nil
		return c, nil
	}
	buf := make([]byte, min(int64(limit), info.Size()-offset))
	n, err := f.ReadAt(buf, offset)
	if err != nil && err != io.EOF {
		return c, err
	}
	c.Data = buf[:n]
	c.Next += int64(n)
	c.EOF = c.Next >= info.Size() && j.Finished != nil
	return c, nil
}
