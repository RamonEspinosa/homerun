package jailed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/cache"
	"github.com/RamonEspinosa/homerun/internal/network"
	"github.com/RamonEspinosa/homerun/internal/network/block"
	"github.com/RamonEspinosa/homerun/internal/runner"
)

const inside = block.TestWorld

// withCaches takes two jobs through the real cache: Start must accept what it
// prepares, and what a running VM gets later must be as safe.
func withCaches(t *testing.T, n *Network, vm network.VM) {
	ctx := t.Context()
	dir := block.State + "/caches" // on the slots' file system, as in the service
	must(t, os.Mkdir(dir, 0o700))
	c, err := cache.Open(cache.Options{Dir: dir, LimitMB: 100, DiskMB: 1, Log: slog.New(slog.DiscardHandler),
		Trusted: func(context.Context, runner.Job) error { return nil }})
	must(t, err)
	defer c.Close()
	j := runner.Job{Repo: "o/r", Workflow: "o/r/.github/workflows/ci.yml@refs/heads/main", Name: "check", Event: "push", Run: 1, Result: "succeeded"}
	for round := range 2 {
		vm.ID = fmt.Sprint("cache-", round)
		p, err := n.Reserve(ctx, vm.ID)
		must(t, err)
		must(t, os.WriteFile(p.Dir+"/config.json", nil, 0o600))
		must(t, os.WriteFile(p.Dir+"/scratch.img", nil, 0o600))
		must(t, c.Placeholders(p.Dir))
		must(t, n.Start(ctx, vm))
		d, err := c.Attach(ctx, vm.ID, "o/r", p.Dir, j)
		must(t, err)
		if (d.BaseSize > 0) != (round == 1) {
			t.Errorf("round %d: %+v", round, d)
		}
		must(t, checkBase(p.Dir+"/cache-base.img"))
		if i, err := os.Stat(p.Dir + "/cache.img"); err != nil || i.Mode() != 0o666 || i.Size() != d.Size {
			t.Errorf("the VM cannot write to its disk: %v %v", i, err)
		}
		must(t, c.Collect(vm.ID, p.Dir, round == 0))
		c.JobEnded(vm.ID, j)
		must(t, n.Remove(ctx, vm.ID))
		for end := time.Now().Add(10 * time.Second); round == 0; time.Sleep(10 * time.Millisecond) {
			if found, _ := filepath.Glob(dir + "/disks/*/*.json"); len(found) == 1 {
				break
			}
			if time.Now().After(end) {
				t.Fatal("the cache was not kept")
			}
		}
	}
}

// The paths are fixed, so the test runs in a mount namespace of its own.
func TestNetwork(t *testing.T) {
	if os.Getenv(inside) != "" {
		inWorld(t)
		return
	}
	cmd := exec.Command("/proc/self/exe", "-test.run=^TestNetwork$", "-test.v")
	cmd.Env = append(os.Environ(), inside+"=1")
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

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func inWorld(t *testing.T) {
	ctx := context.Background()
	n := New()
	n.public = func(context.Context) (netip.Addr, error) { return netip.Addr{}, errors.New("no answer") }
	for _, d := range []string{"/run", "/var/lib", "/sys/fs/cgroup", "/tmp"} {
		must(t, syscall.Mount("none", d, "tmpfs", 0, ""))
	}
	if n.Ready(ctx) == nil {
		t.Error("ready without an installation")
	}
	if ids, err := n.List(ctx); err != nil || len(ids) != 0 {
		t.Error(ids, err)
	}
	for s := block.Slot(1); s <= block.MaxSlots; s++ {
		must(t, os.MkdirAll(s.Dir(), 0o750))
	}
	must(t, os.MkdirAll(block.State+"/images", 0o755))
	must(t, os.MkdirAll(block.Run, 0o755))
	must(t, os.MkdirAll("/sys/fs/cgroup", 0o755))
	must(t, os.WriteFile("/sys/fs/cgroup/cgroup.controllers", []byte("cpu io pids\n"), 0o644))
	must(t, os.WriteFile(block.Ready, []byte("0"), 0o644))
	if n.Ready(ctx) == nil {
		t.Error("ready with the wrong version")
	}
	must(t, os.WriteFile(block.Ready, []byte(block.Protocol), 0o644))
	if n.Ready(ctx) == nil {
		t.Error("ready although no memory limit would work")
	}
	must(t, os.WriteFile("/sys/fs/cgroup/cgroup.controllers", []byte("cpu io memory pids\n"), 0o644))
	must(t, n.Ready(ctx))
	must(t, os.WriteFile(block.NoDrive, nil, 0o644))
	if err := n.Ready(ctx); err == nil || !strings.Contains(err.Error(), "Connect it again") {
		t.Error("ready without its drive:", err)
	}
	must(t, os.Remove(block.NoDrive))
	// A new drive, mounted over it.
	must(t, syscall.Mount("none", block.State, "tmpfs", 0, ""))
	if err := n.Ready(ctx); err == nil || !strings.Contains(err.Error(), "run `homerun setup`") {
		t.Error("ready on an empty drive:", err)
	}
	must(t, os.MkdirAll(block.Slot(1).Dir(), 0o750))
	must(t, n.Ready(ctx))
	must(t, syscall.Unmount(block.State, 0))

	// A stand-in for the root helper and systemd.
	var asked []block.Request
	l, err := net.Listen("unix", block.Socket)
	must(t, err)
	cgroup := func(s block.Slot) string { return cgroups + s.Unit() }
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			var q block.Request
			_ = json.NewDecoder(c).Decode(&q)
			asked = append(asked, q)
			var r block.Reply
			switch q.Do {
			case "start":
				_ = os.MkdirAll(cgroup(q.Slot), 0o755)
				_ = os.WriteFile(cgroup(q.Slot)+"/cgroup.events", []byte("populated 1\nfrozen 0\n"), 0o644)
				_ = os.WriteFile(cgroup(q.Slot)+"/memory.stat", []byte("anon 7340032\nfile 9999999\nanon_thp 0\n"), 0o644)
			case "stop":
				_ = os.RemoveAll(cgroup(q.Slot))
			case "public":
				_ = os.WriteFile(block.Public, []byte(q.Address), 0o644)
			}
			if q.ID == "bad" {
				r.Error = "it broke"
			}
			_ = json.NewEncoder(c).Encode(r)
			c.Close()
		}
	}()

	for _, id := range []string{"", "../x", "a/b", "UPPER", "a-very-long-name-that-is-refused", "-x"} {
		if _, err := n.Reserve(ctx, id); err == nil {
			t.Errorf("the name %q was accepted", id)
		}
	}
	p, err := n.Reserve(ctx, "one")
	must(t, err)
	if p.Link.Guest.String() != "198.19.1.2/30" || p.Link.Gateway.String() != "198.19.1.1" || len(p.Link.DNS) != 2 {
		t.Error(p)
	}
	if _, err := n.Reserve(ctx, "one"); err == nil {
		t.Error("the same VM was reserved twice")
	}
	// The kernel is on another file system than the slots, the disk is not.
	kernel, disk := "/tmp/vmlinux", block.State+"/disk"
	must(t, os.WriteFile(kernel, []byte("kernel"), 0o600))
	must(t, os.WriteFile(disk, []byte("disk"), 0o600))
	files := func(dir string) {
		for _, f := range []string{"config.json", "scratch.img"} {
			must(t, os.WriteFile(filepath.Join(dir, f), nil, 0o600))
		}
	}
	files(p.Dir)
	vm := network.VM{ID: "one", Kernel: kernel, RootFS: disk, MemoryMB: 1024, Lifetime: time.Hour, ConsoleBytes: 5}
	if err := n.Start(ctx, vm); err == nil || len(asked) != 0 {
		t.Error("a VM started although the public address was never known")
	}
	n.public = func(context.Context) (netip.Addr, error) { return netip.MustParseAddr("45.67.89.10"), nil }
	must(t, n.Remove(ctx, "one"))
	p, err = n.Reserve(ctx, "one")
	must(t, err)
	files(p.Dir)
	// The base of the cache is shared, so Start must take or refuse it as it is.
	base := block.State + "/base"
	must(t, os.WriteFile(base, []byte("base"), 0o600))
	must(t, os.Link(base, p.Dir+"/cache-base.img"))
	for _, mode := range []os.FileMode{0o600, 0o666, 0o664} {
		must(t, os.Chmod(base, mode))
		if err := n.Start(ctx, vm); err == nil || !strings.Contains(err.Error(), "cache-base.img") {
			t.Errorf("a base with mode %v: %v", mode, err)
		}
		if i, _ := os.Stat(base); i.Mode() != mode {
			t.Errorf("the shared base was changed to %v", i.Mode())
		}
	}
	must(t, os.Chmod(base, 0o644))
	asked = nil // the public address was told to the helper before
	must(t, os.Remove(block.Public))
	n.asked = time.Time{}
	must(t, n.Start(ctx, vm))
	if i, _ := os.Stat(base); i.Mode() != 0o644 {
		t.Errorf("the shared base was changed to %v", i.Mode())
	}
	want := []block.Request{{Do: "public", Address: "45.67.89.10"},
		{Do: "start", Slot: 1, ID: "one", MemoryMB: 1024, Seconds: 3600, ConsoleBytes: 5}}
	if !slices.Equal(asked, want) {
		t.Errorf("asked %+v", asked)
	}
	for f, mode := range map[string]os.FileMode{"config.json": 0o644, "scratch.img": 0o666, "vmlinux": 0o644, "rootfs.img": 0o644} {
		if i, err := os.Stat(filepath.Join(p.Dir, f)); err != nil || i.Mode() != mode {
			t.Errorf("%s: %v %v", f, i, err)
		}
	}
	if got := n.MemoryUsed("one"); got != 7 {
		t.Error("memory:", got)
	}

	two, err := n.Reserve(ctx, "two")
	must(t, err)
	if two.Link.Guest == p.Link.Guest {
		t.Error("two VMs share a slot")
	}
	again := New() // as after a restart of the service
	if ids, _ := again.List(ctx); !slices.Equal(ids, []string{"one", "two"}) {
		t.Error(ids)
	}
	short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	if err := again.Wait(short, "one"); !errors.Is(err, context.DeadlineExceeded) {
		t.Error("did not wait for a running VM:", err)
	}
	cancel()
	must(t, again.Wait(ctx, "two"))
	must(t, again.Wait(ctx, "never"))
	for range 2 {
		must(t, again.Remove(ctx, "one"))
		must(t, again.Remove(ctx, "two"))
	}
	if ids, _ := n.List(ctx); len(ids) != 0 {
		t.Error(ids)
	}
	if active(1) {
		t.Error("the VM still runs")
	}
	if raw, err := os.ReadFile(base); err != nil || string(raw) != "base" {
		t.Error("the shared base is gone")
	}
	if raw, err := os.ReadFile(disk); err != nil || string(raw) != "disk" {
		t.Error("the shared disk is gone")
	}

	withCaches(t, n, vm)

	// A failed start says why, and its slot can be freed.
	p, err = n.Reserve(ctx, "bad")
	must(t, err)
	files(p.Dir)
	vm.ID = "bad"
	if err := n.Start(ctx, vm); err == nil || err.Error() != "it broke" {
		t.Error(err)
	}
	must(t, n.Remove(ctx, "bad"))

	for i := range block.MaxSlots {
		_, err := n.Reserve(ctx, "x"+string(rune('a'+i%26))+string(rune('a'+i/26)))
		must(t, err)
	}
	if _, err := n.Reserve(ctx, "extra"); !errors.Is(err, network.ErrFull) {
		t.Error(err)
	}
}
