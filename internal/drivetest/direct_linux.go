package drivetest

import "syscall"

func init() { direct = syscall.O_DIRECT }
