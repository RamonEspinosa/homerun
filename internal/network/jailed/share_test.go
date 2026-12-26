//go:build linux

package jailed

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Two versions of a runner are in use while the new one is tried. With the VMs on a
// drive of their own, neither may delete the other's copy just before it is linked.
func TestTwoRunnersShareADriveOfTheirOwn(t *testing.T) {
	drive, err := os.MkdirTemp("/dev/shm", "homerun-test-")
	if err != nil {
		t.Skip(err)
	}
	defer os.RemoveAll(drive)
	home, err := os.MkdirTemp("/var/tmp", "homerun-test-")
	if err != nil {
		t.Skip(err)
	}
	defer os.RemoveAll(home)
	defer func(old string) { sharedDir = old }(sharedDir)
	sharedDir = filepath.Join(drive, "images")
	if err := os.Mkdir(sharedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	version := func(v string) string {
		p := filepath.Join(home, v, "runner.img")
		if err := errors.Join(os.Mkdir(filepath.Dir(p), 0o700), os.WriteFile(p, []byte(v), 0o644)); err != nil {
			t.Fatal(err)
		}
		return p
	}
	a, b := version("2.1.0"), version("2.2.00")
	if err := os.Link(a, filepath.Join(drive, "x")); !errors.Is(err, syscall.EXDEV) {
		t.Skip("one file system here")
	}
	var all sync.WaitGroup
	for i := range 40 {
		all.Go(func() {
			vm := filepath.Join(drive, fmt.Sprint(i))
			from := []string{a, b}[i%2]
			if err := errors.Join(os.Mkdir(vm, 0o700), share(from, filepath.Join(vm, "runner.img"))); err != nil {
				t.Error(err)
				return
			}
			want, _ := os.ReadFile(from)
			if got, _ := os.ReadFile(filepath.Join(vm, "runner.img")); string(got) != string(want) {
				t.Errorf("got %q", got)
			}
		})
	}
	all.Wait()
	if copies, _ := filepath.Glob(filepath.Join(sharedDir, "*")); len(copies) != 2 {
		t.Errorf("one of two was deleted: %v", copies)
	}
	time.Sleep(10 * time.Millisecond)
	if err := share(version("2.3.000"), filepath.Join(drive, "y-runner.img")); err != nil {
		t.Fatal(err)
	}
	if err := share(version("2.4.0000"), filepath.Join(drive, "runner.img")); err != nil {
		t.Fatal(err)
	}
	if copies, _ := filepath.Glob(filepath.Join(sharedDir, "*")); len(copies) != 2 {
		t.Errorf("old copies stay for ever: %v", copies)
	}
}
