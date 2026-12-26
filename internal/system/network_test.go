//go:build linux

package system

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/network/block"
)

func TestNetworkUnitsAreValid(t *testing.T) {
	analyze, err := exec.LookPath("systemd-analyze")
	if err != nil {
		t.Skip("no systemd-analyze")
	}
	dir := t.TempDir()
	var files []string
	for name, text := range map[string]string{block.NetUnit: netUnit, block.WatchUnit: watchUnit, socketName: socketUnit(1000), helperName: helperUnit} {
		f := filepath.Join(dir, name)
		text = strings.ReplaceAll(text, block.Helper, "/bin/true") // is not installed here
		if err := os.WriteFile(f, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	cmd := exec.Command(analyze, append([]string{"verify", "--man=no"}, files...)...)
	cmd.Env = append(os.Environ(), "SYSTEMD_UNIT_PATH="+dir+":")
	out, err := cmd.CombinedOutput()
	if strings.Contains(string(out), app.Name) {
		t.Errorf("%v: %s", err, out)
	}
}

func TestChangesAreMadeOnceAndShownBefore(t *testing.T) {
	dir := t.TempDir()
	var foreign bool // the file belongs to somebody else
	oldChown, oldOwnedBy := chown, ownedBy
	t.Cleanup(func() { chown, ownedBy = oldChown, oldOwnedBy })
	chown = func(string, int, int) error { foreign = false; return nil }
	ownedBy = func(string, os.FileInfo, int, int) bool { return !foreign }
	path := filepath.Join(dir, "sub", "file")
	ran := 0
	all := []change{
		folder(filepath.Join(dir, "sub"), os.Getuid(), os.Getgid(), 0o750),
		textFile(path, "one\ntwo\n"),
		{say: "run: something", do: func() error { ran++; return nil }},
	}
	text := preview(all)
	for _, want := range []string{"create the folder", "write " + path, "      one\n      two\n", "run: something"} {
		if !strings.Contains(text, want) {
			t.Errorf("the preview lacks %q:\n%s", want, text)
		}
	}
	if _, err := os.Stat(path); err == nil || ran != 0 {
		t.Fatal("the preview changed something")
	}
	if err := doAll(all); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(path); string(raw) != "one\ntwo\n" || ran != 1 {
		t.Errorf("%q, ran %d", raw, ran)
	}
	if !allDone(all) || preview(all) != "" {
		t.Error("there is still something to do")
	}
	if err := os.WriteFile(path, []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if allDone(all) {
		t.Error("a changed file was not noticed")
	}
	if err := doAll(all); err != nil {
		t.Fatal(err)
	}
	if foreign = true; allDone(all) {
		t.Error("a file of another user was accepted")
	}
	gone := []change{remove(filepath.Dir(path))}
	for range 2 {
		if err := doAll(gone); err != nil {
			t.Fatal(err)
		}
	}
	if !allDone(gone) {
		t.Error("not removed")
	}
}

// This machine must not have the real thing for this test to mean anything.
func TestNothingToRemoveWithoutAnInstallation(t *testing.T) {
	in := sample(t)
	if in.networkInstalled() {
		t.Skip("installed here")
	}
	if p := in.networkStep().UndoPreview(); p != "" || in.networkStep().Ready() {
		t.Error(p)
	}
}

func TestOnlyTheTwoProgramsAreUnpacked(t *testing.T) {
	var buf bytes.Buffer
	z := gzip.NewWriter(&buf)
	w := tar.NewWriter(z)
	const release = "release-v" + firecrackerVersion + "-aarch64/"
	for name, body := range map[string]string{
		release + "firecracker-v" + firecrackerVersion + "-aarch64":      "fc",
		release + "jailer-v" + firecrackerVersion + "-aarch64":           "jail",
		release + "jailer-v" + firecrackerVersion + "-aarch64.debug":     "debug",
		release + "seccompiler-bin-v" + firecrackerVersion + "-aarch64":  "other",
		"../../../escape/firecracker-v" + firecrackerVersion + "-x86_64": "wrong",
	} {
		if err := w.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(body))
	}
	w.Close()
	z.Close()
	dir := t.TempDir()
	if err := unpackTools(&buf, dir, "aarch64"); err != nil {
		t.Fatal(err)
	}
	all, _ := os.ReadDir(dir)
	fc, _ := os.ReadFile(dir + "/firecracker")
	jail, _ := os.ReadFile(dir + "/jailer")
	if len(all) != 2 || string(fc) != "fc" || string(jail) != "jail" {
		t.Errorf("%v %q %q", all, fc, jail)
	}
}
