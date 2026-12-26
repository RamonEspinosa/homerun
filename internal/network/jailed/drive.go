package jailed

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/RamonEspinosa/homerun/internal/network/block"
)

// Storage says why the drive that ./use-drive set up cannot be used, or nil.
// Without such a drive it is always nil.
func (*Network) Storage() error { return Storage() }

// Storage is for callers without a Network. It never waits for the drive, not
// even for one that stopped answering, and does not wake one that sleeps: of the
// drive, it looks only at the top folder, which the kernel keeps in memory.
func Storage() error {
	here, err := device(block.State)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // not installed
	}
	if err != nil {
		return fmt.Errorf("the drive for job VMs does not answer: %w", err)
	}
	above, err := device(filepath.Dir(block.State))
	if err != nil {
		return err
	}
	if here != above {
		return broken(here, "/sys")
	}
	if _, err := os.Lstat(block.NoDrive); err == nil { // on the system's own disk
		return fmt.Errorf("the drive for job VMs is not in use. Connect it again. If it is connected, run `sudo systemctl start %s`, and see docs/other-drive.md", block.DriveUnit)
	}
	return nil
}

func device(path string) (uint64, error) {
	var s syscall.Stat_t
	if err := syscall.Stat(path, &s); err != nil {
		return 0, &fs.PathError{Op: "stat", Path: path, Err: err}
	}
	return uint64(s.Dev), nil
}

// broken asks the kernel about a mounted drive. A mount outlives its drive, and
// also one that ext4 has stopped writing to because of errors.
func broken(dev uint64, sys string) error {
	major, minor := dev>>8&0xfff|dev>>32&^0xfff, dev&0xff|dev>>12&^0xff
	if major == 0 {
		return nil // not a drive, such as Btrfs, which may span several
	}
	name, err := os.Readlink(fmt.Sprintf("%s/dev/block/%d:%d", sys, major, minor))
	if errors.Is(err, fs.ErrNotExist) {
		return errors.New("the drive for job VMs was unplugged or has failed. Connect it again")
	}
	if err != nil {
		return err
	}
	if state, _ := os.ReadFile(fmt.Sprintf("%s/dev/block/%d:%d/device/state", sys, major, minor)); strings.Contains(string(state), "offline") {
		return errors.New("the drive for job VMs stopped answering, and the system gave it up. Unplug it and connect it again")
	}
	count, err := os.ReadFile(sys + "/fs/ext4/" + filepath.Base(name) + "/errors_count")
	if n := strings.TrimSpace(string(count)); err == nil && n != "0" {
		return fmt.Errorf("the drive for job VMs has errors (%s so far). Restart this machine to have it repaired. If this comes back, replace the drive; see docs/other-drive.md", n)
	}
	return nil
}
