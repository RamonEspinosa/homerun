//go:build linux

package system

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/network/block"
)

const inside = block.TestWorld

// The real installation and removal, in namespaces with empty system folders.
// Pretended are only systemctl, Firecracker's files and who owns a folder.
func TestInstallAndRemove(t *testing.T) {
	if os.Getenv(inside) != "" {
		inWorld(t)
		return
	}
	bin := filepath.Join(t.TempDir(), "homerun")
	for file, pkg := range map[string]string{bin: "cli", bin + "-root": "root"} {
		build := exec.Command("go", "build", "-buildvcs=false", "-o", file, "github.com/RamonEspinosa/homerun/cmd/"+pkg)
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	cmd := exec.Command("/proc/self/exe", "-test.run=^TestInstallAndRemove$", "-test.v")
	cmd.Env = append(os.Environ(), inside+"="+bin, "PATH="+os.Getenv("PATH")+":/usr/sbin:/sbin")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNET | syscall.CLONE_NEWNS,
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

func TestTheCheckRunsWithoutRootsRights(t *testing.T) {
	t.Setenv("HOMERUN_IMAGE_DIR", "/elsewhere")
	in := Install{User: "x", Home: "/home/x", UID: os.Getuid(), Binary: "/x/homerun", Paths: config.Paths{ConfigDir: "/c", StateDir: "/s"}}
	if in.UID == 0 {
		t.Skip("root")
	}
	cmd, err := in.AsUser(context.Background(), "test")
	if err != nil {
		t.Fatal(err)
	}
	c := cmd.SysProcAttr.Credential
	if int(c.Uid) != in.UID || c.Gid == 0 || len(c.Groups) != 0 || c.NoSetGroups {
		t.Errorf("%+v", c)
	}
	if env := strings.Join(cmd.Env, " "); strings.Contains(env, "elsewhere") || !strings.Contains(env, "HOMERUN_STATE_DIR=/s") {
		t.Error(env)
	}
	in.UID = 0
	if _, err := in.AsUser(context.Background(), "test"); err == nil {
		t.Error("root was accepted")
	}
}

// Setup must never leave the network for testing on.
func TestTheBootServiceUsesTheRealNetwork(t *testing.T) {
	if _, text := sample(t).ServiceFile(); strings.Contains(text, "unsafe") || !strings.Contains(text, "homerun\" service\n") {
		t.Error(text)
	}
}

const systemctl = `#!/bin/sh
echo "$*" >> /run/calls
[ ! -e /run/broken ] || [ "$*" != "$(cat /run/broken)" ] || { echo "it broke" >&2; exit 1; }
case "$*" in
  "is-active --quiet homerun-net.service") [ -e /run/homerun/ready ] ;;
  "is-active --quiet homerun-root.socket") [ -e /run/socket ] ;;
  is-enabled*) [ -e /run/homerun/ready ] ;;
  "enable --now homerun-net.service"|"reload homerun-net.service") /usr/local/lib/homerun/homerun-root net-up ;;
  "disable --now homerun-net.service") [ -e /run/failed ] || /usr/local/lib/homerun/homerun-root net-down ;;
  "restart homerun-root.socket") : > /run/socket ;;
  "disable --now homerun-root.socket") rm -f /run/socket ;;
esac
`

func inWorld(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	folders := []string{"/usr/local/lib", "/var/lib", "/run", "/etc/systemd/system", "/etc/udev/rules.d"}
	for _, d := range folders {
		check(syscall.Mount("none", d, "tmpfs", 0, ""))
	}
	check(os.WriteFile("/run/systemctl", []byte(systemctl), 0o755))
	t.Setenv("PATH", "/run:"+os.Getenv("PATH"))
	owners := map[uint64]string{} // by inode, because files get their final name last
	inode := func(i fs.FileInfo) uint64 { return i.Sys().(*syscall.Stat_t).Ino }
	chown = func(path string, uid, gid int) error {
		i, err := os.Lstat(path)
		if err == nil {
			owners[inode(i)] = fmt.Sprint(uid, gid)
		}
		return err
	}
	ownedBy = func(_ string, i fs.FileInfo, uid, gid int) bool { return owners[inode(i)] == fmt.Sprint(uid, gid) }
	readTool = func(_, name string) ([]byte, error) { return []byte(name), nil }
	nft := func() string {
		out, err := exec.Command("nft", "list", "tables").CombinedOutput()
		check(err)
		return string(out)
	}
	forwarding := func() string {
		raw, err := os.ReadFile("/proc/sys/net/ipv4/ip_forward")
		check(err)
		return strings.TrimSpace(string(raw))
	}

	// A new namespace takes this over from the machine that runs the test.
	check(os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("0"), 0o644))

	in := Install{User: "x", UID: 1000, Binary: os.Getenv(inside), Paths: config.Paths{StateDir: "/nonexistent"}}
	step := in.networkStep()
	shown := step.Preview()
	if entries, _ := os.ReadDir("/usr/local/lib"); len(entries) != 0 || nft() != "" || step.Ready() {
		t.Fatal("the dry run changed something")
	}
	if !strings.Contains(shown, "delete table inet homerun") || !strings.Contains(shown, "SocketUser=1000") {
		t.Error("the dry run is incomplete")
	}
	clean := func(when string) {
		t.Helper()
		if in.networkInstalled() || nft() != "" || forwarding() != "0" {
			t.Errorf("left behind %s: %s, forwarding %s", when, nft(), forwarding())
		}
		for _, d := range folders {
			entries, _ := os.ReadDir(d)
			for _, e := range entries {
				if strings.Contains(e.Name(), "homerun") {
					t.Errorf("left behind %s: %s/%s", when, d, e.Name())
				}
			}
		}
	}

	// A first installation that fails is taken back, whatever it had done.
	ctx := context.Background()
	proven := 0
	passes := func(context.Context) error {
		if _, err := os.Stat("/etc/systemd/system/homerun.service"); err == nil && proven == 0 {
			t.Error("the boot service was installed before the block was proven")
		}
		if !strings.Contains(nft(), block.Table) {
			t.Error("the proof ran without the rules")
		}
		proven++
		return nil
	}
	quiet := func(Step) {}
	check(os.MkdirAll("/run/systemd/system", 0o755)) // systemd's own sign that it runs
	for _, at := range []string{"daemon-reload", "reload homerun-net.service", "restart homerun-root.socket", "restart homerun.service"} {
		check(os.WriteFile("/run/broken", []byte(at), 0o644))
		proven = 0
		if at == "daemon-reload" { // which the removal needs, too
			if err := in.Apply(ctx, passes, quiet); err == nil || !strings.Contains(err.Error(), "failed, too") {
				t.Errorf("%s: %v", at, err)
			}
			check(os.Remove("/run/broken"))
			check(step.Undo())
		} else if err := in.Apply(ctx, passes, quiet); err == nil || !strings.Contains(err.Error(), "taken back") {
			t.Errorf("%s: %v", at, err)
		}
		clean("after a failed " + at)
	}
	check(os.RemoveAll("/run/broken"))

	// So is one whose block does not hold, or that is interrupted.
	if err := in.Apply(ctx, func(context.Context) error { return errors.New("a job can reach the router") }, quiet); err == nil ||
		!strings.Contains(err.Error(), "router") || !strings.Contains(err.Error(), "taken back") {
		t.Error(err)
	}
	clean("after a failed proof")
	stopped, stop := context.WithCancel(ctx)
	if err := in.Apply(stopped, func(ctx context.Context) error { stop(); return ctx.Err() }, quiet); err == nil {
		t.Error("an interrupted setup passed")
	}
	clean("after an interruption")

	// All of it, and then a proof that fails: what was there before stays.
	proven = 0
	check(in.Apply(ctx, passes, quiet))
	if proven != 1 || !in.serviceInstalled() || !step.Ready() {
		t.Error("not installed")
	}
	other := in
	other.Paths.StateDir = "/elsewhere"
	if in.Others() || !other.Others() {
		t.Error("whose boot service this is was mistaken")
	}
	// The same folder by another path, and a file that a power cut emptied.
	real, link := t.TempDir(), filepath.Join(t.TempDir(), "link")
	check(os.Symlink(real, link))
	here, there := in, in
	here.Paths.StateDir, there.Paths.StateDir = real, link
	path, content := here.ServiceFile()
	_, before := in.ServiceFile()
	check(os.WriteFile(path, []byte(content), 0o644))
	if there.Others() || !other.Others() {
		t.Error("a link to the same folder was mistaken for another installation, or the reverse")
	}
	check(os.WriteFile(path, nil, 0o644))
	if in.Others() {
		t.Error("a damaged boot service keeps its installation from being removed")
	}
	check(os.WriteFile(path, []byte(before), 0o644))
	if err := in.Apply(ctx, func(context.Context) error { return errors.New("no") }, quiet); err == nil || strings.Contains(err.Error(), "taken back") {
		t.Error(err)
	}
	if !in.serviceInstalled() || !step.Ready() {
		t.Error("a failed check removed an installation that was there before")
	}
	check(in.serviceStep().Undo())
	check(step.Undo())
	clean("after the first removal")

	check(step.Do())
	if !step.Ready() || step.Preview() != "" {
		t.Errorf("not ready after the installation:\n%s", step.Preview())
	}
	if !strings.Contains(nft(), block.Table) || forwarding() != "0" {
		t.Error("no rules, or forwarding without a VM")
	}
	if i, err := os.Stat(block.Slot(7).Dir()); err != nil || i.Mode().String() != "dgrwxr-x---" || owners[inode(i)] != "1000 1900000007" {
		t.Error(i, err)
	}

	// A repair changes only what is broken.
	check(os.WriteFile(block.Lib+"/jailer", []byte("tampered"), 0o755))
	if step.Ready() {
		t.Error("a changed jailer was not noticed")
	}
	if p := step.Preview(); !strings.Contains(p, "/jailer") || strings.Contains(p, "write "+block.Helper) {
		t.Error(p)
	}
	check(step.Do())
	if raw, _ := os.ReadFile(block.Lib + "/jailer"); string(raw) != "jailer" || !step.Ready() {
		t.Error("not repaired")
	}

	if p := step.UndoPreview(); !strings.Contains(p, "delete "+block.State) {
		t.Error(p)
	}
	// systemd does not run the unit's own clean-up if the unit had failed.
	check(os.WriteFile("/run/failed", nil, 0o644))
	for range 2 {
		check(step.Undo())
	}
	clean("after the removal")

	// The command of docs/first-sudo-run.md, for when the network misbehaves: it
	// needs no settings and no network, and one part that fails does not keep
	// the rest.
	check(step.Do())
	unit, _ := in.ServiceFile()
	check(os.WriteFile(unit, nil, 0o644))
	check(os.WriteFile("/run/broken", []byte("disable --now homerun.service"), 0o644))
	undo := func() ([]byte, error) { return exec.Command(in.Binary, "system", "remove").CombinedOutput() }
	if out, err := undo(); err == nil {
		t.Errorf("a failure was not reported: %s", out)
	}
	if in.networkInstalled() || nft() != "" || forwarding() != "0" {
		t.Error("a boot service that does not stop kept the network block in place")
	}
	check(os.Remove("/run/broken"))
	if out, err := undo(); err != nil {
		t.Errorf("%v: %s", err, out)
	}
	clean("after the emergency command")

	// Without its drive, setup must not make folders on the system's own disk. An
	// uninstall works nevertheless, and also removes what ./use-drive made.
	check(os.MkdirAll(block.State, 0o755))
	for _, f := range []string{block.NoDrive, "/etc/systemd/system/" + block.DriveUnit, block.DriveRule} {
		check(os.WriteFile(f, nil, 0o644))
	}
	if err := step.Do(); err == nil || !strings.Contains(err.Error(), "Connect it again") || step.Ready() {
		t.Errorf("setup without the drive: %v", err)
	}
	if made, _ := os.ReadDir(block.State); len(made) != 1 {
		t.Errorf("setup made %v below the missing drive", made)
	}
	check(step.Undo())
	clean("after a removal without the drive")
	if raw, _ := os.ReadFile("/run/calls"); !strings.Contains(string(raw), "disable --now "+block.DriveUnit) {
		t.Error("the drive was not unmounted")
	}
	// A new drive is mounted and empty: setup fills it.
	check(os.MkdirAll(block.State, 0o755))
	check(syscall.Mount("none", block.State, "tmpfs", 0, "mode=755"))
	owners = map[uint64]string{}
	check(step.Do())
	check(syscall.Unmount(block.State, syscall.MNT_DETACH))
	check(step.Undo())

	calls, _ := os.ReadFile("/run/calls")
	t.Logf("systemctl was asked:\n%s", calls)
}
