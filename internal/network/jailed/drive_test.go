package jailed

import (
	"os"
	"strings"
	"testing"
)

func TestADriveThatIsGoneOrBrokenIsNoticed(t *testing.T) {
	sys := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const sda = 8 << 8
	is := func(what, want string) {
		t.Helper()
		if err := broken(sda, sys); want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v", what, err)
		}
	}
	is("unplugged, but still mounted", "unplugged")
	must(os.MkdirAll(sys+"/dev/block", 0o755))
	must(os.Symlink("../../devices/usb2/block/sda", sys+"/dev/block/8:0"))
	is("no ext4", "")
	must(os.MkdirAll(sys+"/fs/ext4/sda", 0o755))
	must(os.WriteFile(sys+"/fs/ext4/sda/errors_count", []byte("0\n"), 0o644))
	is("healthy", "")
	must(os.WriteFile(sys+"/fs/ext4/sda/errors_count", []byte("3\n"), 0o644))
	is("with errors", "errors (3 so far)")
	must(os.WriteFile(sys+"/fs/ext4/sda/errors_count", []byte("0\n"), 0o644))
	must(os.MkdirAll(sys+"/devices/usb2/block/sda/device", 0o755))
	must(os.WriteFile(sys+"/devices/usb2/block/sda/device/state", []byte("running\n"), 0o644))
	is("running", "")
	must(os.WriteFile(sys+"/devices/usb2/block/sda/device/state", []byte("offline\n"), 0o644))
	is("given up by the kernel", "stopped answering")
	if err := broken(0x2f, sys); err != nil {
		t.Error("a file system without a device:", err)
	}
}
