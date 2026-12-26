//go:build linux

// Package rootless is a network for TESTING ONLY. It needs no root: each VM
// gets a private network namespace whose only way out is slirp4netns, behind
// nftables rules in that namespace.
//
// It is weaker than the production version: Firecracker runs without jailer as
// the service's own user, so a job that broke out of its VM would be that user.
// It therefore serves only repos that were named for the test.
package rootless

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/RamonEspinosa/homerun/internal/network"
	"github.com/RamonEspinosa/homerun/internal/network/proof"
)

//go:embed start.sh
var startScript string

//go:embed in.sh
var insideScript string

// Every VM has a namespace of its own, so all can use the same addresses.
var link = network.Link{
	Device:  "fc0",
	Guest:   netip.MustParsePrefix("10.200.0.2/30"),
	Gateway: netip.MustParseAddr("10.200.0.1"),
	DNS:     []netip.Addr{netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("8.8.8.8")},
}

type Network struct {
	dir   string
	slirp func() (string, error)
	repos []string
	// rules is always the function of that name, except in this package's own
	// test, which shows that the proof notices missing rules.
	rules func(blocked []string) string
}

// New returns the network. It keeps its files in dir, finds slirp4netns with
// slirp, and serves only the named repos.
func New(dir string, slirp func() (string, error), repos []string) *Network {
	return &Network{dir: dir, slirp: slirp, repos: repos, rules: rules}
}

func (n *Network) Name() string {
	return "TEST network without root, only for " + strings.Join(n.repos, ", ")
}

func (n *Network) Allow(target string) error {
	if !strings.Contains(target, "/") {
		return fmt.Errorf("the test network serves single repos only, not all of %s", target)
	}
	if slices.ContainsFunc(n.repos, func(r string) bool { return strings.EqualFold(r, target) }) {
		return nil
	}
	return fmt.Errorf("%s was not named for the test network, which is not safe enough for other repos", target)
}

func (n *Network) Ready(context.Context) error {
	for _, name := range []string{"sh", "unshare", "ip", "nft"} {
		if err := find(name); err != nil {
			return err
		}
	}
	for _, dev := range []string{"/dev/kvm", "/dev/net/tun"} {
		f, err := os.OpenFile(dev, os.O_RDWR, 0)
		if err != nil {
			return fmt.Errorf("job VMs need %s: %w", dev, err)
		}
		f.Close()
	}
	_, err := n.slirp()
	return err
}

const path = "/usr/sbin:/usr/bin:/sbin:/bin"

func find(name string) error {
	for dir := range strings.SplitSeq(path, ":") {
		if _, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
			return nil
		}
	}
	return fmt.Errorf("the program %q is missing", name)
}

var idRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,19}$`)

func (n *Network) place(id string) string { return filepath.Join(n.dir, id) }

func (n *Network) Reserve(_ context.Context, id string) (network.Place, error) {
	if !idRE.MatchString(id) {
		return network.Place{}, fmt.Errorf("%q cannot name a VM", id)
	}
	if err := os.MkdirAll(n.dir, 0o700); err != nil {
		return network.Place{}, err
	}
	if err := os.Mkdir(n.place(id), 0o700); err != nil {
		return network.Place{}, err
	}
	dir := filepath.Join(n.place(id), "vm")
	return network.Place{Dir: dir, Link: link}, os.Mkdir(dir, 0o700)
}

func (n *Network) Start(ctx context.Context, vm network.VM) error {
	if err := n.Ready(ctx); err != nil {
		return err
	}
	slirp, err := n.slirp()
	if err != nil {
		return err
	}
	blocked, err := blocked(ctx, vm.Public)
	if err != nil {
		return err
	}
	place := n.place(vm.ID)
	dir := filepath.Join(place, "vm")
	if err := os.WriteFile(filepath.Join(place, "rules"), []byte(n.rules(blocked)), 0o600); err != nil {
		return err
	}
	// In a jail, the folder appears as "box".
	files := map[string]string{"vmlinux": vm.Kernel, "rootfs.img": vm.RootFS, "box": "."}
	if vm.Runner != "" {
		files["runner.img"] = vm.Runner
	}
	for name, target := range files {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	logFile, err := os.Create(filepath.Join(place, "start.log"))
	if err != nil {
		return err
	}
	defer logFile.Close()
	cmd := exec.Command("/bin/sh", "-c", startScript, "sh", dir, strconv.FormatInt(vm.ConsoleBytes, 10),
		strconv.Itoa(max(1, int(vm.Lifetime.Seconds()))), insideScript, slirp, vm.Firecracker)
	cmd.Env = []string{"PATH=" + path, "LC_ALL=C"} // nothing of the service's own
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	// Low priority: whatever else the machine does comes first.
	_ = syscall.Setpriority(syscall.PRIO_PGRP, cmd.Process.Pid, 10)
	go func() { _ = cmd.Wait() }() // else it stays a zombie
	for deadline := time.Now().Add(30 * time.Second); ; {
		if _, err := os.Stat(filepath.Join(dir, "v.sock")); err == nil {
			return nil
		}
		// Its own note of itself may not be there yet, so ask the kernel.
		if syscall.Kill(-cmd.Process.Pid, 0) != nil || time.Now().After(deadline) {
			var out bytes.Buffer
			for _, name := range []string{filepath.Join(place, "start.log"), filepath.Join(dir, "console.log")} {
				raw, _ := os.ReadFile(name)
				out.Write(raw[:min(len(raw), 2000)])
			}
			return fmt.Errorf("the VM did not start: %s", strings.TrimSpace(out.String()))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func (n *Network) Wait(ctx context.Context, id string) error {
	for ctx.Err() == nil && n.group(id) != 0 {
		select {
		case <-ctx.Done():
		case <-time.After(200 * time.Millisecond):
		}
	}
	return ctx.Err()
}

func (n *Network) Remove(ctx context.Context, id string) error {
	if !idRE.MatchString(id) {
		return fmt.Errorf("%q cannot name a VM", id)
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	for g := n.group(id); g != 0; g = n.group(id) {
		if err := syscall.Kill(-g, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the VM's processes do not end: %w", ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
	return os.RemoveAll(n.place(id))
}

func (n *Network) List(context.Context) ([]string, error) {
	entries, err := os.ReadDir(n.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() && idRE.MatchString(e.Name()) {
			out = append(out, e.Name())
		}
	}
	return out, err
}

// blocked lists the forbidden ranges and this machine's own addresses. public is
// looked up if it is not given.
func blocked(ctx context.Context, public netip.Addr) ([]string, error) {
	var out []string
	for _, p := range network.Forbidden {
		out = append(out, p.String())
	}
	own, err := network.HostAddresses()
	if err != nil {
		return nil, err
	}
	if !public.IsValid() {
		if public, err = proof.PublicAddress(ctx); err != nil {
			return nil, err
		}
	}
	for _, ip := range append(own, public) {
		covered := slices.ContainsFunc(network.Forbidden, func(p netip.Prefix) bool { return p.Contains(ip) })
		if ip.Is4() && !covered && !slices.Contains(out, ip.String()) {
			out = append(out, ip.String())
		}
	}
	return out, nil
}

func rules(blocked []string) string {
	guest := link.Guest.Addr().String()
	return `table ip vm {
  set blocked {
    type ipv4_addr
    flags interval
    elements = { ` + strings.Join(blocked, ", ") + ` }
  }
  chain input {
    type filter hook input priority 0; policy accept;
    iifname "fc0" drop
  }
  chain forward {
    type filter hook forward priority 0; policy drop;
    iifname "slirp0" oifname "fc0" ct state established,related accept
    iifname "fc0" oifname "slirp0" ip saddr ` + guest + ` ip daddr != @blocked accept
  }
  chain postrouting {
    type nat hook postrouting priority 100;
    oifname "slirp0" masquerade
  }
}
table ip6 vm {
  chain input { type filter hook input priority 0; policy drop; }
  chain forward { type filter hook forward priority 0; policy drop; }
  chain output { type filter hook output priority 0; policy drop; }
}
`
}

var _ network.Network = (*Network)(nil)
