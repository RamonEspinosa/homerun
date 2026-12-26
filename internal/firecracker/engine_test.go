//go:build linux

package firecracker

import (
	"os"
	"path/filepath"
	"testing"
)

// Firecracker does not start with asyncEngine where the VM's user may not use io_uring.
func TestDiskEngine(t *testing.T) {
	for _, c := range []struct {
		setting string // "-" for a kernel without it
		works   bool
		want    string
	}{
		{"0\n", true, asyncEngine},
		{"-", true, asyncEngine},
		{"0\n", false, syncEngine}, // too old, or built without io_uring
		{"-", false, syncEngine},
		{"1\n", true, syncEngine}, // for us, but not for the VM's user
		{"2\n", true, syncEngine},
		{"", true, syncEngine},
	} {
		file := filepath.Join(t.TempDir(), "io_uring_disabled")
		if c.setting != "-" {
			if err := os.WriteFile(file, []byte(c.setting), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if got := chooseEngine(file, func() bool { return c.works }); got != c.want {
			t.Errorf("setting %q, works %v: %s", c.setting, c.works, got)
		}
	}
	t.Logf("this machine: %s", diskEngine())
}
