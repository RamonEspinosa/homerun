//go:build !linux

package disk

import "os"

func Reserve(*os.File, int64) {}
