//go:build linux

package firecracker

import (
	"os"
	"runtime"
	"strings"
	"syscall"
	"unsafe"
)

// How Firecracker works on a disk. With syncEngine its one device thread waits for
// each read and write, so a slow disk also stops the VM's network. asyncEngine leaves the
// waiting to the kernel, through io_uring. Firecracker 1.19 calls it a developer
// preview.
const (
	syncEngine  = "Sync"
	asyncEngine = "Async"
)

const uringSetting = "/proc/sys/kernel/io_uring_disabled"

// diskEngine chooses how VMs work on their disks. Firecracker does not start with
// asyncEngine if it cannot use io_uring, so such a machine keeps syncEngine.
func diskEngine() string { return chooseEngine(uringSetting, uringWorks) }

func chooseEngine(setting string, works func() bool) string {
	// Kernels before 6.6 lack the setting. 1 allows io_uring only to root and one
	// group. That may include us, but never the VM's own user, so only 0 will do.
	raw, err := os.ReadFile(setting)
	if err == nil && strings.TrimSpace(string(raw)) != "0" || err != nil && !os.IsNotExist(err) || !works() {
		return syncEngine
	}
	return asyncEngine
}

// uringWorks asks the kernel for an io_uring and gives it back. Firecracker needs
// Linux 5.10.51. We ask for the feature NATIVE_WORKERS of 5.12, since when the
// kernel's threads that do the writing count towards the VM's limits.
func uringWorks() bool {
	const (
		setup         = 425 // the same number on arm64 and x86
		startDisabled = 1 << 6
		nativeWorkers = 1 << 9
	)
	var params struct { // struct io_uring_params
		sqEntries, cqEntries, flags, sqThreadCPU, sqThreadIdle, features, wqFD uint32
		_                                                                      [23]uint32
	}
	params.flags = startDisabled // as Firecracker does
	fd, _, errno := syscall.Syscall(setup, 1, uintptr(unsafe.Pointer(&params)), 0)
	runtime.KeepAlive(&params)
	if errno != 0 {
		return false
	}
	_ = syscall.Close(int(fd))
	return params.features&nativeWorkers != 0
}
