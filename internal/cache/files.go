//go:build linux

package cache

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// cloneFile makes a copy that shares its blocks with the original (a reflink).
// It fails where the file system cannot do that, as on ext4.
func cloneFile(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	const ficlone = 0x40049409
	_, _, no := syscall.Syscall(syscall.SYS_IOCTL, out.Fd(), ficlone, in.Fd())
	err = out.Close()
	if no != 0 {
		err = no
	}
	if err != nil {
		_ = os.Remove(to)
	}
	return err
}

// blank creates an empty disk. It takes no space until it is written to.
func blank(path string, size int64) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return errors.Join(f.Truncate(size), f.Close())
}

// facts are what matters about a disk file.
type facts struct {
	size, used int64
	ino        uint64
	// written is when the content last changed. Links and modes do not count.
	written int64
	// links above 1 mean that a VM's folder still holds the disk as its base.
	links uint64
}

func look(path string) (facts, error) {
	var s syscall.Stat_t
	if err := syscall.Lstat(path, &s); err != nil {
		return facts{}, &fs.PathError{Op: "lstat", Path: path, Err: err}
	}
	if s.Mode&syscall.S_IFMT != syscall.S_IFREG {
		return facts{}, &fs.PathError{Op: "open", Path: path, Err: errors.New("not a regular file")}
	}
	return facts{size: s.Size, used: s.Blocks * 512, ino: s.Ino, written: s.Mtim.Nano(), links: uint64(s.Nlink)}, nil
}

func exists(path string) bool { _, err := look(path); return err == nil }

func remove(paths ...string) error {
	var errs []error
	for _, p := range paths {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// flush makes a file's content survive a power cut.
func flush(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// move renames a file so that the new name survives a power cut.
func move(from, to string) error {
	if err := os.Rename(from, to); err != nil {
		return err
	}
	return flush(filepath.Dir(to))
}
