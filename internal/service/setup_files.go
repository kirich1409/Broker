package service

import (
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

const setupLimit = 1 << 20

var (
	unsafeSetup = errors.New("небезопасный путь, владелец, права, ссылка или размер файла")
	staleSetup  = errors.New("план устарел или файл изменён, повторите просмотр")
)

func fingerprint(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }

// Resolve only the standard macOS aliases. Client directories must not
// redirect writes to other files, even in a repository controlled by others.
func physicalPath(path string) string {
	for _, prefix := range []string{"/tmp", "/var"} {
		if path == prefix || strings.HasPrefix(path, prefix+"/") {
			return "/private" + path
		}
	}
	return path
}

// All file operations use the checked parent descriptor. Don't use MkdirAll,
// which can follow links introduced by the project.
func setupDirectory(path string, create bool) (int, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || !safe(path) || path == "/" {
		return -1, unsafeSetup
	}
	const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW
	fd, err := unix.Open("/", flags, 0)
	if err != nil {
		return -1, err
	}
	parts := strings.Split(physicalPath(path)[1:], "/")
	for i, part := range parts {
		child, err := unix.Openat(fd, part, flags, 0)
		if create && err == unix.ENOENT {
			if err = unix.Mkdirat(fd, part, 0700); err == nil || err == unix.EEXIST {
				child, err = unix.Openat(fd, part, flags, 0)
			}
		}
		unix.Close(fd)
		if err != nil {
			return -1, err
		}
		fd = child
		var st unix.Stat_t
		if unix.Fstat(fd, &st) != nil ||
			(st.Uid != uint32(os.Getuid()) && (st.Uid != 0 || i == len(parts)-1)) ||
			(st.Mode&0022 != 0 && !(st.Uid == 0 && st.Mode&unix.S_ISVTX != 0)) {
			unix.Close(fd)
			return -1, unsafeSetup
		}
	}
	return fd, nil
}

type setupImage struct {
	Data string
	Mode uint32 // zero denotes absence, distinct from an empty file
}

func readSetupAt(fd int, name string) (setupImage, error) {
	file, err := unix.Openat(fd, name, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err == unix.ENOENT {
		return setupImage{}, nil
	}
	if err != nil {
		return setupImage{}, err
	}
	f := os.NewFile(uintptr(file), name)
	defer f.Close()
	var st unix.Stat_t
	if unix.Fstat(file, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG ||
		st.Uid != uint32(os.Getuid()) || st.Nlink != 1 || st.Mode&07022 != 0 || st.Mode&0400 == 0 {
		return setupImage{}, unsafeSetup
	}
	if !plainSetupFile(fd, file) {
		return setupImage{}, setupMetadata
	}
	b, err := io.ReadAll(io.LimitReader(f, setupLimit+1))
	if err != nil || len(b) > setupLimit || !utf8.Valid(b) {
		return setupImage{}, unsafeSetup
	}
	return setupImage{string(b), uint32(st.Mode & 0777)}, nil
}

func readSetup(path string) (setupImage, error) {
	fd, err := setupDirectory(filepath.Dir(path), false)
	if err == unix.ENOENT {
		return setupImage{}, nil
	}
	if err != nil {
		return setupImage{}, unsafeSetup
	}
	defer unix.Close(fd)
	file, err := readSetupAt(fd, filepath.Base(path))
	if err == setupMetadata {
		return setupImage{}, err
	}
	if err != nil {
		return setupImage{}, unsafeSetup
	}
	return file, nil
}

type setupEdit struct {
	Path     string
	Old, New setupImage
}

func (edit setupEdit) commit() error {
	fd, err := setupDirectory(filepath.Dir(edit.Path), edit.New.Mode != 0)
	if err != nil {
		return unsafeSetup
	}
	defer unix.Close(fd)
	name := filepath.Base(edit.Path)
	if current, err := readSetupAt(fd, name); err != nil || current != edit.Old {
		return staleSetup
	}
	tmp := ".broker-" + rand.Text()
	if edit.New.Mode != 0 {
		file, err := unix.Openat(fd, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0600)
		if err != nil {
			return unsafeSetup
		}
		f := os.NewFile(uintptr(file), tmp)
		if !plainSetupFile(fd, file) {
			f.Close()
			unix.Unlinkat(fd, tmp, 0)
			return setupMetadata
		}
		_, err = f.WriteString(edit.New.Data)
		if err == nil {
			err = f.Chmod(os.FileMode(edit.New.Mode))
		}
		if err == nil {
			err = f.Sync()
		}
		if errors.Join(err, f.Close()) != nil {
			unix.Unlinkat(fd, tmp, 0)
			return unsafeSetup
		}
	}
	// Swap keeps the displaced bytes available for verification even if
	// another writer won a race after the read. Creation never replaces.
	switch {
	case edit.Old.Mode == 0:
		err = unix.RenameatxNp(fd, tmp, fd, name, unix.RENAME_EXCL)
	case edit.New.Mode == 0:
		err = unix.RenameatxNp(fd, name, fd, tmp, unix.RENAME_EXCL)
	default:
		err = unix.RenameatxNp(fd, tmp, fd, name, unix.RENAME_SWAP)
	}
	if err != nil {
		if edit.New.Mode != 0 {
			unix.Unlinkat(fd, tmp, 0)
		}
		return staleSetup
	}
	if edit.Old.Mode != 0 {
		if was, err := readSetupAt(fd, tmp); err != nil || was != edit.Old {
			flag := uint32(unix.RENAME_SWAP)
			if edit.New.Mode == 0 {
				flag = unix.RENAME_EXCL
			}
			if unix.RenameatxNp(fd, tmp, fd, name, flag) != nil {
				return errors.New("конфликт замены, сохраните файлы .broker-* и проверьте каталог вручную")
			}
			if edit.New.Mode != 0 {
				unix.Unlinkat(fd, tmp, 0)
			}
			return staleSetup
		}
		unix.Unlinkat(fd, tmp, 0)
	}
	return nil
}

func commitSetup(edits []setupEdit) error {
	for i, edit := range edits {
		if err := edit.commit(); err != nil {
			for j := i - 1; j >= 0; j-- {
				e := edits[j]
				if (setupEdit{e.Path, e.New, e.Old}).commit() != nil {
					return errors.New("откат прерван из-за конфликта, сохраните приватные копии и проверьте файлы вручную")
				}
			}
			return err
		}
	}
	return nil
}
