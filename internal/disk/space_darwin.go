// Package disk protects a soft margin for the SQLite journal and cleanup.
// External commands and other applications can still fill the volume.
package disk

import (
	"errors"
	"syscall"
)

const Reserve int64 = 16 << 20

var ErrSpace = errors.New("disk_reserve")

func measure(path string) (free, total int64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), int64(st.Blocks) * int64(st.Bsize), nil
}

func Check(path string, needed int64) error {
	n, _, err := measure(path)
	if err != nil {
		return err
	}
	if n-Reserve < needed {
		return ErrSpace
	}
	return nil
}

type QueueReserveError struct{ Available int64 }

func (e *QueueReserveError) Error() string { return ErrSpace.Error() }
func (e *QueueReserveError) Unwrap() error { return ErrSpace }

// CheckQueue is independent of the launch threshold. Only this failure
// precedes the durable intent and requires retrying the original key.
func CheckQueue(path string) error {
	n, _, err := measure(path)
	if err != nil {
		return err
	}
	if n < Reserve {
		return &QueueReserveError{Available: n}
	}
	return nil
}
