//go:build linux

package release_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/RamonEspinosa/homerun/internal/network/block"
)

// Stand-ins for all that could touch a real drive or the real system. The folder
// /run/fake says how they behave; /run/calls lists what they were asked.
const driveTools = `#!/bin/sh
name=${0##*/}
[ "$name" = lsblk ] || echo "$name $*" >>/run/calls
case "$name $*" in
  "lsblk -dnro TYPE /dev/fake") cat /run/fake/type ;;
  "lsblk -dnro TRAN /dev/fake") cat /run/fake/bus ;;
  "lsblk -nro MOUNTPOINTS /dev/fake") cat /run/fake/mounts && [ ! -e /run/fake/old-lsblk ] ;;
  "lsblk -nro TYPE /dev/fake") cat /run/fake/parts ;;
  "lsblk -o "*" /dev/fake") cat /run/fake/look ;;
  lsblk*) exit 32 ;;
  "udevadm info"*) cat /run/fake/udev ;;
  "udevadm trigger"*) [ ! -e /run/fake/swap ] || echo "another drive" >/run/fake/look ;;
  "systemctl list-units"*) cat /run/fake/vms ;;
  "systemctl enable --now homerun-drive.service") mount -t tmpfs -o mode=755 none /var/lib/homerun ;;
  "systemctl disable --now homerun-drive.service") ! mountpoint -q /var/lib/homerun || umount --lazy /var/lib/homerun ;;
  "mount -t ext4 "*) for at; do :; done; exec /usr/bin/mount -t tmpfs -o mode=755 none "$at" ;;
  mount*) exec /usr/bin/mount "$@" ;;
  setpriv*) while [ "${1#--}" != "$1" ]; do shift; done; exec "$@" ;;
esac
`

func TestUseDrive(t *testing.T) {
	if os.Getenv(block.TestWorld) != "" {
		inDriveWorld(t)
		return
	}
	for _, tool := range []string{"systemd-escape", "mountpoint"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(err)
		}
	}
	cmd := exec.Command("/proc/self/exe", "-test.run=^TestUseDrive$", "-test.v")
	cmd.Env = append(os.Environ(), block.TestWorld+"=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS,
		UidMappings: []syscall.SysProcIDMap{{HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{HostID: os.Getgid(), Size: 1}},
	}
	out, err := cmd.CombinedOutput()
	if err != nil && len(out) == 0 {
		t.Skipf("no unprivileged namespaces here: %v", err)
	}
	t.Logf("%s", out)
	if err != nil {
		t.Fatal(err)
	}
}

func inDriveWorld(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{"/run", "/var/lib", "/etc/systemd/system", "/etc/udev/rules.d"} {
		check(syscall.Mount("none", d, "tmpfs", 0, "mode=755"))
	}
	write := func(path, text string) {
		t.Helper()
		check(os.MkdirAll(filepath.Dir(path), 0o755))
		check(os.WriteFile(path, []byte(text), 0o755))
	}
	for _, tool := range []string{"lsblk", "udevadm", "systemctl", "wipefs", "mkfs.ext4", "setpriv", "mount", "chown"} {
		write("/run/bin/"+tool, driveTools)
	}
	// id maps the names of people; here, the only user is 0.
	write("/run/bin/id", "#!/bin/sh\ncase \"$*\" in \"-u someone\") echo 1000 ;; *) echo 0 ;; esac\n")
	const good = "TYPE=disk\nID_SERIAL=Seagate_X-0:0\nID_FS_TYPE=ntfs\ndisk/by-id/x homerun-drive\n"
	const program = "#!/bin/sh\n# knows drive-missing\necho \"program $*\" >>/run/calls\nmountpoint -q /run/homerun-drive-test || exit 9\n"
	reset := func() {
		t.Helper()
		_ = syscall.Unmount(block.State, syscall.MNT_DETACH)
		check(os.RemoveAll("/run/fake"))
		_ = os.Remove("/run/calls")
		for f, text := range map[string]string{"type": "disk\n", "bus": "usb\n", "mounts": "\n\n", "parts": "disk\npart\npart\n",
			"look": "NAME SIZE\nfake 931G\n", "udev": good, "vms": ""} {
			write("/run/fake/"+f, text)
		}
		for _, d := range []string{"/etc/systemd/system", "/etc/udev/rules.d", "/var/lib"} {
			old, _ := filepath.Glob(d + "/*")
			for _, f := range old {
				check(os.RemoveAll(f))
			}
		}
		write("/run/homerun-program", program+"exit 0\n")
		write("/etc/systemd/system/homerun.service", "[Service]\nExecStart=\"/run/homerun-program\" service\n")
		write(block.State+"/slots/1/vm/scratch.img", "old")
	}
	script, err := filepath.Abs("../use-drive")
	check(err)
	run := func(input string, args ...string) (string, error) {
		cmd := exec.Command("sh", append([]string{script}, args...)...)
		cmd.Stdin = strings.NewReader(input)
		cmd.Env = append(os.Environ(), "PATH=/run/bin:"+os.Getenv("PATH")+":/usr/sbin", "SUDO_USER=someone")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	calls := func() string { raw, _ := os.ReadFile("/run/calls"); return string(raw) }
	exists := func(path string) bool { _, err := os.Lstat(path); return err == nil }
	const yes = "erase fake\n"

	for _, c := range []struct{ what, file, text, input, says string }{
		{"the SD card", "bus", "mmc\n", yes, "not a USB drive"},
		{"a drive on an unknown bus", "bus", "\n", yes, "not a USB drive"},
		{"a system that started from USB", "mounts", "\n/boot/firmware\n/\n", yes, "is in use"},
		{"a drive whose use is unknown", "old-lsblk", "", yes, "cannot tell whether"},
		{"swap", "mounts", "[SWAP]\n", yes, "is in use"},
		{"a partition", "type", "part\n", yes, "only a part"},
		{"an encrypted disk", "parts", "disk\npart\ncrypt\n", yes, "encrypted"},
		{"no serial number", "udev", "TYPE=disk\n", yes, "cannot tell"},
		{"a serial number that is a pattern", "udev", "ID_SERIAL=*\n", yes, "cannot tell"},
		{"another answer", "x", "", "y\n", "nothing was changed"},
		{"no answer", "x", "", "", "nothing was changed"},
		{"a running job", "vms", "homerun-vm-1.service loaded active running\n", yes, "a job is running"},
		{"another drive under the same name", "swap", "", yes, "nothing was erased"},
	} {
		reset()
		write("/run/fake/"+c.file, c.text)
		out, err := run(c.input, "/dev/fake")
		if err == nil || !strings.Contains(out, c.says) {
			t.Errorf("%s: %v: %s", c.what, err, out)
		}
		if asked := calls(); strings.Contains(asked, "wipefs") || strings.Contains(asked, "mkfs") {
			t.Errorf("%s was erased: %s", c.what, asked)
		}
		if !exists(block.State + "/slots/1/vm/scratch.img") {
			t.Errorf("%s: the VMs' folders are gone", c.what)
		}
	}
	reset()
	if out, err := run(yes, "/dev/none"); err == nil || !strings.Contains(out, "is not a drive") {
		t.Error(err, out)
	}
	write("/run/homerun-program", "an old one")
	if out, err := run(yes, "/dev/fake"); err == nil || !strings.Contains(out, "too old") {
		t.Error(err, out)
	}

	// A drive that fails under load is not used, and the system's disk is as before.
	reset()
	write("/run/homerun-program", program+"echo the drive stopped answering; exit 1\n")
	if out, err := run(yes, "/dev/fake"); err == nil || !strings.Contains(out, "FAILED THE TEST") || !strings.Contains(out, "homerun setup") {
		t.Error(err, out)
	}
	if exists("/etc/systemd/system/"+block.DriveUnit) || exists(block.NoDrive) || exists("/run/homerun-drive-test") || !exists(block.State+"/slots/1/vm/scratch.img") {
		t.Error("a drive that failed the test is in use")
	}

	reset()
	out, err := run(yes, "/dev/fake")
	if err != nil {
		t.Fatalf("%v: %s\n%s", err, out, calls())
	}
	if !strings.Contains(out, "931G") || !strings.Contains(out, "homerun setup") {
		t.Error(out)
	}
	asked := calls()
	hidden, wiped, made := strings.Index(asked, "udevadm control --reload"), strings.Index(asked, "wipefs"), strings.Index(asked, "mkfs.ext4")
	if hidden < 0 || wiped < hidden || made < wiped || !strings.HasSuffix(strings.Split(asked[made:], "\n")[0], " /dev/fake") {
		t.Errorf("wrong order:\n%s", asked)
	}
	if rule, _ := os.ReadFile(block.DriveRule); !strings.Contains(string(rule), `ENV{ID_SERIAL}=="Seagate_X-0:0", ENV{UDISKS_IGNORE}="1", ENV{UDISKS_SYSTEM}="1"`) ||
		!strings.Contains(string(rule), `ENV{ID_SERIAL}=="Seagate_X-0:0", ENV{ID_FS_UUID}=="`) || !strings.Contains(string(rule), `SYMLINK+="homerun-drive"`) {
		t.Errorf("%s", rule)
	}
	if !strings.Contains(asked, "program drive-test --minutes 10 /run/homerun-drive-test/test") {
		t.Errorf("the drive was not tested:\n%s", asked)
	}
	if left, _ := os.ReadDir(block.State); len(left) != 1 || left[0].Name() != "images" {
		t.Errorf("the mounted drive holds %v", left)
	}
	// What shows when the drive goes: only the marker.
	check(syscall.Unmount(block.State, 0))
	if left, _ := os.ReadDir(block.State); len(left) != 1 || !exists(block.NoDrive) {
		t.Errorf("below the drive: %v", left)
	}

	unitFile := "/etc/systemd/system/" + block.DriveUnit
	raw, err := os.ReadFile(unitFile)
	check(err)
	unit := string(raw)
	for _, want := range []string{"nosuid", `BindsTo=dev-homerun\x2ddrive.device`, `WantedBy=dev-homerun\x2ddrive.device`, `e2fsck -p /dev/homerun-drive `, `|| [ $$? = 1 ]`, "--reuid=1000"} {
		if !strings.Contains(unit, want) {
			t.Errorf("the unit lacks %q:\n%s", want, unit)
		}
	}
	if analyze, err := exec.LookPath("systemd-analyze"); err == nil {
		out, _ := exec.Command(analyze, "verify", "--man=no", unitFile).CombinedOutput()
		if strings.Contains(string(out), block.DriveUnit) {
			t.Errorf("%s", out)
		}
	}

	// After a power cut, caches and images go. After a proper end, they stay.
	_, tidy, _ := strings.Cut(unit, "ExecStart=/bin/sh -ec '")
	tidy, _, _ = strings.Cut(tidy, "'\n")
	if !strings.Contains(tidy, "unclean") {
		t.Fatal(tidy)
	}
	const mounted = "/run/homerun-drive"
	cached := mounted + "/images/cache/disks/x.img"
	mount := func() {
		t.Helper()
		cmd := exec.Command("sh", "-ec", tidy)
		cmd.Env = append(os.Environ(), "PATH=/run/bin:"+os.Getenv("PATH"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	check(os.MkdirAll(mounted, 0o755))
	mount() // a new drive
	write(cached, "x")
	check(os.Remove(mounted + "/unclean")) // as ExecStop does
	mount()
	if !exists(cached) {
		t.Error("a proper restart deleted the caches")
	}
	mount()
	if exists(cached) || !exists(mounted+"/images") {
		t.Error("a cache survived a power cut")
	}

	// Back, also without the drive.
	if out, err := run("", "back"); err != nil || !strings.Contains(out, "homerun setup") {
		t.Error(err, out)
	}
	if exists(unitFile) || exists(block.DriveRule) || exists(block.NoDrive) {
		t.Error("something is left of the drive")
	}
	if out, err := run("", "back"); err == nil || !strings.Contains(out, "no drive is in use") {
		t.Error(err, out)
	}
}
