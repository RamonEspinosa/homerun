package release

import (
	"os"
	"syscall"
)

// reserved reports whether the file already has all the disk space it needs.
func reserved(f *os.File, size int64) bool {
	i, err := f.Stat()
	if err != nil {
		return false
	}
	st, ok := i.Sys().(*syscall.Stat_t)
	return ok && int64(st.Blocks)*512 >= size
}
