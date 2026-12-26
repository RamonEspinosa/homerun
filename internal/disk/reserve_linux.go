package disk

import (
	"os"
	"syscall"
)

// Reserve sets aside the space that a file will need, without changing its size,
// so that a job which starts meanwhile does not count on it. Where the file
// system cannot do that, it does nothing.
func Reserve(f *os.File, size int64) {
	const keepSize = 1
	_ = syscall.Fallocate(int(f.Fd()), keepSize, 0, size)
}
