//go:build linux

package block

import (
	"net/netip"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/RamonEspinosa/homerun/internal/network"
)

// nft checks the text inside a throwaway namespace, so it needs no root and
// touches none of this machine's rules.
func load(t *testing.T, rules string) {
	t.Helper()
	nft, err := exec.LookPath("nft")
	if err != nil {
		if nft, err = exec.LookPath("/usr/sbin/nft"); err != nil {
			t.Skip("no nft")
		}
	}
	namespaced := func(args ...string) *exec.Cmd {
		cmd := exec.Command(nft, args...)
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNET,
			UidMappings: []syscall.SysProcIDMap{{HostID: syscall.Getuid(), Size: 1}},
			GidMappings: []syscall.SysProcIDMap{{HostID: syscall.Getgid(), Size: 1}},
		}
		return cmd
	}
	// Ubuntu lets the namespace start, but denies nft everything in it. Whether that
	// is so must not depend on the rules, or wrong ones would skip the test.
	if out, err := namespaced("list", "ruleset").CombinedOutput(); err != nil {
		t.Skipf("nft may not work in an unprivileged namespace here: %v: %s", err, out)
	}
	cmd := namespaced("-f", "-")
	cmd.Stdin = strings.NewReader(rules + rules) // loading again must work too
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s\n%s", err, out, rules)
	}
}

func TestRulesLoad(t *testing.T) {
	r := Rules{
		Routes: []netip.Prefix{netip.MustParsePrefix("10.1.0.0/16"), netip.MustParsePrefix("45.0.0.0/24")},
		Public: netip.MustParseAddr("45.0.0.9"), // overlaps on purpose
	}
	for _, r.Open = range []bool{false, true} {
		for _, r.Guard = range []bool{false, true} {
			load(t, r.Machine())
			load(t, r.Inner(3))
		}
	}
}

func TestDefaultRouteDoesNotBlockTheInternet(t *testing.T) {
	r := Rules{Routes: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")}}
	if strings.Contains(r.Machine(), "0.0.0.0/0") {
		t.Fatal("the default route is in the block list")
	}
}

// The list for Linux and the one for other systems are written down twice.
func TestBothListsHaveTheSameAddresses(t *testing.T) {
	for _, p := range network.Forbidden {
		if !slices.Contains(Blocked, p.String()) {
			t.Errorf("%s is missing on Linux", p)
		}
	}
	for _, want := range []string{"168.63.129.16/32", "169.254.0.0/16"} { // where clouds serve a machine's settings
		if !slices.Contains(network.Forbidden, netip.MustParsePrefix(want)) {
			t.Errorf("%s is missing", want)
		}
	}
}

func TestSlots(t *testing.T) {
	for _, s := range []Slot{-1, 0, MaxSlots + 1} {
		if s.Valid() {
			t.Errorf("slot %d is valid", s)
		}
	}
	if len(Slot(MaxSlots).Device()) > 15 {
		t.Error("the device name is too long for Linux")
	}
}

// Tests may run on a machine that has real jobs.
func TestTestsCannotReachTheRealFolders(t *testing.T) {
	for _, p := range []string{Lib, State, Run, Helper, Socket, Ready, Public, Slot(1).Dir()} {
		if !strings.HasPrefix(p, "/nonexistent/") {
			t.Errorf("tests can reach %s", p)
		}
	}
}
