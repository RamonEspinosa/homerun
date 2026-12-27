//go:build linux

package release_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Whoever gets the program must get the licences of what is compiled into it.
func TestLicencesOfAllModulesAreThere(t *testing.T) {
	cmd := exec.Command("./notices.sh")
	cmd.Stderr = os.Stderr
	want, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	have, err := os.ReadFile("THIRD-PARTY.txt")
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range strings.Split(string(want), "\n"+strings.Repeat("=", 80)+"\n")[1:] {
		if !strings.Contains(string(have), part) {
			name, _, _ := strings.Cut(part, "\n")
			t.Errorf("THIRD-PARTY.txt lacks %s, or has it for another version", name)
		}
	}
	if string(have) != string(want) {
		t.Error("run: mise exec -- release/notices.sh > release/THIRD-PARTY.txt")
	}
}

// An offer of source is only as good as its versions.
func TestSourcesNameTheVersionsOfTheImage(t *testing.T) {
	sources, err := os.ReadFile("../image/SOURCES.md")
	if err != nil {
		t.Fatal(err)
	}
	versions, err := os.ReadFile("../image/versions.env")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"IMAGE_VERSION", "UBUNTU_SNAPSHOT", "KERNEL_VERSION", "KERNEL_SHA256", "DOCKER_CE_VERSION",
		"CONTAINERD_VERSION", "BUILDX_VERSION", "COMPOSE_VERSION", "NODE_VERSION", "GH_VERSION", "YQ_VERSION", "QEMU_VERSION", "TINI_VERSION"} {
		m := regexp.MustCompile(`(?m)^` + name + `=(\S+)$`).FindSubmatch(versions)
		if m == nil {
			t.Errorf("versions.env has no %s", name)
			continue
		}
		// Docker's packages carry an epoch and Ubuntu's name around their version.
		_, version, epoch := strings.Cut(string(m[1]), ":")
		if !epoch {
			version = string(m[1])
		}
		version, _, _ = strings.Cut(version, "-1~ubuntu")
		if !strings.Contains(string(sources), version) {
			t.Errorf("image/SOURCES.md does not name %s %s", name, version)
		}
	}
	for _, d := range []string{"yq", "actions-runner"} {
		if i, err := os.Stat("../image/rootfs/usr/share/doc/" + d + "/copyright"); err != nil || i.Size() < 500 {
			t.Errorf("the image would lack the licence of %s: %v", d, err)
		}
	}
}

// The list of what is in Docker's programs, gh and yq is made by a script that
// needs the internet, so this only finds that it was forgotten.
func TestNoticesAreForTheVersionsOfTheImage(t *testing.T) {
	notices, err := os.ReadFile("../image/rootfs/usr/share/doc/ci-runners/THIRD-PARTY.txt")
	if err != nil {
		t.Fatal(err)
	}
	versions, _ := os.ReadFile("../image/versions.env")
	for _, name := range []string{"DOCKER_CE_VERSION", "CONTAINERD_VERSION", "BUILDX_VERSION", "COMPOSE_VERSION", "GH_VERSION", "YQ_VERSION"} {
		line := regexp.MustCompile(`(?m)^` + name + `=\S+\n`).Find(versions)
		if line == nil || !strings.Contains(string(notices), "\n"+string(line)) {
			t.Errorf("run: mise exec -- python3 -I image/notices.py, because of %s", line)
		}
	}
	for _, part := range []string{"moby/moby", "opencontainers/runc", "Go, https://go.dev", "from the programs for x86_64 and\narm64."} {
		if !strings.Contains(string(notices), part) {
			t.Errorf("THIRD-PARTY.txt lacks %s", part)
		}
	}
	// The published image does not have the runner, so its notices would be wrong.
	if strings.Contains(string(notices), "Microsoft.AspNet.WebApi.Client") || strings.Contains(string(notices), "RUNNER_VERSION") {
		t.Error("THIRD-PARTY.txt has parts of GitHub's runner")
	}
	docs, _ := os.ReadFile("../image/rootfs/usr/share/doc/ci-runners/copyright")
	if !strings.Contains(string(docs), "homerun job image") || !strings.Contains(strings.Join(strings.Fields(string(docs)), " "), "not made or endorsed by Canonical or Docker") {
		t.Error("the image does not say whose it is")
	}
}

func TestScriptForTheNotices(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("no python3")
	}
	if out, err := exec.Command("python3", "-I", "../image/test/notices_test.py").CombinedOutput(); err != nil {
		t.Errorf("%v\n%s", err, out)
	}
}

func TestScriptForTheSources(t *testing.T) {
	for _, tool := range []string{"python3", "gpg", "gpgv"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip("no " + tool)
		}
	}
	if out, err := exec.Command("python3", "-I", "../image/test/sources_test.py").CombinedOutput(); err != nil {
		t.Errorf("%v\n%s", err, out)
	}
}

// Another repo can take over the address of this one, with a single new commit.
// Machines go by the number of a list, so the old list has to come along.
func TestACleanRepoGoesOnWithTheNumbers(t *testing.T) {
	r, folder := signing(t)
	r.build("x86_64")
	r.must("git", "push", "-q", "origin", "--delete", "list-1")
	r.must("git", "branch", "-q", "-D", "list-1")
	r.list("list-1", "--program", "v1.0.1", "--image", "x86_64")
	out, err := r.sign(folder, "1", "list-1")
	if err != nil {
		t.Fatal(out)
	}
	r.merge(out)

	// The new repo has the same address, and none of the commits before.
	hub := filepath.Join(r.home, "hub")
	r.must("mv", hub, hub+"-old")
	r.must("git", "init", "-q", "--bare", "-b", "main", hub)
	r.env = append(r.env, "GIT_COMMITTER_DATE="+time.Now().Add(time.Minute).Format(time.RFC3339))
	r.must("git", "checkout", "-q", "--orphan", "clean")
	r.must("git", "commit", "-q", "-m", "First public version")
	r.must("git", "branch", "-q", "-D", "main")
	r.must("git", "branch", "-q", "-m", "main")
	r.must("git", "push", "-q", "origin", "main")
	r.list("list-2", "--program", "v1.1.0")
	out, err = r.sign(folder, "2", "list-2")
	if err != nil {
		t.Fatal(out)
	}
	r.want(out, `+  "number": 2,`, "is NOT part of this version", "is exactly what commit", "Signed.")
	if strings.Contains(out, "WHO MAY SIGN") {
		t.Error("the signers are the same:", out)
	}
	if strings.Contains(out, "NOT IN THIS REPO") {
		t.Error("the old commit is still in this clone:", out)
	}
}

// A new clone of the new repo has never seen the commit that was signed last. That
// must not look like a change of the signers, nor pass in silence.
func TestSignSaysWhenItCannotCompare(t *testing.T) {
	for _, changed := range []bool{false, true} {
		r, folder := signing(t)
		out, err := r.sign(folder, "1", "list-1")
		if err != nil {
			t.Fatal(out)
		}
		r.merge(out)
		hub := filepath.Join(r.home, "hub")
		r.must("mv", hub, hub+"-old")
		r.must("git", "init", "-q", "--bare", "-b", "main", hub)
		r.env = append(r.env, "GIT_COMMITTER_DATE="+time.Now().Add(time.Minute).Format(time.RFC3339))
		r.must("rm", "-rf", filepath.Join(r.dir, ".git"))
		r.must("git", "init", "-q", "-b", "main")
		r.must("git", "config", "user.name", "o")
		r.must("git", "config", "user.email", "o@example.com")
		r.must("git", "remote", "add", "origin", "https://github.com/o/project.git")
		signers := filepath.Join(r.dir, "internal/release/signers.txt")
		line, _ := os.ReadFile(signers)
		const stranger = "homerun-release ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA\n"
		if changed {
			r.write(signers, string(line)+stranger, 0o644)
		}
		r.must("git", "add", "-A")
		r.must("git", "commit", "-q", "-m", "First public version")
		r.must("git", "push", "-q", "origin", "main")
		r.list("list-2", "--program", "v1.1.0")
		if out, err = r.sign(folder, "2", "list-2"); err != nil {
			t.Fatal(out)
		}
		r.want(out, "IS NOT IN THIS REPO", "WHETHER WHO MAY SIGN HAS CHANGED", strings.TrimSpace(string(line)), "is exactly what commit", "Signed.")
		if strings.Contains(out, "fatal:") || strings.Contains(out, "this version changes WHO MAY SIGN") {
			t.Error("it blames something that it does not know:", out)
		}
		if strings.Contains(out, strings.TrimSpace(stranger)) != changed {
			t.Errorf("changed signers %v:\n%s", changed, out)
		}
	}
}

// If the commit signed last is there, a change of the signers is named as one.
func TestSignNamesAChangeOfTheSigners(t *testing.T) {
	r, folder := signing(t)
	out, err := r.sign(folder, "1", "list-1")
	if err != nil {
		t.Fatal(out)
	}
	r.merge(out)
	signers := filepath.Join(r.dir, "internal/release/signers.txt")
	line, _ := os.ReadFile(signers)
	r.write(signers, string(line)+"# another\n", 0o644)
	r.env = append(r.env, "GIT_COMMITTER_DATE="+time.Now().Add(time.Minute).Format(time.RFC3339))
	r.must("git", "commit", "-q", "-am", "signers")
	r.must("git", "push", "-q", "origin", "main")
	r.list("list-2", "--program", "v1.1.0")
	out, _ = r.sign(folder, "2", "list-2")
	r.want(out, "this version changes WHO MAY SIGN", strings.TrimSpace(string(line)), "Signed.")
	if strings.Contains(out, "NOT IN THIS REPO") {
		t.Error(out)
	}
}
