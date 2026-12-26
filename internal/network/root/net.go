//go:build linux

// Package root is everything that runs as root after setup. It uses only the
// standard library, and takes no path or command from anyone.
package root

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/network/block"
)

const (
	ipForward = "/proc/sys/net/ipv4/ip_forward"
	// redirects changes by itself with ipForward.
	redirects = "/proc/sys/net/ipv4/conf/all/accept_redirects"
)

var (
	// forwarding notes that we turned packet forwarding on, and how the machine
	// was before.
	forwarding = block.Run + "/forwarding"
	// running is locked by each VM as long as it runs, however it ends.
	running = block.Run + "/running"
	// loaded is how nft lists our table right after it was loaded.
	loaded = block.Run + "/loaded"
	// drill leaves out the block, for test/drill.sh. Only root can create it,
	// and it is gone after a reboot.
	drill = block.Run + "/drill-without-block"
)

func run(stdin, name string, args ...string) (string, error) {
	limit := 20 * time.Second // others may wait for the lock meanwhile
	if strings.HasPrefix(name, "systemctl") || strings.HasPrefix(name, "systemd-") {
		limit = 5 * time.Minute // units have limits of their own
	}
	return runFor(limit, stdin, name, args...)
}

func runFor(limit time.Duration, stdin, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = time.Second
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
// step. It runs at boot, when the public address changes and after each VM.
func NetUp() error {
	unlock, err := lock()
	if err != nil {
		return err
	}
	defer unlock()
	_, err = load(vmsRun())
	return err
}

// netUpFor is NetUp for a VM that starts. The rules are also for its namespace. The
// VM counts as running until release is called or this process ends.
func netUpFor() (r block.Rules, release func(), err error) {
	unlock, err := lock()
	if err != nil {
		return r, nil, err
	}
	defer unlock()
	f, err := os.OpenFile(running, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return r, nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH); err != nil {
		f.Close()
		return r, nil, err
	}
	if r, err = load(true); err != nil {
		f.Close()
		return r, nil, err
	}
	return r, func() { f.Close() }, nil
}

// VMEnded runs after a VM's process is gone, however it ended. Nothing else would
// try again soon, so it does.
func VMEnded(s block.Slot) (err error) {
	if !s.Valid() {
		return errors.New("no such slot")
	}
	_, _ = run("", "ip", "link", "delete", s.Device()) // or it would still count as running
	for try := range 3 {
		if try > 0 {
			time.Sleep(time.Second)
		}
		if err = NetUp(); err == nil {
			return nil
		}
	}
	return err
}

// vmsRun needs the lock. A VM that an older helper started holds no lock of its own,
// but has a device.
func vmsRun() bool {
	f, err := os.OpenFile(running, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return true
	}
	defer f.Close()
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return true
	}
	all, err := net.Interfaces()
	return err != nil || slices.ContainsFunc(all, func(i net.Interface) bool { return strings.HasPrefix(i.Name, app.Name) })
}

// watch looks after the machine's rules while a VM runs.
type watch struct {
	failed int       // how many times in a row they could not be loaded
	since  time.Time // when they could last be looked at, if that fails now
	looks  int
}

// blindFor is how long a VM goes on if nobody can tell whether the rules are there.
// nft shares the VM's limits on memory, and a busy VM can slow it down.
var blindFor = time.Minute

// look loads the rules again if another program removed or changed them. After an
// error the VM must end. A failure that passes is no error.
func (w *watch) look() error {
	w.looks++
	// Without the lock, because nft can be slow here, and other VMs need the lock.
	ok, err := intact()
	if err != nil {
		return w.blind(err)
	}
	if ok && w.looks%10 != 0 {
		w.since, w.failed = time.Time{}, 0
		return nil
	}
	unlock, err := lock()
	if err != nil {
		return w.blind(err)
	}
	defer unlock()
	if ok, err = intact(); err != nil { // another VM may have loaded them just now
		return w.blind(err)
	}
	w.since = time.Time{}
	if ok {
		w.failed = 0
		// Docker or ufw may have started again, and dropped our one rule there. VMs
		// have no internet without it, so this protects nothing and may fail.
		_ = acceptMarked()
		return nil
	}
	if _, err := load(true); err != nil {
		fmt.Fprintln(os.Stderr, "loading the firewall rules for job VMs again:", err)
		if w.failed++; w.failed >= 3 {
			return fmt.Errorf("the network block was gone and could not be loaded again: %w", err)
		}
		return nil
	}
	w.failed = 0
	fmt.Fprintln(os.Stderr, block.LoadedAgain)
	return nil
}

func (w *watch) blind(err error) error {
	if w.since.IsZero() {
		w.since = time.Now()
	}
	if time.Since(w.since) < blindFor {
		return nil
	}
	return fmt.Errorf("it could not be seen whether the network block is there: %w", err)
}

// listed is our table as nft shows it, without what changes by itself: who has how
// many connections.
func listed() (string, error) {
	table := strings.Fields(block.Table)
	out, err := runFor(5*time.Second, "", "nft", append([]string{"--stateless", "--terse", "list", "table"}, table...)...)
	if err != nil || !strings.Contains(out, "set blocked {") { // as in a drill
		return out, err
	}
	set, err := runFor(5*time.Second, "", "nft", append(append([]string{"list", "set"}, table...), "blocked")...)
	return out + set, err
}

// tableWhole reports whether our table is as it was loaded. An error means that
// this is not known.
func tableWhole() (bool, error) {
	want, err := os.ReadFile(loaded)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	have, err := listed()
	if err == nil {
		return have == string(want), nil
	}
	// Is it gone, or did nft not work?
	all, listErr := runFor(5*time.Second, "", "nft", "list", "tables")
	if listErr == nil && !slices.Contains(strings.Split(all, "\n"), "table "+block.Table) {
		return false, nil
	}
	return false, errors.Join(err, listErr)
}

// intact also reports a load that stopped half-way: Ready is its last step.
func intact() (bool, error) {
	if raw, err := os.ReadFile(block.Ready); err != nil || string(raw) != block.Protocol {
		return false, nil
	}
	if exists(forwarding) {
		if on, err := os.ReadFile(ipForward); err != nil || strings.TrimSpace(string(on)) == "0" {
			return false, err
		}
	}
	return tableWhole()
}

// load needs the lock. This machine forwards packets for VMs only while there are
// any, if it did not before: without VMs, nobody would notice that the guard is gone.
func load(vms bool) (r block.Rules, err error) {
	var unknown error // whether others need the forwarding; the block itself is whole then
	defer func() {
		if err == nil {
			err = unknown
			return
		}
		_ = os.Remove(block.Ready)
		// Without the guard, nothing may be forwarded. If only nft did not work, it
		// is still there, and other VMs need the forwarding.
		if whole, blind := tableWhole(); exists(forwarding) && !whole && blind == nil {
			if needed, blind := othersForward(); !needed || blind != nil {
				err = errors.Join(err, stopForwarding()) // the note stays, for the next try
			}
		}
	}()
	if !vms && exists(forwarding) { // first, so that a failure with the rules does not keep it on
		var needed bool
		if needed, unknown = othersForward(); unknown == nil && !needed {
			if err := errors.Join(stopForwarding(), os.Remove(forwarding)); err != nil {
				return r, err
			}
		}
	}
	if r, err = rules(); err != nil {
		return r, err
	}
	on, err := os.ReadFile(ipForward)
	if err != nil {
		return r, err
	}
	if vms && !exists(forwarding) && strings.TrimSpace(string(on)) == "0" {
		if err := noteForwarding(); err != nil {
			return r, err
		}
	}
	r.Guard = exists(forwarding)
	if !r.Public.IsValid() { // so that the service sees that it must tell it again
		if err := os.Remove(block.Public); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return r, err
		}
	}
	if _, err := run(r.Machine(), "nft", "-f", "-"); err != nil {
		return r, err
	}
	now, err := listed()
	if err != nil {
		return r, err
	}
	if err := os.WriteFile(loaded, []byte(now), 0o644); err != nil {
		return r, err
	}
	if r.Guard { // only now that the guard is in place
		if err := os.WriteFile(ipForward, []byte("1"), 0o644); err != nil {
			return r, err
		}
	}
	if err := acceptMarked(); err != nil {
		return r, err
	}
	return r, os.WriteFile(block.Ready, []byte(block.Protocol), 0o644)
}

func bridges() ([]string, error) {
	out, err := run("", "ip", "-j", "link", "show", "type", "bridge")
	if err != nil || strings.TrimSpace(out) == "" {
		return nil, err
	}
	var all []struct{ Ifname string }
	if err := json.Unmarshal([]byte(out), &all); err != nil {
		return nil, fmt.Errorf("reading the bridges: %w", err)
	}
	var names []string
	for _, b := range all {
		names = append(names, b.Ifname)
	}
	return names, nil
}

// before is how the machine was when we turned forwarding on. The kernel changes the
// first two by itself together with ipForward.
type before struct {
	Redirects string   // accept_redirects of all interfaces
	Forward   []string // interfaces that forwarded nevertheless
	Bridges   []string
}

const perInterface = "/proc/sys/net/ipv4/conf/"

func noteForwarding() error {
	var b before
	raw, err := os.ReadFile(redirects)
	if err != nil {
		return err
	}
	b.Redirects = strings.TrimSpace(string(raw))
	all, err := os.ReadDir(perInterface)
	if err != nil {
		return err
	}
	for _, i := range all {
		raw, _ := os.ReadFile(perInterface + i.Name() + "/forwarding")
		if i.Name() != "all" && strings.TrimSpace(string(raw)) == "1" {
			b.Forward = append(b.Forward, i.Name())
		}
	}
	if b.Bridges, err = bridges(); err != nil {
		return err
	}
	text, err := json.Marshal(b)
	if err != nil {
		return err
	}
	return os.WriteFile(forwarding, text, 0o644)
}

func readNote() (b before, err error) {
	raw, err := os.ReadFile(forwarding)
	if err != nil || len(raw) == 0 { // empty: from an older helper
		return b, err
	}
	return b, json.Unmarshal(raw, &b)
}

// othersForward reports whether something that came after we turned forwarding on
// needs it, too: Docker, or another program with a bridge for its VMs or containers.
// They find it on, and would not turn it on again.
func othersForward() (bool, error) {
	chains, err := iptablesRules()
	if err != nil {
		return false, fmt.Errorf("looking for Docker's rules: %w", err)
	}
	if strings.Contains(chains, "-N DOCKER-USER") {
		return true, nil
	}
	was, err := readNote()
	if err != nil {
		return false, err
	}
	now, err := bridges()
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(now, func(b string) bool { return !slices.Contains(was.Bridges, b) }), nil
}

// stopForwarding puts the settings back as noteForwarding found them.
func stopForwarding() error {
	was, noteErr := readNote()
	if err := os.WriteFile(ipForward, []byte("0"), 0o644); err != nil {
		return err
	}
	var err error
	if was.Redirects != "" {
		err = os.WriteFile(redirects, []byte(was.Redirects), 0o644)
	}
	for _, name := range was.Forward {
		if e := os.WriteFile(perInterface+name+"/forwarding", []byte("1"), 0o644); !errors.Is(e, fs.ErrNotExist) {
			err = errors.Join(err, e)
		}
	}
	return errors.Join(noteErr, err)
}

// NetDown removes all that NetUp did.
func NetDown() error {
	unlock, err := lock()
	if err != nil {
		return err
	}
	defer unlock()
	_ = os.Remove(block.Ready)
	_ = os.Remove(loaded)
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
	// Forwarding first: the guard is in the table. If it is not known whether others
	// need it, it ends as well, and the note stays for the next try.
	var forwardErr error
	if chainsErr != nil {
		forwardErr = fmt.Errorf("looking for our iptables rule: %w", chainsErr)
	}
	if exists(forwarding) {
		needed, unknown := othersForward()
		forwardErr = errors.Join(forwardErr, unknown)
		if !needed {
			forwardErr = errors.Join(forwardErr, stopForwarding())
		}
		if unknown == nil {
			forwardErr = errors.Join(forwardErr, os.Remove(forwarding))
		}
	}
	_, err = run("table "+block.Table+"\ndelete table "+block.Table+"\n", "nft", "-f", "-")
	return errors.Join(err, forwardErr)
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
		b.WriteString("echo 1 > " + ipForward + "    # only while a job VM runs, and after the rules (chain guard), which keep others from using it\n")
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
	for _, kind := range []string{"unicast", "local"} { // other networks, and this machine's own addresses
		more, err := routes(kind)
		if err != nil {
			return r, fmt.Errorf("reading the routes: %w", err)
		}
		r.Routes = append(r.Routes, more...)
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

func routes(kind string) (out []netip.Prefix, err error) {
	text, err := run("", "ip", "-j", "-4", "route", "show", "table", "all", "type", kind)
	if err != nil {
		return nil, err
	}
	var all []struct{ Dst, Dev string }
	if err := json.Unmarshal([]byte(text), &all); err != nil {
		return nil, err
	}
	for _, x := range all {
		if x.Dst == "default" || strings.HasPrefix(x.Dev, app.Name) {
			continue
		}
		p, err := netip.ParsePrefix(x.Dst)
		if err != nil {
			a, err := netip.ParseAddr(x.Dst)
			if err != nil {
				return nil, err
			}
			p = netip.PrefixFrom(a, a.BitLen())
		}
		out = append(out, p)
	}
	return out, nil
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
