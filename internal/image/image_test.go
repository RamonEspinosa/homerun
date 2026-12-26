package image

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func folder(t *testing.T, change func(*Manifest)) string {
	dir := t.TempDir()
	m := Manifest{Contract: 1, Arch: Arch(), ImageVersion: "x", BootArgs: "quiet", Files: map[string]File{}}
	for _, name := range []string{"vmlinux", "rootfs.img"} {
		_ = os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600)
		sum := sha256.Sum256([]byte(name))
		m.Files[name] = File{int64(len(name)), hex.EncodeToString(sum[:])}
	}
	if change != nil {
		change(&m)
	}
	raw, _ := json.Marshal(m)
	_ = os.WriteFile(filepath.Join(dir, "manifest.json"), raw, 0o600)
	return dir
}

func TestOpen(t *testing.T) {
	dir := folder(t, nil)
	img, err := Open(dir)
	if err != nil || img.Kernel != filepath.Join(dir, "vmlinux") {
		t.Fatal(img, err)
	}
	// Same size, other content, after a good check.
	_ = os.WriteFile(img.RootFS, []byte("rootfs.IMG"), 0o600)
	if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Errorf("changed file: %v", err)
	}
	pin := Runner{Version: "2.1.0", File: File{1, strings.Repeat("0", 64)}}
	if img, err := Open(folder(t, func(m *Manifest) { m.Contract, m.Runner = 2, &pin })); err != nil || *img.Runner != pin {
		t.Error(img, err)
	}
	for want, change := range map[string]func(*Manifest){
		"contract": func(m *Manifest) { m.Contract = Contract + 1 },
		// An image has a runner inside, or names the one that it needs.
		"does not say":    func(m *Manifest) { m.Contract = 2 },
		"does not say ":   func(m *Manifest) { m.Runner = &pin },
		"whether":         func(m *Manifest) { m.Contract, m.Runner, m.RunnerVersion = 2, &pin, "2.1.0" },
		"no checksum of ": func(m *Manifest) { m.Contract, m.Runner = 2, &Runner{Version: "2.1.0", File: File{Size: 1}} },
		"is for":          func(m *Manifest) { m.Arch = "vax" },
		"no checksum":     func(m *Manifest) { delete(m.Files, "vmlinux") },
		"bytes":           func(m *Manifest) { m.Files["vmlinux"] = File{1, m.Files["vmlinux"].SHA256} },
		"boot_args":       func(m *Manifest) { m.BootArgs = "" },
	} {
		if _, err := Open(folder(t, change)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q, got %v", want, err)
		}
	}
	if _, err := Open(t.TempDir()); err == nil {
		t.Error("an empty folder was accepted")
	}
}

func TestToolMustBeTheKnownOne(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "firecracker"), []byte("#!/bin/sh\n"), 0o700)
	for _, name := range []string{"firecracker", "unknown"} {
		if _, err := Tool(dir, name); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestInstall(t *testing.T) {
	from, to := folder(t, nil), filepath.Join(t.TempDir(), "state", "image")
	if _, _, err := Install(t.TempDir(), to); !errors.Is(err, ErrNone) {
		t.Errorf("an empty folder: %v", err)
	}
	if _, changed, err := Install(from, to); err != nil || !changed {
		t.Fatal(changed, err)
	}
	a, _ := os.Stat(filepath.Join(from, "rootfs.img"))
	b, _ := os.Stat(filepath.Join(to, "rootfs.img"))
	if !os.SameFile(a, b) {
		t.Error("the image was copied although a link was possible")
	}
	// The next build writes its manifest into the same file.
	manifest := filepath.Join(from, "manifest.json")
	good, _ := os.ReadFile(manifest)
	_ = os.WriteFile(manifest, []byte("{"), 0o600)
	if _, err := Open(to); err != nil {
		t.Errorf("a build harmed the installed image: %v", err)
	}
	_ = os.WriteFile(manifest, good, 0o600)
	if _, changed, err := Install(from, to); err != nil || changed {
		t.Errorf("a second time: %v %v", changed, err)
	}
	// A bad one must not replace a good one.
	if _, _, err := Install(folder(t, func(m *Manifest) { m.Files["vmlinux"] = File{7, strings.Repeat("0", 64)} }), to); err == nil {
		t.Error("a damaged image was installed")
	}
	if img, changed, err := Install(folder(t, func(m *Manifest) { m.ImageVersion = "y" }), to); err != nil || !changed || img.ImageVersion != "y" {
		t.Errorf("a new version: %+v %v %v", img, changed, err)
	}
	if left, _ := os.ReadDir(filepath.Dir(to)); len(left) != 1 {
		t.Errorf("left: %v", left)
	}
	_ = os.Mkdir(to+".new", 0o700) // as after a crash
	_ = os.WriteFile(filepath.Join(to+".new", "rootfs.img"), nil, 0o600)
	if err := Uninstall(to); err != nil {
		t.Error(err)
	}
	if left, _ := os.ReadDir(filepath.Dir(to)); len(left) != 0 {
		t.Errorf("not removed: %v", left)
	}
	if _, err := Open(from); err != nil {
		t.Errorf("the built image was harmed: %v", err)
	}
}

func TestNewer(t *testing.T) {
	for _, x := range []struct {
		a, b string
		want bool
	}{
		{"2027.01.01", "2026.12.31", true}, {"2026.12.31", "2027.01.01", false}, {"2027.01.01", "2027.01.01", false},
		{"2027.01.01.1", "2027.01.01", true}, {"2027.01.01.10", "2027.01.01.9", true}, {"2027.01.01", "own", true}, {"own", "2027.01.01", false},
	} {
		if got := Newer(x.a, x.b); got != x.want {
			t.Errorf("%s newer than %s: %v", x.a, x.b, got)
		}
	}
}

func TestRepairAfterAPowerCut(t *testing.T) {
	to := filepath.Join(t.TempDir(), "image")
	if _, _, err := Install(folder(t, nil), to); err != nil {
		t.Fatal(err)
	}
	_ = os.Rename(to, to+".old") // the moment in which there is none
	_ = os.Mkdir(to+".new", 0o700)
	if err := Repair(to); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(to); err != nil {
		t.Error(err)
	}
	if left, _ := os.ReadDir(filepath.Dir(to)); len(left) != 1 {
		t.Errorf("left: %v", left)
	}
}

// The pins are in two places: here for homerun, and there for building an image.
func TestToolsAreKnownForEveryArchitecture(t *testing.T) {
	var pins map[string]map[string]File
	if err := json.Unmarshal(toolsJSON, &pins); err != nil {
		t.Fatal(err)
	}
	versions, err := os.ReadFile("../../image/versions.env")
	if err != nil {
		t.Fatal(err)
	}
	for arch, theirs := range map[string]string{"arm64": "aarch64", "x86_64": "x86_64"} {
		for _, name := range []string{"firecracker", "jailer", "slirp4netns"} {
			if f := pins[arch][name]; f.Size == 0 || len(f.SHA256) != 64 {
				t.Errorf("%s for %s: %+v", name, arch, f)
			}
		}
		if want := "SLIRP_SHA256_" + theirs + "=" + pins[arch]["slirp4netns"].SHA256 + "\n"; !strings.Contains(string(versions), want) {
			t.Errorf("image/versions.env does not have %s", want)
		}
	}
}
