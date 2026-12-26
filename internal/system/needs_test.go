//go:build linux

package system

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RamonEspinosa/homerun/internal/network/block"
)

func TestNeedsRoot(t *testing.T) {
	lib, ready := libDir, readyFile
	defer func() { libDir, readyFile = lib, ready }()
	d := t.TempDir()
	libDir, readyFile = filepath.Join(d, "lib"), filepath.Join(d, "ready")
	want := func(part string) {
		t.Helper()
		if got := NeedsRoot(); part == "" && got != "" || !strings.Contains(got, part) {
			t.Errorf("%q, not %q", got, part)
		}
	}
	want("") // nothing is installed
	_ = os.Mkdir(libDir, 0o755)
	want("not running")
	_ = os.WriteFile(readyFile, []byte("0"), 0o644)
	want("root helper, and version 0 is installed")
	_ = os.WriteFile(readyFile, []byte(block.Protocol), 0o644)
	_ = os.WriteFile(filepath.Join(libDir, "firecracker"), []byte("old"), 0o755)
	want("another version of Firecracker")
}

func TestAnOldHelperLacksAFix(t *testing.T) {
	lib := libDir
	defer func() { libDir = lib }()
	libDir = t.TempDir()
	helper := filepath.Join(libDir, filepath.Base(block.Helper))
	if got := Unfixed(); got != "" {
		t.Errorf("nothing is installed: %q", got)
	}
	_ = os.WriteFile(helper, []byte("an older one"), 0o755)
	if got := Unfixed(); got == "" {
		t.Error("an old helper counts as fixed")
	}
	_ = os.WriteFile(helper, []byte("one with "+block.StrictARP), 0o755)
	if got := Unfixed(); !strings.Contains(got, "firewall rules") {
		t.Errorf("a helper that does not watch the rules: %q", got)
	}
	_ = os.Remove(helper)
	_ = os.Mkdir(helper, 0o755) // cannot be read, for root either
	if got := Unfixed(); !strings.Contains(got, "not certain") {
		t.Errorf("a helper that cannot be read: %q", got)
	}
	// The real one, because a compiler could store the text in another way.
	_ = os.Remove(helper)
	if out, err := exec.Command("go", "build", "-trimpath", "-buildvcs=false", "-o", helper, "../../cmd/root").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if got := Unfixed(); got != "" {
		t.Errorf("the helper of this version: %q", got)
	}
}

func TestCheckPrograms(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	put := func(dir, name string) {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	put(a, "ip")
	put(a, "systemctl")
	put(b, "sysctl")
	err := checkPrograms([]string{a, b})
	if err == nil || !strings.Contains(err.Error(), "lacks nft, from the package nftables. Install") {
		t.Error(err)
	}
	put(b, "nft")
	if err := checkPrograms([]string{a, b}); err != nil {
		t.Error(err)
	}
}
