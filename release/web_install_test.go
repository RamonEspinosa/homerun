//go:build linux

package release_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/release"
)

const signersLine = "\nsigners='"

// The script that people pipe into a shell carries the signers by itself.
func TestWebInstallTrustsTheSame(t *testing.T) {
	script, err := os.ReadFile("../docs/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, _ := strings.Cut(string(script), signersLine)
	has, _, _ := strings.Cut(rest, "'")
	var want []string
	for line := range strings.SplitSeq(release.Signers, "\n") {
		if line != "" && line[0] != '#' {
			want = append(want, line)
		}
	}
	if has != strings.Join(want, "\n") {
		t.Errorf("docs/install.sh trusts\n%s\nand signers.txt\n%s", has, strings.Join(want, "\n"))
	}
	for _, text := range []string{release.Namespace, release.Signer} {
		if !strings.Contains(rest, text) {
			t.Errorf("docs/install.sh lacks %s", text)
		}
	}
}

// It installs what release/publish.sh published and the owner signed, and nothing else.
func TestWebInstall(t *testing.T) {
	r, _ := signing(t)
	key, web := filepath.Join(r.home, "key"), filepath.Join(r.home, "web")
	r.must("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "", "-f", key)
	pub, _ := os.ReadFile(key + ".pub")
	raw, _ := os.ReadFile("../docs/install.sh")
	start, rest, _ := strings.Cut(string(raw), signersLine)
	_, end, _ := strings.Cut(rest, "'")
	text := start + signersLine + release.Signer + " " + strings.TrimSpace(string(pub)) + "'" + end
	script := filepath.Join(r.home, "install.sh")
	r.write(script, text, 0o644)

	for _, name := range []string{"nft", "ip"} {
		r.write(filepath.Join(r.bin, name), "#!/bin/sh\n", 0o755)
	}
	r.write(filepath.Join(r.bin, "curl"), `#!/bin/sh
while [ $# -gt 0 ]; do case $1 in -o) out=$2; shift ;; https://*) url=$1 ;; esac; shift; done
case $url in
  https://raw.githubusercontent.com/RamonEspinosa/homerun/HEAD/release/*) from=`+web+`/${url##*/} ;;
  https://github.com/RamonEspinosa/homerun/releases/download/*) from=`+r.home+`/hub/${url#*/download/} ;;
  *) exit 6 ;;
esac
cp "$from" "$out" 2>/dev/null || exit 22
`, 0o755)
	list, err := exec.Command("/usr/bin/git", "-C", r.dir, "show", "refs/heads/list-1:"+release.IndexPath).Output()
	if err != nil {
		t.Fatal(err)
	}

	index, bin := filepath.Join(web, "index.json"), filepath.Join(r.home, ".local/bin")
	machine := func(name string) {
		r.write(filepath.Join(r.bin, "uname"), "#!/bin/sh\ncase $1 in -m) echo "+name+" ;; *) echo Linux ;; esac\n", 0o755)
	}
	sign := func(list string) {
		t.Helper()
		_ = os.RemoveAll(web)
		r.write(index, list, 0o644)
		r.must("ssh-keygen", "-q", "-Y", "sign", "-f", key, "-n", release.Namespace, index)
	}
	changed := func(change func(*release.Index)) string {
		t.Helper()
		x, err := release.Parse(list)
		if err != nil {
			t.Fatal(err)
		}
		change(&x)
		raw, _ := json.MarshalIndent(x, "", "  ")
		return string(raw) + "\n"
	}
	refused := func(what, want string) {
		t.Helper()
		out, err := r.run("sh", script)
		if err == nil || !strings.Contains(out, want) {
			t.Errorf("%s: %v\n%s", what, err, out)
		}
		if left, _ := os.ReadDir(bin); len(left) > 0 {
			t.Errorf("%s: it left %v", what, left)
		}
	}

	machine("x86_64")
	sign(changed(func(x *release.Index) { x.Expires = time.Now().Add(-time.Minute).Unix() }))
	refused("expired", "has expired")
	sign(changed(func(x *release.Index) { x.Format = 2 }))
	refused("another format", "too old")
	sign(changed(func(x *release.Index) { x.Program = nil }))
	refused("no program", "names no program")
	sign(changed(func(x *release.Index) { x.Program.Tag = "v9.9.9" }))
	refused("no such release", "could not download")
	sign(changed(func(x *release.Index) { delete(x.Program.Files, "linux-amd64") }))
	refused("not for this machine", "has no homerun for linux-amd64")
	sign(string(list))
	r.write(index, strings.Replace(string(list), "v1.0.0", "v1.0.1", 1), 0o644)
	refused("changed after it was signed", "does not have the owner's signature")
	r.must("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key+"2")
	_ = os.Remove(index + ".sig")
	r.must("ssh-keygen", "-q", "-Y", "sign", "-f", key+"2", "-n", release.Namespace, index)
	refused("signed by somebody else", "does not have the owner's signature")
	_ = os.Remove(index + ".sig")
	r.must("ssh-keygen", "-q", "-Y", "sign", "-f", key, "-n", "file", index)
	refused("signed for something else", "does not have the owner's signature")
	machine("riscv64")
	refused("another processor", "nothing is published for Linux on riscv64")

	// A release that was changed at GitHub.
	machine("x86_64")
	sign(string(list))
	root := filepath.Join(r.home, "hub/v1.0.0/homerun-root-linux-amd64")
	good, _ := os.ReadFile(root)
	r.write(root, string(good)+"# more\n", 0o755)
	refused("a changed file", "homerun-root is not what the owner signed")
	r.write(root, string(good), 0o755)

	// A download of the script that was cut short, wherever that was.
	for n := 0; n < len(text)-len("main \"$@\"\n"); n += 97 {
		r.write(filepath.Join(r.home, "cut.sh"), text[:n], 0o644)
		_, _ = r.run("sh", filepath.Join(r.home, "cut.sh"))
	}
	if left, _ := os.ReadDir(bin); len(left) > 0 {
		t.Errorf("a part of the script left %v", left)
	}

	for _, m := range []struct{ name, arch, image string }{{"x86_64", "amd64", "x86_64"}, {"aarch64", "arm64", "arm64"}} {
		machine(m.name)
		sign(string(list)) // exactly as publish.sh wrote it, without an image
		r.want(r.must("sh", script), "Downloading homerun v1.0.0", "No VM image is published", "homerun setup")
		for _, f := range []string{"homerun", "homerun-root"} {
			got, _ := os.ReadFile(filepath.Join(bin, f))
			want, _ := os.ReadFile(filepath.Join(r.home, "hub/v1.0.0", f+"-linux-"+m.arch))
			if len(want) == 0 || string(got) != string(want) {
				t.Errorf("%s on %s is %q", f, m.name, got)
			}
		}
		if out, err := r.run("sh", script); err == nil || !strings.Contains(out, "homerun update") {
			t.Errorf("a second time: %v\n%s", err, out)
		}
		if all, _ := os.ReadDir(bin); len(all) != 2 {
			t.Errorf("there is more than the program: %v", all)
		}
		_ = os.RemoveAll(bin)

		sign(changed(func(x *release.Index) {
			x.Image = &release.Image{Version: "2026.01.01", Tag: "image-2026.01.01",
				Manifests: map[string]json.RawMessage{m.image: json.RawMessage(`{"contract":2,"arch":"` + m.image + `"}`)}}
		}))
		out := r.must("sh", script)
		r.want(out, "To set up this machine, run:\n\n  homerun setup\n\nin a new terminal, or here:\n\n  "+bin+"/homerun setup")
		if strings.Contains(out, "No VM image") {
			t.Error(out)
		}
		_ = os.RemoveAll(bin)
	}

	// On a terminal it offers to go on with the setup. The script is not the answer.
	if _, err := exec.LookPath("script"); err != nil {
		t.Skip("no script, from util-linux")
	}
	for answer, starts := range map[string]bool{"": true, "y": true, "n": false} {
		c := exec.Command("script", "-qec", "cat "+script+" | sh", "/dev/null")
		c.Dir, c.Env, c.Stdin = r.dir, r.env, strings.NewReader(answer+"\n")
		raw, err := c.CombinedOutput()
		out := string(raw)
		// The program here is a script that prints its own path.
		if err != nil || !strings.Contains(out, "Set up this machine now? [Y/n]") ||
			strings.Contains(out, "\n"+bin+"/homerun\r\n") != starts || strings.Contains(out, "To set up this machine, run:") == starts {
			t.Errorf("the answer %q: %v\n%s", answer, err, out)
		}
		if all, _ := os.ReadDir(bin); len(all) != 2 {
			t.Errorf("there is more than the program: %v", all)
		}
		_ = os.RemoveAll(bin)
	}
	if raw, _ := os.ReadFile(filepath.Join(r.home, ".profile")); strings.Count(string(raw), bin) != 1 {
		t.Errorf("the profile: %s", raw)
	}
}
