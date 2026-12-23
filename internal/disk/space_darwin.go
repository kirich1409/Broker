// Package disk protects a soft margin for the SQLite journal and cleanup.
// External commands and other applications can still fill the volume.
package disk

import (
	"errors"
	"syscall"
)

const Reserve int64 = 16 << 20

var ErrSpace = errors.New("disk_reserve")

func Check(path string, needed int64) error {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return err
	}
	if int64(st.Bavail)*int64(st.Bsize)-Reserve < needed {
		return ErrSpace
	}
	return nil
}
