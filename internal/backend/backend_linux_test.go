package backend

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/credential"
	"github.com/RamonEspinosa/homerun/internal/firecracker"
	"github.com/RamonEspinosa/homerun/internal/githubapi"
	"github.com/RamonEspinosa/homerun/internal/runner"
	"github.com/RamonEspinosa/homerun/internal/secret"
)

// A test leaves nothing running or on the disk once the real service works.
func TestProductionEndsWhatATestLeft(t *testing.T) {
	p := config.Paths{StateDir: t.TempDir()}
	dir := filepath.Join(p.StateDir, "test-vms")
	place := filepath.Join(dir, "net", "vm-old")
	_ = os.MkdirAll(place, 0o700)
	_ = config.WriteFile(filepath.Join(dir, "vms", "vm-old.json"), []byte(`{"runner":"m-1"}`))
	if left, err := Leftovers(p); err != nil || len(left) != 1 {
		t.Fatal(left, err)
	}
	b := New(Options{Paths: p, Log: slog.New(slog.DiscardHandler)})
	defer b.Close()
	if found, err := b.Recover(t.Context()); err != nil || len(found) != 0 {
		t.Error(found, err)
	}
	if left, err := Leftovers(p); err != nil || len(left) != 0 {
		t.Error(left, err)
	}
	if _, err := os.Stat(place); err == nil {
		t.Error("the VM's folder is still there")
	}
}

// checkVM looks for the test job by its method, and would skip it silently.
func TestBothNetworksRunTheTestJob(t *testing.T) {
	for _, repos := range [][]string{nil, {"o/r"}} {
		b := New(Options{Paths: config.Paths{StateDir: t.TempDir()}, Log: slog.New(slog.DiscardHandler), TestRepos: repos})
		if _, ok := b.(interface {
			TestJob(ctx context.Context, cpus, memoryMB int) error
		}); !ok {
			t.Errorf("%T has no test job", b)
		}
		b.Close()
	}
}

// Two mounts of one file system have the same device number, but no links
// between them. Only a namespace can mount something without root.
func TestTwoMountsOfOneDiskAreApart(t *testing.T) {
	dir := os.Getenv("HOMERUN_TEST_MOUNTS")
	if dir == "" {
		cmd := exec.Command("/proc/self/exe", "-test.run=^TestTwoMountsOfOneDiskAreApart$", "-test.v")
		cmd.Env = append(os.Environ(), "HOMERUN_TEST_MOUNTS="+t.TempDir())
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS,
			UidMappings: []syscall.SysProcIDMap{{HostID: os.Getuid(), Size: 1}},
			GidMappings: []syscall.SysProcIDMap{{HostID: os.Getgid(), Size: 1}},
		}
		out, err := cmd.CombinedOutput()
		if err != nil && len(out) == 0 {
			t.Skipf("no unprivileged namespaces here: %v", err)
		}
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return
	}
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	if err := errors.Join(os.Mkdir(a, 0o755), os.Mkdir(b, 0o755)); err != nil {
		t.Fatal(err)
	}
	if apart(a, b) {
		t.Error("two folders of one mount are apart")
	}
	if err := syscall.Mount(b, b, "", syscall.MS_BIND, ""); err != nil {
		t.Fatal(err)
	}
	if !apart(a, b) {
		t.Error("two mounts are not apart")
	}
	for _, d := range []string{a, b} {
		if left, _ := os.ReadDir(d); len(left) != 0 {
			t.Errorf("left in %s: %v", d, left)
		}
	}
}

func TestCachesFollowTheVMsToAnotherDrive(t *testing.T) {
	drive, err := os.MkdirTemp("/dev/shm", "homerun-test-")
	if err != nil {
		t.Skip(err)
	}
	defer os.RemoveAll(drive)
	state, err := os.MkdirTemp("/var/tmp", "homerun-test-") // on another file system
	if err != nil {
		t.Skip(err)
	}
	defer os.RemoveAll(state)
	o := Options{Paths: config.Paths{StateDir: state}, Log: slog.New(slog.DiscardHandler),
		GitHub: func() (*githubapi.Client, error) { return nil, errors.New("offline") }}
	card := filepath.Join(o.Paths.StateDir, "job-vms", firecracker.CacheDir)
	open := func() {
		t.Helper()
		s := caches(o, "job-vms")
		if s == nil {
			t.Fatal("no caches")
		}
		s.Close()
	}
	there := func(dir string) bool { _, err := os.Stat(dir + "/disks"); return err == nil }
	open()
	if !there(card) {
		t.Fatal("no caches in the usual place")
	}
	defer func(old string) { vmFiles = old }(vmFiles)
	vmFiles = drive
	if !apart(state, drive) {
		t.Skip("/var/tmp and /dev/shm are one file system here")
	}
	open()
	if !there(filepath.Join(drive, firecracker.CacheDir)) || there(card) {
		t.Error("the caches did not move to the drive, or stayed on the card, too")
	}
	if done, err := ClearCaches(o.Paths, "o/r"); done || err != nil { // it waits for the service
		t.Error(done, err)
	}
	if asked, _ := filepath.Glob(filepath.Join(drive, firecracker.CacheDir, "clear", "*")); len(asked) != 1 {
		t.Error("`cache clear` did not reach the drive")
	}
}

// The rule for public repos needs the person's word from the settings, as they are when
// the job comes.
func TestCachesOfAPublicRepo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"id":7,"private":false,"default_branch":"main"}`)
	}))
	defer srv.Close()
	defer func(old string) { githubapi.DefaultBase = old }(githubapi.DefaultBase)
	githubapi.DefaultBase = srv.URL
	d := t.TempDir()
	o := Options{Paths: config.Paths{ConfigDir: filepath.Join(d, "c"), StateDir: filepath.Join(d, "s")}, Log: slog.New(slog.DiscardHandler),
		GitHub: func() (*githubapi.Client, error) {
			return githubapi.New(credential.Credential{Token: secret.New("sample")}), nil
		}}
	s := caches(o, "job-vms")
	if s == nil {
		t.Fatal("no caches")
	}
	defer s.Close()
	set := config.Defaults()
	set.Repos = []string{"o/r"}
	n := 0
	gets := func(event string) error {
		n++
		dir := filepath.Join(d, fmt.Sprint("vm", n))
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		_, err := s.Attach(t.Context(), fmt.Sprint("r", n), "o/r", dir, runner.Job{Repo: "o/r", Name: "check", Event: event, Run: 1,
			Workflow: "o/r/.github/workflows/ci.yml@refs/heads/main"})
		return err
	}
	if err := config.Save(o.Paths, set); err != nil {
		t.Fatal(err)
	}
	if err := gets("push"); !errors.As(err, new(*githubapi.PublicError)) {
		t.Errorf("not allowed: %v", err)
	}
	set.AllowPublic("o/r", 7)
	if err := config.Save(o.Paths, set); err != nil {
		t.Fatal(err)
	}
	if err := gets("push"); err != nil {
		t.Errorf("allowed: %v", err)
	}
	if err := gets("pull_request"); err == nil {
		t.Error("a stranger's job got a cache")
	}
}
