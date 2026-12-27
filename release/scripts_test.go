//go:build linux

// Package release_test runs release/publish.sh and ./install in a copy of the
// repo, with stand-ins for GitHub, its command line and the Go toolchain.
package release_test

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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
		"LICENSE", "release/THIRD-PARTY.txt", "image/SOURCES.md", "image/sources.py", "image/archive.py", "image/go-sources.txt",
		"image/build.sh", "image/vm.py", "image/builder/kernel.sh", "image/kernel/job.config",
		"image/rootfs/usr/share/doc/qemu/COPYING", "image/rootfs/usr/share/doc/qemu/COPYING.LIB",
		"image/rootfs/usr/share/doc/ci-runners/THIRD-PARTY.txt", "image/rootfs/usr/share/doc/ci-runners/copyright"} {
		raw, err := os.ReadFile(filepath.Join("..", f))
		if err != nil {
			t.Fatal(err)
		}
		switch f { // the sources of a small image, see source
		case "image/versions.env":
			raw = regexp.MustCompile(`(?m)^(KERNEL_SHA256|KERNEL_CONFIG_SHA256_x86_64|KERNEL_CONFIG_SHA256_aarch64|KERNEL_CONFIG_LICENSE_SHA256|KERNEL_CONFIG_NOTICE_SHA256)=.*$`).
				ReplaceAll(raw, []byte("$1="+sum("from the kernel")))
		case "image/go-sources.txt":
			raw = []byte("example.org/part v1.0.0 " + sum("a part") + "\n")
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

func sum(text string) string {
	s := sha256.Sum256([]byte(text))
	return hex.EncodeToString(s[:])
}

// build leaves an image as image/build.sh does, and its sources.
func (r *repo) build(arch string) {
	raw, _ := os.ReadFile(filepath.Join(r.dir, "image/versions.env"))
	_, version, _ := strings.Cut(string(raw), "IMAGE_VERSION=")
	version, _, _ = strings.Cut(version, "\n")
	dir := filepath.Join(r.home, ".cache/homerun-build/out", arch)
	m := image.Manifest{Contract: 2, Arch: arch, ImageVersion: version, BootArgs: "quiet", Files: map[string]image.File{}}
	pin := func(name string) string {
		return string(regexp.MustCompile(`(?m)^` + name + `=(.*)$`).FindSubmatch(raw)[1])
	}
	m.Runner = &image.Runner{Version: pin("RUNNER_VERSION"), File: image.File{Size: 7, SHA256: pin("RUNNER_SHA256_" + map[string]string{"arm64": "arm64", "x86_64": "amd64"}[arch])}}
	r.write(filepath.Join(dir, "files.txt"), "etc/hostname\nusr/lib/ci-runners/agent\n", 0o644)
	for _, f := range []string{"vmlinux", "rootfs.img", "kernel.config", "packages.txt"} {
		r.write(filepath.Join(dir, f), f+arch, 0o644)
		sum := sha256.Sum256([]byte(f + arch))
		if f == "vmlinux" || f == "rootfs.img" {
			m.Files[f] = image.File{Size: int64(len(f + arch)), SHA256: hex.EncodeToString(sum[:])}
		}
	}
	out, _ := json.Marshal(m)
	r.write(filepath.Join(dir, "manifest.json"), string(out), 0o644)
	script, _ := os.ReadFile("../image/build.sh")
	inputs := regexp.MustCompile(`(?ms)^inputs\(\) \{.*?^\}\n`).FindString(string(script))
	r.write(filepath.Join(dir, "sources.txt"), "bash\t5-1\tbash\t5-1\t\t\nqemu-user\t1:9-1\tqemu\t1:9-1\tglibc (= 2-1), glib2.0 (= 3-1)\t\n"+
		"tini-static\t4-1\ttini\t4-1\tglibc (= 2-1)\t\n", 0o644)
	notices := ""
	for _, f := range []string{"ci-runners/copyright", "ci-runners/THIRD-PARTY.txt", "yq/copyright", "gh/copyright", "node/copyright",
		"qemu/copyright", "qemu/COPYING", "qemu/COPYING.LIB", "qemu/copyright.libglib2.0-0t64", "qemu/copyright.libsysprof-capture-4-dev", "docker-init/copyright"} {
		raw, err := os.ReadFile(filepath.Join(r.dir, "image/rootfs/usr/share/doc", f))
		if err != nil {
			raw = []byte("a licence")
		}
		notices += sum(string(raw)) + "  " + f + "\n"
	}
	r.write(filepath.Join(dir, "licences.txt"), notices, 0o644)
	for _, part := range []string{"kernel", "rootfs"} {
		r.write(filepath.Join(dir, part+".inputs"), r.must("bash", "-c", "here=image\n"+inputs+"inputs"), 0o644)
	}
	r.together(dir)
	r.source(dir, "")
}

// lists puts a signed list of an image for these kinds of machines into the repo.
func (r *repo) lists(version string, arches ...string) {
	r.Helper()
	x := release.Index{Format: 1, Number: 1, Expires: time.Now().Add(time.Hour).Unix(),
		Image: &release.Image{Version: version, Tag: "image-" + version, Manifests: map[string]json.RawMessage{}}}
	for _, arch := range arches {
		x.Image.Manifests[arch] = json.RawMessage(`{"arch":"` + arch + `"}`)
	}
	raw, _ := json.MarshalIndent(x, "", "  ")
	r.write(filepath.Join(r.dir, release.IndexPath), string(raw)+"\n", 0o644)
	r.write(filepath.Join(r.dir, release.SignaturePath), "by the owner", 0o644)
	r.commit()
}

// together says that the files of a build belong together.
func (r *repo) together(dir string) {
	list := ""
	for _, f := range []string{"vmlinux", "rootfs.img", "kernel.config", "packages.txt", "sources.txt", "licences.txt", "files.txt", "kernel.inputs", "rootfs.inputs", "manifest.json"} {
		raw, _ := os.ReadFile(filepath.Join(dir, f))
		list += sum(string(raw)) + "  " + f + "\n"
	}
	r.write(filepath.Join(dir, "build.sha256"), list, 0o644)
}

// source leaves what image/sources.py collects, in two pieces, but for one file.
func (r *repo) source(dir, without string) {
	r.Helper()
	config, _ := os.ReadFile(filepath.Join(dir, "kernel.config"))
	files := map[string]string{"README": "x", "kernel/kernel.config": string(config), "go/example.org_part@v1.0.0.zip": "a part"}
	kernel := regexp.MustCompile(`(?m)^KERNEL_VERSION=(.*)$`)
	versions, _ := os.ReadFile(filepath.Join(r.dir, "image/versions.env"))
	for _, f := range []string{"linux-" + string(kernel.FindSubmatch(versions)[1]) + ".tar.xz", "base.config", "firecracker-LICENSE", "firecracker-NOTICE"} {
		files["kernel/"+f] = "from the kernel"
	}
	for _, p := range [][2]string{{"bash", "5-1"}, {"qemu", "1:9-1"}, {"glibc", "2-1"}, {"glib2.0", "3-1"}, {"tini", "4-1"}} {
		_, short, ok := strings.Cut(p[1], ":")
		if !ok {
			short = p[1]
		}
		at := "ubuntu/" + p[0] + "_" + short + "/" + p[0]
		files[at+".tar.xz"] = "source of " + p[0]
		files[at+".dsc"] = "Source: " + p[0] + "\nVersion: " + p[1] + "\nChecksums-Sha256:\n " + sum("source of "+p[0]) + " 9 " + p[0] + ".tar.xz\n"
	}
	_ = filepath.WalkDir(filepath.Join(r.dir, "image"), func(path string, d os.DirEntry, _ error) error {
		if d.Type().IsRegular() && !strings.HasSuffix(path, ".md") {
			raw, _ := os.ReadFile(path)
			name, _ := filepath.Rel(filepath.Join(r.dir, "image"), path)
			files["build/"+name] = string(raw)
		}
		return nil
	})
	signed := ""
	for name, content := range files {
		if strings.HasPrefix(name, "ubuntu/") {
			signed += sum(content) + "  " + name + "\n"
		}
	}
	r.write(filepath.Join(dir, "sources.sha256"), signed, 0o644)
	delete(files, without)
	var made bytes.Buffer
	w := tar.NewWriter(&made)
	for name, content := range files {
		if err := errors.Join(w.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content))}), func() error { _, err := w.Write([]byte(content)); return err }()); err != nil {
			r.Fatal(err)
		}
	}
	_ = w.Close()
	half := made.Len() / 2
	r.write(filepath.Join(dir, "sources/sources-"+filepath.Base(dir)+".tar.01"), made.String()[:half], 0o644)
	r.write(filepath.Join(dir, "sources/sources-"+filepath.Base(dir)+".tar.02"), made.String()[half:], 0o644)
}

func (r *repo) built() string { return filepath.Join(r.home, ".cache/homerun-build/out/x86_64") }

// An image goes out with its complete source and all notices, or not at all.
func TestImageNeedsItsSourcesAndNotices(t *testing.T) {
	r := clone(t)
	const dry = "DRY RUN"
	refused := func(want string) {
		t.Helper()
		out, err := r.run("release/publish.sh", "--image", "x86_64")
		if err == nil || !strings.Contains(out, want) || strings.Contains(out, dry) {
			t.Errorf("no %q in %v:\n%s", want, err, out)
		}
	}
	r.build("x86_64")
	r.want(r.must("release/publish.sh", "--image", "x86_64"), dry, "the sources are complete: 5 source packages", "homerun job image",
		"sources-x86_64.tar.01", "sources-x86_64.tar.02", "SOURCES.md", "THIRD-PARTY.txt", "GPL-2.0.txt", "LGPL-2.1.txt")
	for _, f := range []string{"kernel/kernel.config", "kernel/base.config", "ubuntu/qemu_9-1/qemu.dsc", "ubuntu/glibc_2-1/glibc.tar.xz", "go/example.org_part@v1.0.0.zip"} {
		r.source(r.built(), f)
		refused(map[bool]string{true: "the source of qemu 1:9-1 is missing", false: f + " is missing"}[strings.HasSuffix(f, ".dsc")])
	}
	r.source(r.built(), "")
	_ = os.Remove(filepath.Join(r.built(), "sources/sources-x86_64.tar.01"))
	refused("not complete")
	_ = os.RemoveAll(filepath.Join(r.built(), "sources"))
	refused("the sources are missing")

	r.build("x86_64")
	notices, _ := os.ReadFile(filepath.Join(r.built(), "licences.txt"))
	r.write(filepath.Join(r.built(), "licences.txt"), strings.Replace(string(notices), "yq/copyright", "yq/readme", 1), 0o644)
	refused("another build")
	r.together(r.built())
	refused("lacks the notice yq/copyright")

	// GitHub's runner must not be passed on, wherever it is in the image.
	for _, f := range []string{"opt/actions-runner/run.sh", "opt/actions-runner/bin/System.Net.Http.Formatting.dll", "home/runner/bin/Runner.Listener",
		"srv/System.Net.Http.Formatting.dll", "usr/share/doc/actions-runner/copyright"} {
		r.build("x86_64")
		r.write(filepath.Join(r.built(), "files.txt"), "usr/lib/ci-runners/agent\n"+f+"\n", 0o644)
		r.together(r.built())
		refused("the image contains GitHub's runner")
	}
	r.write(filepath.Join(r.built(), "files.txt"), "", 0o644)
	r.together(r.built())
	refused("files.txt does not say")
	// Nor may the image name another one than the source does.
	for _, change := range [][2]string{{`"contract":2`, `"contract":1`}, {`"runner":{`, `"other":{`}, {`"arch"`, `"runner_version":"2.1.0","arch"`}, {`"runner":{"version":"2`, `"runner":{"version":"3`}} {
		r.build("x86_64")
		path := filepath.Join(r.built(), "manifest.json")
		manifest, _ := os.ReadFile(path)
		if !strings.Contains(string(manifest), change[0]) {
			t.Fatalf("%s has no %s", manifest, change[0])
		}
		r.write(path, strings.Replace(string(manifest), change[0], change[1], 1), 0o644)
		r.together(r.built())
		refused("does not name GitHub's runner")
	}
}

// The image of one kind of machine is refused as strictly as that of the other.
func TestEachImageNeedsItsOwnSources(t *testing.T) {
	r := clone(t)
	r.build("x86_64")
	refused := func(want string) {
		t.Helper()
		out, err := r.run("release/publish.sh", "--image", "arm64,x86_64")
		if err == nil || !strings.Contains(out, want) || strings.Contains(out, "DRY RUN") {
			t.Errorf("no %q in %v:\n%s", want, err, out)
		}
	}
	refused("run image/build.sh --without-runner arm64")
	r.build("arm64")
	arm := filepath.Join(filepath.Dir(r.built()), "arm64")
	out := r.must("release/publish.sh", "--image", "arm64,x86_64")
	r.want(out, "other parts, for arm64", "other parts, for x86_64", "rootfs-arm64.img", "rootfs-x86_64.img", "packages-arm64.txt", "kernel-arm64.config",
		"sources-arm64.tar.02", "sources-x86_64.tar.02", `+      "arm64": {`, `+      "x86_64": {`, "DRY RUN")

	r.source(arm, "ubuntu/glibc_2-1/glibc.tar.xz")
	refused("the image for arm64 is not published")
	r.source(arm, "")
	r.write(filepath.Join(arm, "files.txt"), "usr/lib/ci-runners/agent\nopt/actions-runner/run.sh\n", 0o644)
	r.together(arm)
	refused("the image contains GitHub's runner")
	r.build("arm64")
	if err := errors.Join(os.RemoveAll(r.built()), os.CopyFS(r.built(), os.DirFS(arm))); err != nil {
		t.Fatal(err)
	}
	refused("has an image for arm64, not x86_64")
	_ = os.RemoveAll(r.built())
	r.build("x86_64")
	version := regexp.MustCompile(`(?m)^IMAGE_VERSION=.*$`)
	raw, _ := os.ReadFile(filepath.Join(arm, "manifest.json"))
	older := regexp.MustCompile(`"image_version":"[^"]*"`).ReplaceAll(raw, []byte(`"image_version":"2026.01.01"`))
	r.write(filepath.Join(arm, "manifest.json"), string(older), 0o644)
	r.together(arm)
	refused("the image built for arm64 is version 2026.01.01")
	raw, _ = os.ReadFile(filepath.Join(r.dir, "image/versions.env"))
	r.write(filepath.Join(r.dir, "image/versions.env"), string(version.ReplaceAll(raw, []byte("IMAGE_VERSION=2099.01.01"))), 0o644)
	refused("was built with another versions.env")
}

// A list has one version of the image. Leaving out a kind of machine takes its image
// away from new machines, so it must be a choice.
func TestNoMachineLosesItsImageByMistake(t *testing.T) {
	r := clone(t)
	r.build("x86_64")
	r.build("arm64")
	refused := func(want string, args ...string) {
		t.Helper()
		out, err := r.run("release/publish.sh", args...)
		if err == nil || !strings.Contains(out, want) || strings.Contains(out, "DRY RUN") {
			t.Errorf("%v: no %q in %v:\n%s", args, want, err, out)
		}
	}
	const only = "leave out --only"
	refused(only, "--image", "arm64", "--only") // there is no list
	r.lists("2026.01.01", "x86_64")
	refused("the list has an image for x86_64, too", "--image", "arm64")
	r.want(r.must("release/publish.sh", "--image", "x86_64"), "DRY RUN")
	refused(only, "--image", "x86_64", "--only")
	refused(only, "--image", "x86_64,arm64", "--only")
	r.lists("2026.01.01", "arm64", "x86_64")
	refused("the list has an image for arm64, too", "--image", "x86_64")
	refused("the list has an image for x86_64, too", "--image", "arm64")
	out := r.must("release/publish.sh", "--image", "x86_64", "--only")
	r.want(out, "THE LIST LOSES ITS VM IMAGE FOR arm64", `-      "arm64": {`, "DRY RUN")
	if strings.Contains(out, "rootfs-arm64.img") {
		t.Error(out)
	}
	r.want(r.must("release/publish.sh", "--image", "x86_64,arm64"), "DRY RUN")

	refused("--only goes with --image", "--program", "v1.0.0", "--only")
	for _, bad := range []string{"", "arm", "amd64", "arm64,arm64", "arm64,", "arm64 x86_64", "arm64,x86_64,arm64"} {
		refused("name the kinds of machines", "--image", bad)
	}
}

func TestDryRunChangesNothing(t *testing.T) {
	r := clone(t)
	r.build("x86_64")
	r.write(filepath.Join(r.bin, "gh"), "#!/bin/sh\necho \"$*\" >>"+r.log+"\nexit 1\n", 0o755)
	out := r.must("release/publish.sh", "--program", "v1.2.3", "--image", "x86_64")
	r.want(out, "homerun-linux-arm64", "homerun-root-linux-amd64", "rootfs-x86_64.img", `+  "format": 1`, "DRY RUN: nothing was published")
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
	r.build("x86_64")
	r.build("arm64")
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
	if !ok || len(x.Image.Manifests) != 2 || (m.Runner == nil || m.RunnerVersion != "") {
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
	for _, f := range []string{"v1.2.3/LICENSE", "v1.2.3/THIRD-PARTY.txt", x.Image.Tag + "/LICENSE", x.Image.Tag + "/SOURCES.md", x.Image.Tag + "/GPL-2.0.txt",
		x.Image.Tag + "/THIRD-PARTY.txt", x.Image.Tag + "/sources-x86_64.tar.02", x.Image.Tag + "/sources-arm64.tar.02"} {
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

// A newcomer has no VM image yet. Setup downloads it if the signed list has one for this
// kind of machine, and fails otherwise.
func TestInstallNamesTheNextStep(t *testing.T) {
	r := clone(t)
	const skip = `so skip step 3 of "Quick start"`
	const first, last = `has to build its VM image, once. That is step 3 of "Quick start" in README.md`, "Now run:"
	on := func(machine string, download bool) {
		t.Helper()
		r.write(filepath.Join(r.bin, "uname"), "#!/bin/sh\ncase $1 in -m) echo "+machine+" ;; *) echo Linux ;; esac\n", 0o755)
		out := r.must("./install")
		if strings.Contains(out, "Setup downloads the VM image, "+skip) != download || strings.Contains(out, last) != download || strings.Contains(out, first) == download {
			t.Errorf("%s, download %v:\n%s", machine, download, out)
		}
	}
	on("x86_64", false) // no list
	r.lists("2026.01.01", "x86_64")
	on("x86_64", true)
	on("aarch64", false)
	r.lists("2026.01.02", "arm64", "x86_64")
	on("x86_64", true)
	on("aarch64", true)
	r.lists("2026.01.03", "arm64")
	on("x86_64", false)
	if err := os.Remove(filepath.Join(r.dir, release.SignaturePath)); err != nil { // as release/publish.sh leaves it
		t.Fatal(err)
	}
	on("aarch64", false)
	if arch := runtime.GOARCH; arch == "amd64" {
		r.build("x86_64")
	} else {
		r.build(arch)
	}
	out := r.must("./install")
	r.want(out, "A VM image is here already, in ")
	r.want(out, skip)
	if !strings.Contains(out, last) || strings.Contains(out, first) || strings.Contains(out, "version is unknown") {
		t.Error(out)
	}
	if err := os.RemoveAll(filepath.Join(r.dir, ".git")); err != nil {
		t.Fatal(err)
	}
	r.want(r.must("./install"), "version is unknown")
}
