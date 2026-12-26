package image

import (
	"errors"
	"os"
	"syscall"
)

func changed(st *syscall.Stat_t) int64 { return st.Ctimespec.Nano() }

func clone(_, _ *os.File) error { return errors.ErrUnsupported }
