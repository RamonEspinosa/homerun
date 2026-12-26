package image

import (
	"os"
	"syscall"
)

func changed(st *syscall.Stat_t) int64 { return st.Ctim.Nano() }

// clone shares the blocks of a file on file systems such as Btrfs and XFS.
func clone(to, from *os.File) error {
	const ficlone = 0x40049409
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, to.Fd(), ficlone, from.Fd()); e != 0 {
		return e
	}
	return nil
}
