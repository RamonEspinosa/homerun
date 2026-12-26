// Package disk keeps this program from filling the machine's disk.
package disk

import (
	"fmt"
	"os"
	"syscall"
)

// KeepMB always stays free: what else runs on this machine needs it.
const KeepMB = 3 << 10

// FreeMB is the space this user may still use in a folder's file system.
func FreeMB(dir string) (int, error) {
	var s syscall.Statfs_t
	if err := syscall.Statfs(dir, &s); err != nil {
		return 0, fmt.Errorf("cannot see how much disk is free: %w", err)
	}
	return int(s.Bavail * uint64(s.Bsize) >> 20), nil
}

// Room returns an error that says how much to free up if what (such as "a job")
// cannot have need MB while keep MB stay free. It also returns the free space.
func Room(dir, what string, need, keep int) (int, error) {
	free, err := FreeMB(dir)
	if err == nil && free < need+keep {
		err = fmt.Errorf("not enough disk space: %s needs %d MB, and %d MB must stay free, but only %d MB are free. Free up at least %d MB",
			what, need, keep, free, need+keep-free)
	}
	return free, err
}

// Allocated is how much space a file takes, which can differ from its size.
func Allocated(i os.FileInfo) int64 {
	if s, ok := i.Sys().(*syscall.Stat_t); ok {
		return s.Blocks * 512
	}
	return i.Size()
}

// TotalMB is the size of a folder's file system.
func TotalMB(dir string) (int, error) {
	var s syscall.Statfs_t
	if err := syscall.Statfs(dir, &s); err != nil {
		return 0, fmt.Errorf("cannot see how large the disk is: %w", err)
	}
	return int(s.Blocks * uint64(s.Bsize) >> 20), nil
}
