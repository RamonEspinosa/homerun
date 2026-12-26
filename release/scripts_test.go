//go:build linux

// Package release_test runs release/publish.sh and ./install in a copy of the
// repo, with stand-ins for GitHub, its command line and the Go toolchain.
package release_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/image"
	"github.com/RamonEspinosa/homerun/internal/release"
)

type repo struct {
	*testing.T
	dir, home, bin, log string
	env                 []string
}

func (r *repo) write(path, text string, mode os.FileMode) {
	r.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		r.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), mode); err != nil {
		r.Fatal(err)
	}
}

func (r *repo) run(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.Dir, cmd.Env = r.dir, r.env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (r *repo) must(name string, args ...string) string {
	r.Helper()
	out, err := r.run(name, args...)
	if err != nil {
		r.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
	return out
}

func (r *repo) want(text string, parts ...string) {
	r.Helper()
	for _, p := range parts {
		if !strings.Contains(text, p) {
			r.Errorf("%q is missing in:\n%s", p, text)
		}
	}
}

// clone is a clean clone of o/project whose commit is published.
func clone(t *testing.T) *repo {
	d := t.TempDir()
	r := &repo{T: t, dir: filepath.Join(d, "repo"), home: filepath.Join(d, "home"), bin: filepath.Join(d, "tools"), log: filepath.Join(d, "gh.log")}
	for _, f := range []string{"install", "mise.toml", "go.mod", "image/versions.env", "internal/app/app.go", "release/publish.sh", "release/sign.sh",
		"LICENSE", "release/THIRD-PARTY.txt", "image/SOURCES.md", "image/rootfs/usr/share/doc/qemu/COPYING"} {
		raw, err := os.ReadFile(filepath.Join("..", f))
		if err != nil {
			t.Fatal(err)
		}
		r.write(filepath.Join(r.dir, f), string(raw), 0o755)
	}
	_ = os.MkdirAll(r.home, 0o755)
	pinned, _ := os.ReadFile("../mise.toml")
	_, version, _ := strings.Cut(string(pinned), `go = "`)
	version, _, _ = strings.Cut(version, `"`)
	// It "builds" a script that knows how it was built. sign.sh starts it as GOROOT/bin/go.
	_ = os.MkdirAll(filepath.Join(r.home, "goroot/bin"), 0o755)
	_ = os.Symlink(filepath.Join(r.bin, "go"), filepath.Join(r.home, "goroot/bin/go"))
	r.write(filepath.Join(r.bin, "go"), `#!/bin/sh
[ "$*" = "env GOROOT" ] && { echo `+r.home+`/goroot; exit; }
[ "$1" = env ] && { echo go`+version+`; exit; }
while [ $# -gt 0 ]; do case $1 in -o) out=$2 ;; -ldflags) flags=$2 ;; esac; last=$1; shift; done
printf '#!/bin/sh\n# %s %s\necho "$0"\n' "$GOARCH $last" "$flags" >"$out"; /bin/chmod 755 "$out"
`, 0o755)
	r.write(filepath.Join(r.bin, "gh"), "#!/bin/sh\nexit 1\n", 0o755)
	r.env = []string{"HOME=" + r.home, "PATH=" + r.bin + ":/usr/bin:/bin", "TMPDIR=" + d, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=x", "GIT_AUTHOR_EMAIL=x@example.invalid", "GIT_COMMITTER_NAME=x", "GIT_COMMITTER_EMAIL=x@example.invalid"}
	r.must("git", "init", "-q", "-b", "main")
	r.must("git", "remote", "add", "origin", "https://github.com/o/project.git")
	r.commit()
	return r
}

func (r *repo) commit() {
	r.Helper()
	r.must("git", "add", "-A")
	r.must("git", "commit", "-q", "-m", "x")
	r.must("git", "update-ref", "refs/remotes/origin/main", "HEAD")
}

// build leaves an image as image/build.sh does.
func (r *repo) build(arch string) {
	raw, _ := os.ReadFile(filepath.Join(r.dir, "image/versions.env"))
	_, version, _ := strings.Cut(string(raw), "IMAGE_VERSION=")
	version, _, _ = strings.Cut(version, "\n")
	dir := filepath.Join(r.home, ".cache/homerun-build/out", arch)
	m := image.Manifest{Contract: image.Contract, Arch: arch, ImageVersion: version, RunnerVersion: "2", BootArgs: "quiet", Files: map[string]image.File{}}
	for _, f := range []string{"vmlinux", "rootfs.img", "kernel.config", "packages.txt"} {
		r.write(filepath.Join(dir, f), f+arch, 0o644)
		sum := sha256.Sum256([]byte(f + arch))
		if f == "vmlinux" || f == "rootfs.img" {
			m.Files[f] = image.File{Size: int64(len(f + arch)), SHA256: hex.EncodeToString(sum[:])}
		}
	}
	out, _ := json.Marshal(m)
	r.write(filepath.Join(dir, "manifest.json"), string(out), 0o644)
}

func TestDryRunChangesNothing(t *testing.T) {
	r := clone(t)
	r.build("arm64")
	r.write(filepath.Join(r.bin, "gh"), "#!/bin/sh\necho \"$*\" >>"+r.log+"\nexit 1\n", 0o755)
	out := r.must("release/publish.sh", "--program", "v1.2.3", "--image", "arm64")
	r.want(out, "homerun-linux-arm64", "homerun-root-linux-amd64", "rootfs-arm64.img", `+  "format": 1`, "DRY RUN: nothing was published")
	if s := r.must("git", "status", "--porcelain"); s != "" {
		t.Errorf("the repo changed: %s", s)
	}
	asked, _ := os.ReadFile(r.log)
	for line := range strings.Lines(string(asked)) {
		if !strings.HasPrefix(line, "release view ") {
			t.Errorf("gh was asked for more: %s", line)
		}
	}
}

func TestPublish(t *testing.T) {
	r := clone(t)
	r.build("arm64")
	r.build("x86_64")
	shelf := filepath.Join(r.home, "shelf")
	// A GitHub that takes what it gets.
	r.write(filepath.Join(r.bin, "gh"), `#!/bin/bash
echo "$*" >>`+r.log+`
case $2 in
  view) [ -d `+shelf+`/$3 ] || exit 1
    cd `+shelf+`/$3 && printf '{"assets":[' && s= && for f in *; do printf '%s{"name":"%s","size":%s}' "$s" "$f" "$(stat -Lc %s "$f")"; s=,; done; echo ']}' ;;
  create) mkdir -p `+shelf+`/$3; for f; do case $f in /*) cp "$f" `+shelf+`/$3/ ;; esac; done ;;
esac
`, 0o755)
	out := r.must("release/publish.sh", "--program", "v1.2.3", "--image", "arm64,x86_64", "--publish")
	r.want(out, "Published", "not signed yet", "sign REPO list-1")
	log, _ := os.ReadFile(r.log)
	r.want(string(log), "release create v1.2.3 -R o/project --draft --target "+strings.TrimSpace(r.must("git", "rev-parse", "HEAD")),
		"release edit v1.2.3 -R o/project --draft=false")

	raw, err := os.ReadFile(filepath.Join(r.dir, release.IndexPath))
	if err != nil {
		t.Fatal(err)
	}
	x, err := release.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	files, ok := x.Program.Mine()
	if !ok || x.Program.Version != "v1.2.3" || x.Program.Time < time.Now().Add(-time.Hour).Unix() {
		t.Errorf("%+v", x.Program)
	}
	m, disks, ok := x.Image.Mine()
	if !ok || m.RunnerVersion != "2" {
		t.Errorf("%+v", x.Image)
	}
	for tag, all := range map[string]map[string]release.File{x.Program.Tag: files, x.Image.Tag: disks} {
		for _, f := range all {
			if err := image.Check(filepath.Join(shelf, tag, f.Asset), f.File); err != nil {
				t.Error(err)
			}
		}
	}
	// Licences and sources come along, though no machine takes them.
	for _, f := range []string{"v1.2.3/LICENSE", "v1.2.3/THIRD-PARTY.txt", x.Image.Tag + "/LICENSE", x.Image.Tag + "/SOURCES.md", x.Image.Tag + "/GPL-2.0.txt"} {
		if i, err := os.Stat(filepath.Join(shelf, f)); err != nil || i.Size() == 0 {
			t.Errorf("%s: %v", f, err)
		}
	}
	// The program knows what it is.
	program, _ := os.ReadFile(filepath.Join(shelf, "v1.2.3", files[app.Name].Asset))
	r.want(string(program), "app.Version=v1.2.3'", "app.Built=release'", "app.Repo=o/project'", "app.CommitTime="+fmt.Sprint(x.Program.Time))

	// A published version never changes.
	r.commit()

	r.write(filepath.Join(r.dir, release.SignaturePath), "for the first list", 0o644)
	r.env = append(r.env, fmt.Sprintf("GIT_COMMITTER_DATE=@%d +0000", time.Now().Add(time.Minute).Unix())) // newer than v1.2.3
	r.commit()
	out = r.must("release/publish.sh", "--program", "v1.2.4", "--publish")
	r.want(out, "still turned off")
	raw, _ = os.ReadFile(filepath.Join(r.dir, release.IndexPath))
	next, err := release.Parse(raw)
	if err != nil || next.Number != x.Number+1 || next.Expires < time.Now().Add(24*time.Hour).Unix() || next.Image == nil {
		t.Errorf("%+v %v", next, err)
	}
	if _, err := os.Stat(filepath.Join(r.dir, release.SignaturePath)); err == nil {
		t.Error("the signature of the list before is still there")
	}
	r.commit()
	r.must("release/publish.sh", "--renew", "--publish")
	raw, _ = os.ReadFile(filepath.Join(r.dir, release.IndexPath))
	if again, err := release.Parse(raw); err != nil || again.Number != next.Number+1 || again.Program.Version != next.Program.Version {
		t.Errorf("%+v %v", again, err)
	}
	r.commit()
	if out, err := r.run("release/publish.sh", "--program", "v1.2.3"); err == nil {
		t.Error("the same version again:", out)
	}
	if out, err := r.run("release/publish.sh", "--program", "v1.2.2", "--publish"); err != nil {
		t.Logf("a later commit may have any new version: %s", out)
	}
}

func TestPublishRefusesUnreviewedCode(t *testing.T) {
	r := clone(t)
	r.write(filepath.Join(r.dir, "internal/app/more.go"), "package app\n", 0o644)
	if out, err := r.run("release/publish.sh", "--program", "v1.0.0", "--publish"); err == nil || !strings.Contains(out, "not committed") {
		t.Errorf("%v %s", err, out)
	}
	r.must("git", "add", "-A")
	r.must("git", "commit", "-q", "-m", "x")
	if out, err := r.run("release/publish.sh", "--program", "v1.0.0", "--publish"); err == nil || !strings.Contains(out, "not on the default branch") {
		t.Errorf("%v %s", err, out)
	}
}

// No published program is taken by a script, which cannot check its signature.
func TestInstallAlwaysBuilds(t *testing.T) {
	r := clone(t)
	asked := filepath.Join(r.home, "asked")
	r.write(filepath.Join(r.bin, "gh"), "#!/bin/sh\ntouch "+asked+"\n", 0o755)
	r.write(filepath.Join(r.bin, "curl"), "#!/bin/sh\ntouch "+asked+"\n", 0o755)
	list := "version v1.2.3\n"
	for _, name := range []string{app.Name, app.Name + "-root"} {
		list += fmt.Sprintln(release.Platform(), name, name+"-"+release.Platform(), 1, strings.Repeat("a", 64))
	}
	r.write(filepath.Join(r.dir, "release/program.txt"), list, 0o644) // what older versions of it read
	r.commit()
	installed := filepath.Join(r.home, ".local/bin", app.Name)
	has := func(want string) {
		t.Helper()
		if raw, _ := os.ReadFile(installed); !strings.Contains(string(raw), want) {
			t.Errorf("installed: %q, not %q", raw, want)
		}
	}
	for _, args := range [][]string{nil, {"--source"}} { // the second is how `homerun update` calls it
		_ = os.Remove(installed)
		r.want(r.must("./install", args...), "Building homerun", "Installed "+installed)
		has("app.Built=main'") // updates may replace it
	}
	if _, err := os.Stat(asked); err == nil {
		t.Error("it asked GitHub")
	}

	// Somebody's own work is left alone by updates.
	r.write(filepath.Join(r.dir, "internal/app/more.go"), "package app\n", 0o644)
	r.want(r.must("./install"), "Building")
	has("app.Built='")

	left, _ := filepath.Glob(filepath.Join(r.home, ".local/bin/.*"))
	if len(left) > 0 {
		t.Errorf("left: %v", left)
	}
}

// VM images are released from the same commits, with tags of their own.
func TestInstallNamesTheProgramsVersion(t *testing.T) {
	r := clone(t)
	for _, step := range []struct{ tag, want string }{{"image-2026.12.24.1", ""}, {"v0.1.0", "v0.1.0"}, {"image-2027.1.1.1", "v0.1.0-1-g"}} {
		r.write(filepath.Join(r.dir, "news"), step.tag, 0o644)
		r.commit()
		r.must("git", "tag", "-a", "-m", "x", step.tag)
		r.must("./install")
		raw, _ := os.ReadFile(filepath.Join(r.home, ".local/bin", app.Name))
		_, version, _ := strings.Cut(string(raw), "app.Version=")
		version, _, _ = strings.Cut(version, "'")
		if version == "" || strings.Contains(version, "image") || !strings.HasPrefix(version, step.want) {
			t.Errorf("after the tag %s: version %q", step.tag, version)
		}
	}
}

// A newcomer has no VM image yet. Setup downloads the one for x86_64, and fails without
// one on other machines.
func TestInstallNamesTheNextStep(t *testing.T) {
	r := clone(t)
	r.write(filepath.Join(r.bin, "uname"), "#!/bin/sh\ncase $1 in -m) echo x86_64 ;; *) echo Linux ;; esac\n", 0o755)
	r.want(r.must("./install"), "Now run:")
	r.write(filepath.Join(r.bin, "uname"), "#!/bin/sh\ncase $1 in -m) echo aarch64 ;; *) echo Linux ;; esac\n", 0o755)
	const first, last = `step 3 of "Quick start" in README.md`, "Now run:"
	if out := r.must("./install"); !strings.Contains(out, first) || strings.Contains(out, last) {
		t.Error(out)
	}
	if arch := runtime.GOARCH; arch == "amd64" {
		r.build("x86_64")
	} else {
		r.build(arch)
	}
	out := r.must("./install")
	if !strings.Contains(out, last) || strings.Contains(out, first) || strings.Contains(out, "version is unknown") {
		t.Error(out)
	}
	if err := os.RemoveAll(filepath.Join(r.dir, ".git")); err != nil {
		t.Fatal(err)
	}
	r.want(r.must("./install"), "version is unknown")
}
