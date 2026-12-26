//go:build vm && linux

package firecracker

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/ghrunner"
	"github.com/RamonEspinosa/homerun/internal/image"
	"github.com/RamonEspinosa/homerun/internal/network/rootless"
	"github.com/RamonEspinosa/homerun/internal/runner"
)

// TestRunnerInVMs gets GitHub's newest runner as the service would: it asks GitHub,
// makes a disk in a VM, tries it in another one, and gives it to VMs beside the drives
// of a cache. It signs in nowhere, so no job comes. The image is taken for one with an
// old runner.
//
//	HOMERUN_IMAGE_DIR=... HOMERUN_TOOLS_DIR=... go test -tags vm -v -timeout 30m -run RunnerInVMs ./internal/firecracker
func TestRunnerInVMs(t *testing.T) {
	tools, dir := os.Getenv("HOMERUN_TOOLS_DIR"), t.TempDir()
	n := rootless.New(filepath.Join(dir, "net"), func() (string, error) { return image.Tool(tools, "slirp4netns") }, []string{"o/r"})
	store := ghrunner.Open(filepath.Join(dir, "runner"))
	b := New(Options{Net: n, Dir: dir, KeepDiskMB: 3 << 10, Log: slog.New(slog.NewTextHandler(os.Stderr, nil)), Runners: store, Files: func() (f Files, err error) {
		if f.Image, err = image.Open(os.Getenv("HOMERUN_IMAGE_DIR")); err == nil {
			f.Image.RunnerVersion = "2.300.0"
			f.Firecracker, err = image.Tool(tools, "firecracker")
		}
		return f, err
	}})
	t.Cleanup(b.Close)
	b.runnerTimes.Step, b.runnerTimes.Settle = time.Second, 0
	if p, err := b.ProveBlocked(t.Context()); err != nil {
		t.Fatal(err)
	} else if err := p.Check(); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	if err := b.Configure(runner.Setup{Limit: 1, CPUs: 2, MemoryMB: 2048, KeepRunner: true, Targets: []string{"o/r"}}); err != nil {
		t.Fatal(err)
	}
	for ; store.Read().Next == nil; time.Sleep(time.Second) {
		if s := store.Read(); len(s.Bad) > 0 || s.Problem != "" || time.Since(began) > 20*time.Minute {
			t.Fatalf("%+v", s)
		}
	}
	next := *store.Read().Next
	t.Logf("runner %s: %d MB, after %s", next.Version, next.Disk.Size>>20, time.Since(began).Round(time.Second))

	// A job's VM: the disk comes after those of the cache, and the job may write.
	const script = `set -e; cd /opt/actions-runner; bin/Runner.Listener --version; stat -f -c %T .; echo x > .runner; docker info > /dev/null; echo done`
	v, err := b.boot(t.Context(), b.newID(), 2, 2048)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.run(t.Context(), request{Script: script}); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if _, err := v.c.expect(t.Context(), "finished", func(s string) { out.WriteString(s) }); err != nil {
		t.Error(err)
	}
	if err := v.Destroy(context.Background()); err != nil {
		t.Error(err)
	}
	if got := out.String(); v.RunnerVersion != next.Version || !strings.HasPrefix(got, next.Version+"\n") || !strings.HasSuffix(got, "done\n") {
		t.Errorf("%s: %q", v.RunnerVersion, got)
	}
	// The test job checks what jobs get after the first one worked.
	b.changeRunners(func(s *ghrunner.State) { s.Good, s.Next = s.Next, nil })
	if err := b.TestJob(t.Context(), 2, 2048); err != nil {
		t.Error(err)
	}
	// A runner that does not start must be noticed.
	r := ghrunner.Release{Version: "2.999.0"}
	bad := next
	if out, err := b.runScriptWith(t.Context(), tryScriptOf(r.Version, &bad)); err == nil && strings.Contains(out, ghrunner.Works(r.Version)) {
		t.Errorf("another version passed: %q", out)
	}
}

func tryScriptOf(version string, r *ghrunner.Runner) script {
	return script{text: ghrunner.Try(version), cpus: 1, memoryMB: checkMemoryMB, runner: r}
}
