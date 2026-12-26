// Package jailed is the production network: every VM runs in Firecracker's
// jailer as a user of its own, behind the rules of package block. This side has
// no rights. It prepares files and asks the installed root helper for one of
// three things: start a slot, stop a slot, block the home's public address.
package jailed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/network"
	"github.com/RamonEspinosa/homerun/internal/network/block"
	"github.com/RamonEspinosa/homerun/internal/network/proof"
)

const (
	cgroups = "/sys/fs/cgroup/system.slice/"
	// recheck is how old our knowledge of the home's public address may be
	// when a VM starts. Providers change it now and then.
	recheck = 10 * time.Minute
)

// Network implements network.Network.
type Network struct {
	mu     sync.Mutex
	asked  time.Time // when the public address was last found out
	public func(context.Context) (netip.Addr, error)

	// block.Public and the root helper, but for tests
	known string
	ask   func(block.Request) error
}

var (
	_ network.Network   = (*Network)(nil)
	_ network.Versioned = (*Network)(nil)
)

func New() *Network { return &Network{public: proof.PublicAddress, known: block.Public, ask: ask} }

func (*Network) Name() string { return "jailed VMs behind a firewall" }

// Version implements network.Versioned. Setup puts a new file in place only if the
// helper has changed.
func (*Network) Version() string {
	info, err := os.Stat(block.Helper)
	if err != nil {
		return ""
	}
	return fmt.Sprint(info.ModTime().UnixNano(), info.Sys().(*syscall.Stat_t).Ino)
}

func (*Network) Allow(string) error { return nil }

func (*Network) Ready(context.Context) error {
	if err := Storage(); err != nil {
		return err
	}
	if _, err := os.Stat(block.Slot(1).Dir()); errors.Is(err, fs.ErrNotExist) { // as on a new drive
		return fmt.Errorf("the folders for job VMs are not in place; run `%s setup`", app.Name)
	}
	raw, err := os.ReadFile(block.Ready)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("the network block is not in place. If it does not come back within a minute or two, run `%s setup`", app.Name)
	}
	if err != nil {
		return err
	}
	if string(raw) != block.Protocol {
		return fmt.Errorf("the installed network block belongs to another version; run `%s setup`", app.Name)
	}
	have, err := os.ReadFile("/sys/fs/cgroup/cgroup.controllers")
	if err != nil {
		return errors.New("this system does not use cgroup v2, which is needed to limit job VMs")
	}
	// systemd ignores a memory limit it cannot set, as on a Raspberry Pi by default.
	if !slices.Contains(strings.Fields(string(have)), "memory") {
		return errors.New("this system cannot limit memory, which job VMs need. On a Raspberry Pi, add cgroup_enable=memory to /boot/firmware/cmdline.txt and restart it")
	}
	return nil
}

func (n *Network) Reserve(_ context.Context, id string) (network.Place, error) {
	if !block.ValidID(id) {
		return network.Place{}, fmt.Errorf("%q cannot be a VM's name", id)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if s, err := find(id); err != nil || s != 0 {
		return network.Place{}, errors.Join(err, fmt.Errorf("the VM %s exists already", id))
	}
	for s := block.Slot(1); s <= block.MaxSlots; s++ {
		ok, err := take(s, id)
		if err != nil {
			return network.Place{}, err
		}
		if ok {
			return network.Place{Dir: folder(s, id), Link: network.Link{
				Device: block.Tap,
				MAC:    fmt.Sprintf("06:00:c6:13:%02x:02", int(s)),
				Guest:  netip.PrefixFrom(s.Guest(), 30), Gateway: s.Gateway(), DNS: block.Resolvers[:2],
			}}, nil
		}
	}
	return network.Place{}, network.ErrFull
}

// take makes the VM's folder if the slot is free. The lock is for a check run
// by hand while the service runs.
func take(s block.Slot, id string) (bool, error) {
	d, err := os.Open(s.Dir())
	if err != nil {
		return false, err
	}
	defer d.Close()
	if err := syscall.Flock(int(d.Fd()), syscall.LOCK_EX); err != nil {
		return false, err
	}
	if names, err := d.Readdirnames(1); len(names) > 0 || !errors.Is(err, io.EOF) {
		return false, nil
	}
	if active(s) {
		return false, nil
	}
	// The folder gets the slot's group from its parent, so the VM's process can
	// enter it, and no other user can.
	if err := os.Mkdir(folder(s, id), 0o750); err != nil {
		return false, err
	}
	return true, os.Chmod(folder(s, id), 0o750)
}

func folder(s block.Slot, id string) string { return filepath.Join(s.Dir(), id) }

func (n *Network) Start(ctx context.Context, vm network.VM) error {
	if err := n.Ready(ctx); err != nil {
		return err
	}
	s, err := find(vm.ID)
	if err != nil {
		return err
	}
	if s == 0 {
		return fmt.Errorf("no place is reserved for the VM %s", vm.ID)
	}
	if err := n.blockPublic(ctx, vm.Public); err != nil {
		return err
	}
	dir := folder(s, vm.ID)
	// The VM's process is another user. Only it can come this far.
	for name, mode := range map[string]os.FileMode{"config.json": 0o644, "scratch.img": 0o666, "cache.img": 0o666} {
		if err := os.Chmod(filepath.Join(dir, name), mode); err != nil && !(name == "cache.img" && errors.Is(err, fs.ErrNotExist)) {
			return err
		}
	}
	if err := checkBase(filepath.Join(dir, "cache-base.img")); err != nil {
		return err
	}
	for name, from := range map[string]string{"vmlinux": vm.Kernel, "rootfs.img": vm.RootFS, "runner.img": vm.Runner} {
		if from == "" && name == "runner.img" {
			continue
		}
		if err := share(from, filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	return ask(block.Request{Do: "start", Slot: s, ID: vm.ID, MemoryMB: vm.MemoryMB,
		Seconds: int64(vm.Lifetime / time.Second), ConsoleBytes: vm.ConsoleBytes})
}

// checkBase looks at the optional disk that VMs share. It is a hard link, so a
// change of its mode here would reach every VM that uses it: that is up to the
// caller, who knows when nobody does.
func checkBase(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if p := info.Mode().Perm(); !info.Mode().IsRegular() || p&0o022 != 0 || p&0o004 == 0 {
		return fmt.Errorf("%s must be a file that everyone may read and only its owner may write, not %v", filepath.Base(path), info.Mode())
	}
	return nil
}

// share gives a VM one of the files that all use, without a copy if possible.
// The file stays ours, so the VM cannot write to it.
func share(from, to string) error {
	from, err := filepath.EvalSymlinks(from)
	if err != nil {
		return err
	}
	info, err := os.Stat(from)
	if err != nil {
		return err
	}
	if info.Mode().Perm()&0o044 != 0o044 {
		if err := os.Chmod(from, info.Mode().Perm()|0o044); err != nil {
			return err
		}
	}
	err = os.Link(from, to)
	if !errors.Is(err, syscall.EXDEV) {
		return err
	}
	// Another file system: keep one copy next to the slots. Of a runner there may be two
	// versions in use at once, so the last other copy stays.
	sharing.Lock()
	defer sharing.Unlock()
	keep := 0
	if filepath.Base(to) == "runner.img" {
		keep = 1
	}
	shared := sharedDir
	copied := filepath.Join(shared, fmt.Sprintf("%s-%d-%d", filepath.Base(from), info.Size(), info.ModTime().UnixNano()))
	if _, err := os.Stat(copied); errors.Is(err, fs.ErrNotExist) {
		old, _ := filepath.Glob(filepath.Join(shared, filepath.Base(from)+"-*"))
		slices.SortFunc(old, func(a, b string) int { return modified(a).Compare(modified(b)) })
		for _, f := range old[:max(0, len(old)-keep)] {
			_ = os.Remove(f) // VMs that use it keep it by their own link
		}
		if err := copyFile(from, copied); err != nil {
			return fmt.Errorf("copying %s: %w", filepath.Base(from), err)
		}
	}
	return os.Link(copied, to)
}

var (
	sharing   sync.Mutex // held while a copy is made or linked
	sharedDir = filepath.Join(block.State, "images")
)

func modified(path string) time.Time {
	info, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return info.ModTime()
}

func copyFile(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.CreateTemp(filepath.Dir(to), ".new-*")
	if err != nil {
		return err
	}
	defer os.Remove(out.Name())
	_, err = io.Copy(out, in)
	if err = errors.Join(err, out.Chmod(0o644), out.Sync(), out.Close()); err != nil {
		return err
	}
	return os.Rename(out.Name(), to)
}

// blockPublic keeps the home's public address in the block list. A check brings
// the one it found out just now, because this machine may have joined another
// network. For other VMs it is looked up now and then.
func (n *Network) blockPublic(ctx context.Context, a netip.Addr) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if age := time.Since(n.asked); !a.IsValid() && age >= 0 && age < recheck {
		return nil
	}
	known, readErr := os.ReadFile(n.known)
	if !a.IsValid() {
		var err error
		if a, err = n.public(ctx); err != nil {
			if readErr == nil {
				return nil // the last one is still blocked; ask again next time
			}
			return fmt.Errorf("jobs must not reach this home's public address, but it could not be found out: %w", err)
		}
	}
	if string(known) != a.String() {
		if err := n.ask(block.Request{Do: "public", Address: a.String()}); err != nil {
			return fmt.Errorf("blocking this home's public address: %w", err)
		}
	}
	n.asked = time.Now().Round(0) // the wall clock, which goes on while the machine sleeps
	return nil
}

// Wait watches the unit's cgroup, which systemd deletes when the last process
// is gone.
func (n *Network) Wait(ctx context.Context, id string) error {
	s, err := find(id)
	if err != nil {
		return err
	}
	for s != 0 && active(s) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	return ctx.Err()
}

func active(s block.Slot) bool {
	raw, err := os.ReadFile(cgroups + s.Unit() + "/cgroup.events")
	return err == nil && !strings.Contains(string(raw), "populated 0")
}

func (n *Network) Remove(_ context.Context, id string) error {
	s, err := find(id)
	if err != nil || s == 0 {
		return err
	}
	dir := folder(s, id)
	// Start makes this link just before it asks for the VM.
	if _, err := os.Lstat(filepath.Join(dir, "vmlinux")); err == nil || active(s) {
		if err := ask(block.Request{Do: "stop", Slot: s}); err != nil {
			return err
		}
	}
	return os.RemoveAll(dir)
}

func (n *Network) List(context.Context) ([]string, error) {
	var out []string
	err := each(func(_ block.Slot, id string) { out = append(out, id) })
	return out, err
}

// MemoryUsed is what the VM takes now, in MB, without disk buffers: the kernel
// counts those as available.
func (n *Network) MemoryUsed(id string) int {
	s, err := find(id)
	if err != nil || s == 0 {
		return 0
	}
	raw, _ := os.ReadFile(cgroups + s.Unit() + "/memory.stat")
	for line := range strings.Lines(string(raw)) {
		if n, ok := strings.CutPrefix(line, "anon "); ok {
			b, _ := strconv.ParseInt(strings.TrimSpace(n), 10, 64)
			return int(b >> 20)
		}
	}
	return 0
}

func find(id string) (found block.Slot, err error) {
	err = each(func(s block.Slot, x string) {
		if x == id {
			found = s
		}
	})
	return found, err
}

func each(f func(block.Slot, string)) error {
	for s := block.Slot(1); s <= block.MaxSlots; s++ {
		all, err := os.ReadDir(s.Dir())
		if errors.Is(err, fs.ErrNotExist) {
			return nil // not installed
		}
		if err != nil {
			return err
		}
		for _, x := range all {
			f(s, x.Name())
		}
	}
	return nil
}

// ask sends one request to the root helper. It does not stop half-way: nobody
// would know then what became of the VM.
func ask(q block.Request) error {
	conn, err := net.DialTimeout("unix", block.Socket, 5*time.Second)
	if err != nil {
		return fmt.Errorf("the root part does not answer; run `%s setup`: %w", app.Name, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(90 * time.Second))
	var r block.Reply
	if err := json.NewEncoder(conn).Encode(q); err != nil {
		return err
	}
	if err := json.NewDecoder(conn).Decode(&r); err != nil {
		return fmt.Errorf("the root part gave no answer: %w", err)
	}
	if r.Error != "" {
		return errors.New(r.Error)
	}
	return nil
}
