//go:build linux

package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/image"
)

// A build that cannot be used must not pass in silence because an older image
// still works.
func TestSetupTellsOfADamagedBuild(t *testing.T) {
	build := t.TempDir()
	t.Setenv("HOMERUN_BUILD_DIR", build)
	from, err := image.BuildDir()
	if err != nil {
		t.Fatal(err)
	}
	_ = os.MkdirAll(from, 0o700)
	m := image.Manifest{Contract: image.OldestContract, Arch: image.Arch(), ImageVersion: "one", BootArgs: "quiet", Files: map[string]image.File{}}
	for _, name := range []string{"vmlinux", "rootfs.img"} {
		_ = os.WriteFile(filepath.Join(from, name), []byte(name), 0o600)
		sum := sha256.Sum256([]byte(name))
		m.Files[name] = image.File{Size: int64(len(name)), SHA256: hex.EncodeToString(sum[:])}
	}
	raw, _ := json.Marshal(m)
	_ = os.WriteFile(filepath.Join(from, "manifest.json"), raw, 0o600)

	var out bytes.Buffer
	u, p := &ui{out: &out}, config.Paths{StateDir: t.TempDir()}
	if ok, err := u.installImage(p, ""); err != nil || !ok || !strings.Contains(out.String(), "version one installed") {
		t.Fatal(err, out.String())
	}
	_ = os.Remove(filepath.Join(from, "rootfs.img")) // a build replaces it; the installed one is a link
	_ = os.WriteFile(filepath.Join(from, "rootfs.img"), []byte("rootfs.IMG"), 0o600)
	out.Reset()
	if ok, err := u.installImage(p, ""); err != nil || !ok {
		t.Fatal(err)
	}
	for _, want := range []string{"damaged", "version one is installed"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in: %s", want, out.String())
		}
	}
}
