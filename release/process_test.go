//go:build linux && process

// This builds three real versions and lets them update each other, with a loop
// in place of systemd and a stand-in for GitHub. It starts no VM: without an
// installed network block, jobs stay off. It takes about 3 minutes:
//
//	go test -tags process -run TestRealProcesses -v ./release
package release_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/credential"
	"github.com/RamonEspinosa/homerun/internal/image"
	"github.com/RamonEspinosa/homerun/internal/release"
	"github.com/RamonEspinosa/homerun/internal/release/fake"
	"github.com/RamonEspinosa/homerun/internal/secret"
)

func TestRealProcesses(t *testing.T) {
	if _, err := os.Stat("/usr/local/lib/" + app.Name); err == nil { // block.Lib is hidden from tests
		t.Skip("this machine is set up for real jobs")
	}
	srv, d := fake.New(t), t.TempDir()
	const pkg = "github.com/RamonEspinosa/homerun/internal/"
	// The real programs must trust the signer of this test, which is in a file that
	// is compiled in.
	replace := map[string]string{}
	overlay := filepath.Join(d, "overlay.json")
	instead := func(path, content string) {
		t.Helper()
		path, _ = filepath.Abs(path)
		to := filepath.Join(d, filepath.Base(path))
		_ = os.WriteFile(to, []byte(content), 0o600)
		replace[path] = to
		raw, _ := json.Marshal(map[string]any{"Replace": replace})
		if err := os.WriteFile(overlay, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	instead("../internal/release/signers.txt", fake.Owner().Line())
	build := func(version, commitTime string) map[string][]byte {
		t.Helper()
		out := filepath.Join(d, version)
		flags := "-s -w -X " + pkg + "app.Version=" + version + " -X " + pkg + "app.Built=release -X " + pkg + "app.CommitTime=" + commitTime +
			" -X " + pkg + "release.Open=test -X " + pkg + "app.Repo=o/project -X " + pkg + "githubapi.DefaultBase=" + srv.URL
		if raw, err := exec.Command("go", "build", "-trimpath", "-buildvcs=false", "-overlay", overlay, "-ldflags", flags, "-o", out, "../cmd/cli").CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, raw)
		}
		raw, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		return map[string][]byte{app.Name: raw, app.Name + "-root": []byte("root part " + version)}
	}
	one, two := build("v1", "1000"), build("v2", "2000")
	// The third one describes itself well, and crashes when it serves.
	raw, _ := os.ReadFile("../internal/service/tidy.go")
	instead("../internal/service/tidy.go", strings.Replace(string(raw), "seen := map", "panic(\"broken\")\n\tseen := map", 1))
	three := build("v3", "3000")

	exe := filepath.Join(d, "bin", app.Name)
	_ = os.Mkdir(filepath.Dir(exe), 0o700)
	_ = os.WriteFile(exe, one[app.Name], 0o755)
	_ = os.WriteFile(exe+"-root", one[app.Name+"-root"], 0o755)
	p := config.Paths{ConfigDir: filepath.Join(d, "config"), StateDir: filepath.Join(d, "state")}
	if err := config.Save(p, config.Defaults()); err != nil {
		t.Fatal(err)
	}
	if err := credential.Save(p, credential.Credential{Token: secret.New(fake.Token)}); err != nil {
		t.Fatal(err)
	}
	env := []string{"HOME=" + d, "PATH=/usr/bin:/bin", app.Env("CONFIG_DIR") + "=" + p.ConfigDir, app.Env("STATE_DIR") + "=" + p.StateDir}

	defer systemd(t, exe, env)()
	command := func(args ...string) (string, error) {
		c := exec.Command(exe, args...)
		c.Env = env
		out, err := c.CombinedOutput()
		t.Logf("$ homerun %s\n%s", strings.Join(args, " "), out)
		return string(out), err
	}
	installed := func(version string) {
		t.Helper()
		out, _ := command("--version")
		root, _ := os.ReadFile(exe + "-root")
		if !strings.Contains(out, version) || string(root) != "root part "+version {
			t.Fatalf("installed: %s and %s, not %s", out, root, version)
		}
	}
	time.Sleep(3 * time.Second)

	srv.Publish(release.Index{Program: srv.Program("v2", time.Unix(2000, 0), two)})
	if out, err := command("update"); err != nil || !strings.Contains(out, "updated to homerun v2") {
		t.Fatal(err)
	}
	installed("v2")
	srv.Publish(release.Index{Program: srv.Program("v3", time.Unix(3000, 0), three)})
	if out, err := command("update"); err == nil || !strings.Contains(out, "v3 was taken back") {
		t.Errorf("a version that crashes: %v", err)
	}
	installed("v2")
	// Right away: the command returns when the version before runs again.
	if out, _ := command("status"); !strings.Contains(out, "running, version v2") || !strings.Contains(out, "taken back") {
		t.Error("status does not tell")
	}
}

// systemd keeps the service of a machine running until the function that it returns
// is called, which also shows its log.
func systemd(t *testing.T, exe string, env []string) func() {
	t.Helper()
	stop, stopped := make(chan struct{}), make(chan struct{})
	log, _ := os.CreateTemp(t.TempDir(), "log")
	go func() { // systemd
		defer close(stopped)
		for {
			c := exec.Command(exe, "service")
			c.Env, c.Stderr = env, log
			ended := make(chan struct{})
			if err := c.Start(); err != nil {
				t.Error(err)
				return
			}
			go func() { _ = c.Wait(); close(ended) }()
			select {
			case <-ended:
			case <-stop:
				_ = c.Process.Signal(syscall.SIGTERM)
				<-ended
				return
			}
			select {
			case <-stop:
				return
			case <-time.After(time.Second):
			}
		}
	}()
	return func() {
		close(stop)
		<-stopped
		raw, _ := os.ReadFile(log.Name())
		for line := range strings.Lines(string(raw)) {
			if strings.Contains(line, "level=") || strings.HasPrefix(line, "panic") {
				t.Log(strings.TrimSpace(line))
			}
		}
	}
}

// Machines that run a version from before update to this source, by a list that no
// longer has a VM image, and go back if it crashes. The versions are the commits that
// real machines had, so this needs this repo's history.
// It takes about 5 minutes:
//
//	go test -tags process -run TestOlderVersions -v ./release
func TestOlderVersionsTakeThisOneAndGoBack(t *testing.T) {
	if _, err := os.Stat("/usr/local/lib/" + app.Name); err == nil {
		t.Skip("this machine is set up for real jobs")
	}
	srv := fake.New(t)
	build := func(source, version, built, commitTime string) map[string][]byte {
		t.Helper()
		module, _ := os.ReadFile(filepath.Join(source, "go.mod")) // older ones have another name
		line, _, _ := strings.Cut(string(module), "\n")
		pkg := strings.TrimPrefix(line, "module ") + "/internal/"
		signers := filepath.Join(source, "internal/release/signers.txt")
		if err := os.WriteFile(signers, []byte(fake.Owner().Line()), 0o600); err != nil {
			t.Fatal(err)
		}
		files := map[string][]byte{}
		for name, from := range map[string]string{app.Name: "./cmd/cli", app.Name + "-root": "./cmd/root"} {
			out := filepath.Join(source, "built-"+name)
			c := exec.Command("go", "build", "-trimpath", "-buildvcs=false", "-ldflags", "-X "+pkg+"app.Version="+version+" -X "+pkg+"app.Built="+built+" -X "+pkg+"app.CommitTime="+commitTime+
				" -X "+pkg+"release.Open=test -X "+pkg+"app.Repo=o/project -X "+pkg+"githubapi.DefaultBase="+srv.URL, "-o", out, from)
			c.Dir = source
			if raw, err := c.CombinedOutput(); err != nil {
				t.Fatalf("%v\n%s", err, raw)
			}
			files[name], _ = os.ReadFile(out)
		}
		return files
	}
	source := func(commit string) string {
		t.Helper()
		to := t.TempDir()
		if raw, err := exec.Command("sh", "-c", "cd .. && git archive "+commit+" | tar -x -C "+to).CombinedOutput(); err != nil || len(raw) > 0 {
			t.Skipf("no commit %s here: %s", commit, raw)
		}
		return to
	}
	older := map[string]map[string][]byte{}
	for commit, v := range map[string][2]string{"92c46a3": {"v0.1.0", "release"}, "b99d98e": {"source-b99d98e", "main"}, "06ed642": {"source-06ed642", "main"}} {
		older[v[0]] = build(source(commit), v[0], v[1], "1000")
	}
	now := source("HEAD")
	good := build(now, "v0.2.0", "release", "2000")
	tidy := filepath.Join(now, "internal/service/tidy.go")
	raw, _ := os.ReadFile(tidy)
	if err := os.WriteFile(tidy, []byte(strings.Replace(string(raw), "seen := map", "panic(\"broken\")\n\tseen := map", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	broken := build(now, "v0.2.0", "release", "2000")

	disk := []byte("disk")
	const version1 = "2026.12.24.1"
	first := release.Index{Number: 1, Image: srv.Image(version1, 1, disk)}
	installed := t.TempDir() // as image/build.sh leaves it
	for name, raw := range map[string][]byte{"manifest.json": first.Image.Manifests[image.Arch()], "vmlinux": []byte("kernel " + version1), "rootfs.img": disk} {
		if err := os.WriteFile(filepath.Join(installed, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for version, files := range older {
		for kind, next := range map[string]map[string][]byte{"good": good, "broken": broken} {
			t.Run(version+", "+kind, func(t *testing.T) {
				d := t.TempDir()
				exe := filepath.Join(d, "bin", app.Name)
				p := config.Paths{ConfigDir: filepath.Join(d, "config"), StateDir: filepath.Join(d, "state")}
				_ = os.Mkdir(filepath.Dir(exe), 0o700)
				for name, raw := range files {
					if err := os.WriteFile(filepath.Join(filepath.Dir(exe), name), raw, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := errors.Join(config.Save(p, config.Defaults()), credential.Save(p, credential.Credential{Token: secret.New(fake.Token)})); err != nil {
					t.Fatal(err)
				}
				env := []string{"HOME=" + d, "PATH=/usr/bin:/bin", app.Env("CONFIG_DIR") + "=" + p.ConfigDir, app.Env("STATE_DIR") + "=" + p.StateDir}
				run := func(args ...string) string {
					c := exec.Command(exe, args...)
					c.Env = env
					out, _ := c.CombinedOutput()
					t.Logf("$ homerun %s\n%s", strings.Join(args, " "), out)
					return string(out)
				}
				if _, _, err := image.Install(installed, image.Dir(p)); err != nil {
					t.Fatal(err)
				}
				srv.Publish(first)
				defer systemd(t, exe, env)()
				time.Sleep(3 * time.Second)
				if out := run("update"); !strings.Contains(out, "Up to date") { // it remembers list 1
					t.Fatal("list 1 is not what it has")
				}
				srv.Publish(release.Index{Number: 2, Program: srv.Program("v0.2.0", time.Unix(2000, 0), next)})
				want, wanted, says := "v0.2.0", next, "updated to homerun v0.2.0"
				if kind == "broken" {
					want, wanted, says = version, files, "v0.2.0 was taken back"
				}
				if out := run("update"); !strings.Contains(out, says) {
					t.Errorf("update does not say %q", says)
				}
				if out := run("status"); !strings.Contains(out, "running, version "+want) {
					t.Errorf("not running: %s", want)
				}
				for name, raw := range wanted {
					if on, _ := os.ReadFile(filepath.Join(filepath.Dir(exe), name)); !bytes.Equal(on, raw) {
						t.Errorf("%s is not that of %s", name, want)
					}
				}
				if img, err := image.Open(image.Dir(p)); err != nil || img.ImageVersion != version1 {
					t.Errorf("the image changed: %v %v", img.ImageVersion, err)
				}
			})
		}
	}
}
