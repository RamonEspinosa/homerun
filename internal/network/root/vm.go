//go:build linux

package root

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/RamonEspinosa/homerun/internal/network/block"
)

// slotUID is replaced in tests, which cannot switch users.
var slotUID = block.Slot.UID

// VM runs one VM from start to end. systemd runs it in a unit with its own
// mount namespace, so mounts and the network namespace vanish with the unit,
// however it ends.
//
// The VM's folder belongs to the service's user, who must not gain anything
// from what is in it: it is opened without following links out of the slot, and
// root only creates new files in it.
func VM(s block.Slot, id string, consoleBytes int64) (err error) {
	defer func() {
		if err != nil {
			notify("STATUS=" + strings.ReplaceAll(err.Error(), "\n", " "))
		}
	}()
	if !s.Valid() || !block.ValidID(id) {
		return errors.New("no such slot")
	}
	r, release, err := netUpFor()
	if err != nil {
		return fmt.Errorf("loading the network block: %w", err)
	}
	defer release()
	if err := link(s, r); err != nil {
		return fmt.Errorf("preparing the VM's network: %w", err)
	}

	slot, err := os.OpenRoot(s.Dir())
	if err != nil {
		return err
	}
	defer slot.Close()
	if err := diskLeft(slot); err != nil {
		return err
	}
	info, err := slot.Stat(".")
	if err != nil {
		return err
	}
	owner := int(info.Sys().(*syscall.Stat_t).Uid)
	folder, err := slot.OpenRoot(id)
	if err != nil {
		return err
	}
	defer folder.Close()
	console, err := folder.OpenFile("console.log", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer console.Close()
	if err := console.Chown(owner, -1); err != nil {
		return err
	}

	if err := checkShared(folder, owner, slotUID(s)); err != nil {
		return err
	}

	jail := block.State + "/jail/firecracker/" + s.Device()
	unmount, err := prepare(jail, folder)
	if err != nil {
		return fmt.Errorf("preparing the jail: %w", err)
	}
	defer func() {
		if unmount() == nil { // else this would delete the caller's files
			_ = os.RemoveAll(jail)
		}
	}()

	uid := strconv.Itoa(slotUID(s))
	cmd := exec.Command(block.Lib+"/jailer", "--id", s.Device(), "--exec-file", block.Lib+"/firecracker",
		"--uid", uid, "--gid", uid, "--netns", "/run/netns/"+s.Device(), "--chroot-base-dir", block.State+"/jail",
		"--", "--config-file", "config.json", "--api-sock", "api.sock")
	cmd.Env, cmd.Dir = []string{}, "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWPID}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return err
	}
	ended := make(chan error, 1)
	go func() {
		_, _ = io.CopyN(console, out, consoleBytes)
		_, _ = io.Copy(io.Discard, out)
		ended <- cmd.Wait()
	}()
	kill := func(why error) error {
		_ = cmd.Process.Kill()
		<-ended
		return why
	}

	left := []string{"api.sock", "v.sock"}
	for deadline := time.Now().Add(20 * time.Second); len(left) > 0; {
		select {
		case err := <-ended:
			return fmt.Errorf("the VM ended at once (%v); see console.log", err)
		case <-time.After(20 * time.Millisecond):
		}
		if ok, err := publish(jail+"/root/"+left[0], left[0], folder, owner); err != nil {
			return kill(err)
		} else if ok {
			left = left[1:]
		} else if time.Now().After(deadline) {
			return kill(errors.New("Firecracker did not open " + left[0]))
		}
	}
	notify("READY=1")
	end := func(why error) error {
		fmt.Fprintln(os.Stderr, kill(fmt.Errorf("ended the VM: %w", why)))
		explain(folder, owner, "the VM was ended because "+why.Error())
		return nil
	}
	// The rules are looked at beside this loop: that can take long, and must not hold
	// up the look at the disk.
	var rules watch
	looked, looking := make(chan error, 1), false
	defer func() {
		if looking {
			<-looked
		}
	}()
	every := time.NewTicker(lookEvery)
	defer every.Stop()
	for {
		select {
		case <-ended: // how it ended is the caller's business, unless we know more
			if own, err := os.ReadFile("/proc/self/cgroup"); err == nil {
				events, _ := os.ReadFile("/sys/fs/cgroup" + strings.TrimPrefix(strings.TrimSpace(string(own)), "0::") + "/memory.events")
				explain(folder, owner, outOfMemory(string(events)))
			}
			return nil
		case err := <-looked:
			if looking = false; err != nil {
				return end(err)
			}
		case <-every.C:
			if err := diskLeft(slot); err != nil {
				return end(err)
			}
			if !looking {
				looking = true
				go func() { looked <- rules.look() }()
			}
		}
	}
}

// outOfMemory reads the memory.events of a VM's unit. It is empty if nothing was
// killed there.
func outOfMemory(events string) string {
	n := map[string]string{}
	for line := range strings.Lines(events) {
		if name, count, ok := strings.Cut(strings.TrimSpace(line), " "); ok && count != "0" {
			n[name] = count
		}
	}
	switch {
	case n["oom_kill"] == "":
		return ""
	case n["oom"] != "":
		return "the VM was killed because it reached its memory limit on this machine"
	}
	return "the VM was killed because this machine ran out of memory; smaller or fewer jobs help (job_memory_mb, max_jobs)"
}

// explain leaves the reason for a VM's end in its folder, where the VM cannot
// write. It is only for people, so an error does not matter.
func explain(folder *os.Root, owner int, why string) {
	if why == "" {
		return
	}
	f, err := folder.OpenFile("ended", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_ = f.Chown(owner, -1)
	_, _ = f.WriteString(why)
}

// keepDisk stays free for the rest of the machine whatever a VM does. The
// service ends jobs well before that, but VMs outlive the service.
const keepDisk = 1 << 30

// Replaced in tests.
var (
	lookEvery = 2 * time.Second // at the disk and at the rules
	freeDisk  = func(f *os.File) (uint64, error) {
		var s syscall.Statfs_t
		err := syscall.Fstatfs(int(f.Fd()), &s)
		return s.Bavail * uint64(s.Bsize), err
	}
)

func diskLeft(slot *os.Root) error {
	f, err := slot.Open(".")
	if err != nil {
		return err
	}
	defer f.Close()
	free, err := freeDisk(f)
	if err == nil && free < keepDisk {
		err = fmt.Errorf("the disk is nearly full: %d MB are free, and %d MB must stay free", free>>20, keepDisk>>20)
	}
	return err
}

// link builds the VM's network from nothing.
func link(s block.Slot, r block.Rules) error {
	// Left over from a VM that was just killed.
	_, _ = run("", "ip", "link", "delete", s.Device())
	_, _ = run("", "ip", "netns", "delete", s.Device())
	for _, c := range linkCommands(s, r) {
		if _, err := run(c.stdin, c.args[0], c.args[1:]...); err != nil {
			return err
		}
	}
	return nil
}

type command struct {
	stdin string
	args  []string
}

// linkCommands has the namespace block everything before it gets a device.
func linkCommands(s block.Slot, r block.Rules) []command {
	dev := s.Device()
	in := func(args ...string) []string { return append([]string{"ip", "netns", "exec", dev}, args...) }
	commands := []command{
		{"", []string{"ip", "netns", "add", dev}},
		{r.Inner(s), in("nft", "-f", "-")},
		{"", in(append([]string{"sysctl", "-qw", "net.ipv6.conf.all.disable_ipv6=1", "net.ipv6.conf.default.disable_ipv6=1", "net.ipv4.ip_forward=1"},
			strings.Fields(block.StrictARP)...)...)},
		{"", []string{"ip", "link", "add", dev, "type", "veth", "peer", "name", block.Up, "netns", dev}},
		{"", []string{"sysctl", "-qw", "net.ipv6.conf." + dev + ".disable_ipv6=1"}},
		{"", []string{"ip", "address", "add", s.Machine().String() + "/30", "dev", dev}},
		{"", []string{"ip", "link", "set", dev, "up"}},
		{"", []string{"ip", "route", "add", s.Guest().String(), "via", s.Inner().String()}},
		{"", in("ip", "address", "add", s.Inner().String()+"/30", "dev", block.Up)},
		{"", in("ip", "link", "set", block.Up, "up")},
		{"", in("ip", "route", "add", "default", "via", s.Machine().String())},
		{"", in("ip", "tuntap", "add", block.Tap, "mode", "tap", "user", strconv.Itoa(slotUID(s)))},
		{"", in("ip", "address", "add", s.Gateway().String()+"/30", "dev", block.Tap)},
		{"", in("ip", "link", "set", block.Tap, "up")},
	}
	if !r.Open {
		return commands
	}
	// For the drill, a way to this machine over IPv6 and back. It uses only the
	// VM's own devices, and goes away with them. The network is the one that the
	// check gives the VM. The machine itself starts to forward nothing new.
	const guests, inner, machine = "2001:db8:ffff::/64", "fe80::6", "fe80::5"
	return append(commands,
		command{"", in("sysctl", "-qw", "net.ipv6.conf.all.disable_ipv6=0", "net.ipv6.conf."+block.Up+".disable_ipv6=0",
			"net.ipv6.conf."+block.Tap+".disable_ipv6=0", "net.ipv6.conf.all.forwarding=1")},
		command{"", []string{"sysctl", "-qw", "net.ipv6.conf." + dev + ".accept_ra=0", "net.ipv6.conf." + dev + ".disable_ipv6=0"}},
		command{"", []string{"ip", "address", "add", machine + "/64", "dev", dev, "nodad"}},
		command{"", in("ip", "address", "add", inner+"/64", "dev", block.Up, "nodad")},
		command{"", in("ip", "address", "add", "fe80::1/64", "dev", block.Tap, "nodad")},
		command{"", in("ip", "-6", "route", "add", "default", "via", machine, "dev", block.Up)},
		command{"", in("ip", "-6", "route", "add", guests, "dev", block.Tap)},
		command{"", []string{"ip", "-6", "route", "replace", guests, "via", inner, "dev", dev}},
	)
}

// checkShared refuses files that other VMs use, too, if this VM's user could
// write to them. It changes nothing: they are hard links, so a new mode or owner
// would be the original's as well. The service may put another cache-base.img in
// place later, which only its mode and Firecracker's read-only drive protect.
func checkShared(folder *os.Root, owner, vmUser int) error {
	for _, name := range []string{"vmlinux", "rootfs.img", "runner.img", "cache-base.img"} {
		info, err := folder.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue // Firecracker says so if it needs it
		}
		if err != nil {
			return err
		}
		st, mode := info.Sys().(*syscall.Stat_t), info.Mode()
		switch {
		case !mode.IsRegular():
			return fmt.Errorf("%s is not a file", name)
		case int(st.Uid) != owner:
			return fmt.Errorf("%s belongs to somebody else", name)
		case mode.Perm()&0o002 != 0, mode.Perm()&0o020 != 0 && int(st.Gid) == vmUser:
			return fmt.Errorf("a VM could write to %s, which others use, too", name)
		}
	}
	return nil
}

// prepare makes an empty jail in which the VM's folder appears as "box". The
// configuration names its files without a folder, so links lead there.
func prepare(jail string, folder *os.Root) (unmount func() error, err error) {
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	if strings.Contains(string(mounts), jail+"/") {
		return nil, errors.New("the jail is still in use")
	}
	if err := os.RemoveAll(jail); err != nil {
		return nil, err
	}
	box := jail + "/root/box"
	if err := os.MkdirAll(box, 0o755); err != nil {
		return nil, err
	}
	for _, name := range []string{"config.json", "vmlinux", "rootfs.img", "scratch.img", "cache.img", "cache-base.img"} {
		if err := os.Symlink("box/"+name, jail+"/root/"+name); err != nil {
			return nil, err
		}
	}
	dir, err := folder.Open(".")
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	if err := syscall.Mount(fmt.Sprintf("/proc/self/fd/%d", dir.Fd()), box, "", syscall.MS_BIND, ""); err != nil {
		return nil, fmt.Errorf("mounting the VM's folder: %w", err)
	}
	unmount = func() error { return syscall.Unmount(box, 0) }
	if err := syscall.Mount("", box, "", syscall.MS_BIND|syscall.MS_REMOUNT|syscall.MS_NOSUID|syscall.MS_NODEV|syscall.MS_NOEXEC, ""); err != nil {
		return nil, errors.Join(err, unmount())
	}
	return unmount, nil
}

// publish hands one of Firecracker's sockets to the service's user, by a second
// name in the VM's folder.
//
// Both sides may try to cheat: Firecracker's user can change what the first name
// means, and the service's user what the second one does. So the socket is opened
// once, and only what was opened is checked, given away and linked.
func publish(socket, name string, folder *os.Root, owner int) (bool, error) {
	fd, err := syscall.Open(socket, oPath|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer syscall.Close(fd)
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return false, err
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFSOCK {
		return false, fmt.Errorf("%s is not a socket", name)
	}
	opened := fmt.Sprintf("/proc/self/fd/%d", fd)
	if err := os.Chown(opened, owner, -1); err != nil {
		return false, err
	}
	dir, err := folder.Open(".")
	if err != nil {
		return false, err
	}
	defer dir.Close()
	if err := linkOpened(opened, int(dir.Fd()), name); err != nil {
		return false, err
	}
	return true, nil
}

// Constants that package syscall lacks. They are the same on every Linux.
const (
	oPath           = 0x200000
	atSymlinkFollow = 0x400
)

// linkOpened gives a file that is open a name. Unlike os.Link, it follows the
// link in /proc to the file itself.
func linkOpened(opened string, dir int, name string) error {
	from, err := syscall.BytePtrFromString(opened)
	if err != nil {
		return err
	}
	to, err := syscall.BytePtrFromString(name)
	if err != nil {
		return err
	}
	_, _, errno := syscall.Syscall6(syscall.SYS_LINKAT, 0, uintptr(unsafe.Pointer(from)), // 0: the path is absolute
		uintptr(dir), uintptr(unsafe.Pointer(to)), atSymlinkFollow, 0)
	if errno != 0 {
		return fmt.Errorf("naming the socket %s: %w", name, errno)
	}
	return nil
}

// notify tells systemd that the VM runs, or why it does not.
func notify(state string) {
	conn, err := net.Dial("unixgram", os.Getenv("NOTIFY_SOCKET"))
	if err != nil {
		return
	}
	defer conn.Close()
	_, _ = conn.Write([]byte(state))
}
