//go:build linux

// Package root is everything that runs as root after setup. It uses only the
// standard library, and takes no path or command from anyone.
package root

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/network/block"
)

const ipForward = "/proc/sys/net/ipv4/ip_forward"

var (
	// forwarding notes that we turned packet forwarding on.
	forwarding = block.Run + "/forwarding"
	// drill leaves out the block, for test/drill.sh. Only root can create it,
	// and it is gone after a reboot.
	drill = block.Run + "/drill-without-block"
)

func run(stdin, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.Stdin = strings.NewReader(stdin)
	var errOut bytes.Buffer
	cmd.Stderr = &errOut
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%s %s: %w: %.500s", name, strings.Join(args, " "), err, strings.TrimSpace(errOut.String()))
	}
	return string(out), nil
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// lock keeps two changes to the machine's rules apart.
func lock() (unlock func(), err error) {
	if err := os.MkdirAll(block.Run, 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(block.Run+"/lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

// NetUp loads the machine's rules, or replaces them with fresh ones in a single
// step. It runs at boot, before each VM and when the public address changes.
func NetUp() (err error) {
	unlock, err := lock()
	if err != nil {
		return err
	}
	defer unlock()
	defer func() {
		if err != nil {
			_ = os.Remove(block.Ready)
		}
	}()
	r, err := rules()
	if err != nil {
		return err
	}
	on, err := os.ReadFile(ipForward)
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(on)) == "0" {
		if err := os.WriteFile(forwarding, nil, 0o644); err != nil {
			return err
		}
	}
	r.Guard = exists(forwarding)
	if !r.Public.IsValid() { // so that the service sees that it must tell it again
		if err := os.Remove(block.Public); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if _, err := run(r.Machine(), "nft", "-f", "-"); err != nil {
		return err
	}
	if r.Guard { // only now that the guard is in place
		if err := os.WriteFile(ipForward, []byte("1"), 0o644); err != nil {
			return err
		}
	}
	if err := acceptMarked(); err != nil {
		return err
	}
	return os.WriteFile(block.Ready, []byte(block.Protocol), 0o644)
}

// NetDown removes all that NetUp did.
func NetDown() error {
	unlock, err := lock()
	if err != nil {
		return err
	}
	defer unlock()
	_ = os.Remove(block.Ready)
	chains, chainsErr := iptablesRules()
	for _, chain := range []string{"DOCKER-USER", "FORWARD"} {
		if !strings.Contains(chains, "-A "+chain+" ") {
			continue
		}
		for { // until none of ours is left
			if _, err := run("", "iptables", append([]string{"-w", "-D", chain}, marked...)...); err != nil {
				break
			}
		}
	}
	_, err = run("table "+block.Table+"\ndelete table "+block.Table+"\n", "nft", "-f", "-")
	if chainsErr != nil { // then it is not known whether Docker needs forwarding
		return errors.Join(err, fmt.Errorf("looking for our iptables rule: %w", chainsErr))
	}
	if exists(forwarding) {
		// Docker needs forwarding too, and may have been installed since.
		if !strings.Contains(chains, "-N DOCKER-USER") {
			err = errors.Join(err, os.WriteFile(ipForward, []byte("0"), 0o644))
		}
		err = errors.Join(err, os.Remove(forwarding))
	}
	return err
}

// Describe says what NetUp and VM do to the network, for the dry run. It needs
// no rights and changes nothing.
func Describe() string {
	var b strings.Builder
	r, err := rules()
	if err != nil {
		fmt.Fprintf(&b, "(this machine's own routes would be added to the list: %v)\n", err)
	}
	on, _ := os.ReadFile(ipForward)
	if r.Guard = strings.TrimSpace(string(on)) == "0"; r.Guard {
		b.WriteString("echo 1 > " + ipForward + "    # after the rules, which keep others from using it\n")
	}
	fmt.Fprintf(&b, "iptables -I DOCKER-USER 1 %s\n", quoted(marked))
	b.WriteString("    # the only rule outside our own table. In FORWARD instead if there is no Docker but\n")
	b.WriteString("    # something else that drops forwarded packets, such as ufw; else nowhere\n")
	b.WriteString("nft -f - <<EOF    # replaces only our own table, in one step\n" + r.Machine() + "EOF\n\n")
	b.WriteString("And for each job VM, here number 1, until it ends:\n\n")
	for _, c := range linkCommands(1, r) {
		b.WriteString(quoted(c.args))
		if c.stdin != "" {
			b.WriteString(" <<EOF\n" + c.stdin + "EOF")
		}
		b.WriteString("\n")
	}
	return b.String()
}

func quoted(args []string) string {
	out := make([]string, len(args))
	for i, a := range args {
		if out[i] = a; strings.Contains(a, " ") {
			out[i] = "'" + a + "'"
		}
	}
	return strings.Join(out, " ")
}

func rules() (block.Rules, error) {
	r := block.Rules{Open: exists(drill)}
	out, err := run("", "ip", "-j", "-4", "route", "show", "table", "all", "type", "unicast")
	if err != nil {
		return r, err
	}
	var routes []struct{ Dst, Dev string }
	if err := json.Unmarshal([]byte(out), &routes); err != nil {
		return r, fmt.Errorf("reading the routes: %w", err)
	}
	for _, x := range routes {
		if x.Dst == "default" || strings.HasPrefix(x.Dev, app.Name) {
			continue
		}
		p, err := netip.ParsePrefix(x.Dst)
		if err != nil {
			a, err := netip.ParseAddr(x.Dst)
			if err != nil {
				return r, fmt.Errorf("reading the routes: %w", err)
			}
			p = netip.PrefixFrom(a, a.BitLen())
		}
		r.Routes = append(r.Routes, p)
	}
	raw, err := os.ReadFile(block.Public)
	if errors.Is(err, fs.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	// A power cut can leave this file empty. That must not keep the rest of the
	// block from loading: no VM starts before the address is known again.
	r.Public, _ = netip.ParseAddr(string(raw))
	return r, nil
}

// writePublic never leaves half an address behind.
func writePublic(a netip.Addr) error {
	f, err := os.CreateTemp(block.State, ".public-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(a.String())
	if err := errors.Join(err, f.Chmod(0o644), f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), block.Public)
}

// marked is the one rule we add outside our own table. Docker and ufw drop
// forwarded packets they do not know, and nothing in another table can overrule
// that. Docker offers the chain DOCKER-USER for this and never empties it.
var marked = []string{"-m", "mark", "--mark", block.Mark + "/" + block.Mark, "-m", "comment", "--comment",
	app.Name + ": already checked in its own table", "-j", "ACCEPT"}

// iptablesRules is empty without iptables: then there is no Docker or ufw either.
func iptablesRules() (string, error) {
	out, err := run("", "iptables", "-w", "-S")
	if errors.Is(err, exec.ErrNotFound) {
		return "", nil
	}
	return out, err
}

func acceptMarked() error {
	// Without an answer nothing is added. If something drops packets then, VMs
	// have no internet and the proof fails.
	have, _ := iptablesRules()
	chain := ""
	switch {
	case strings.Contains(have, "-N DOCKER-USER"):
		chain = "DOCKER-USER"
	case strings.Contains(have, "-P FORWARD DROP"), strings.Contains(have, "-A FORWARD "):
		chain = "FORWARD"
	default:
		return nil
	}
	if _, err := run("", "iptables", append([]string{"-w", "-C", chain}, marked...)...); err == nil {
		return nil
	}
	_, err := run("", "iptables", append([]string{"-w", "-I", chain, "1"}, marked...)...)
	return err
}
