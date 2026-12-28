package service

/*
#include <errno.h>
#include <sys/acl.h>

// On Darwin a descriptor without an extended ACL can return ENOENT.
// Some filesystems return a valid ACL with no first entry instead.
static int plain_acl(int fd) {
	acl_t acl = acl_get_fd_np(fd, ACL_TYPE_EXTENDED);
	if (acl == NULL) return errno == ENOENT;
	acl_entry_t first;
	int empty = acl_get_entry(acl, ACL_FIRST_ENTRY, &first) == -1 && errno == EINVAL;
	acl_free(acl);
	return empty;
}
*/
import "C"

import (
	"bytes"
	"errors"

	"golang.org/x/sys/unix"
)

var setupMetadata = errors.New("особые атрибуты, группа или ACL не позволяют безопасно заменить файл, настройте вручную")

// Atomic replacement creates a new inode. Reject metadata the byte backup
// cannot restore, except the provenance stamp managed by macOS itself.
func plainSetupFile(parent, file int) bool {
	var st, dir unix.Stat_t
	if unix.Fstat(file, &st) != nil || unix.Fstat(parent, &dir) != nil || st.Gid != dir.Gid || st.Flags != 0 ||
		C.plain_acl(C.int(file)) == 0 {
		return false
	}
	var attrs [1024]byte
	n, err := unix.Flistxattr(file, attrs[:])
	return err == nil && (n == 0 || bytes.Equal(attrs[:n], []byte("com.apple.provenance\x00")))
}
