//go:build vm && linux

package firecracker

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RamonEspinosa/homerun/internal/ghrunner"
	"github.com/RamonEspinosa/homerun/internal/image"
	"github.com/RamonEspinosa/homerun/internal/network/rootless"
	"github.com/RamonEspinosa/homerun/internal/runner"
)

// TestFirstRunnerInVMs opens the gate with an image that has no runner, as setup and the
// service do: the real check of the network block, the real download from GitHub, and
// its trial. It signs in nowhere, so no job comes.
//
//	image/build.sh --without-runner
//	HOMERUN_IMAGE_DIR=... HOMERUN_TOOLS_DIR=... go test -tags vm -v -timeout 30m -run FirstRunnerInVMs ./internal/firecracker
func TestFirstRunnerInVMs(t *testing.T) {
	tools, dir := os.Getenv("HOMERUN_TOOLS_DIR"), t.TempDir()
	img, err := image.Open(os.Getenv("HOMERUN_IMAGE_DIR"))
	if err != nil {
		t.Fatal(err)
	}
	if img.Runner == nil {
		t.Skip("this image has a runner inside")
	}
	right := *img.Runner
	n := rootless.New(filepath.Join(dir, "net"), func() (string, error) { return image.Tool(tools, "slirp4netns") }, []string{"o/r"})
	open := func() *Backend {
		b := New(Options{Net: n, Dir: dir, KeepDiskMB: 3 << 10, Log: slog.New(slog.NewTextHandler(os.Stderr, nil)),
			Runners: ghrunner.Open(filepath.Join(dir, "runner")), Files: func() (f Files, err error) {
				f.Image = img
				f.Firecracker, err = image.Tool(tools, "firecracker")
				return f, err
			}, FilesIn: func(string) (Files, error) {
				f, err := image.Tool(tools, "firecracker")
				return Files{Image: img, Firecracker: f}, err
			}})
		t.Cleanup(b.Close)
		return b
	}

	wrong := right
	wrong.SHA256 = strings.Repeat("0", 64)
	img.Runner = &wrong
	b := open()
	if err := runner.Gate(t.Context(), b); !errors.Is(err, runner.ErrUnprepared) || !errors.Is(err, ghrunner.ErrWrong) {
		t.Fatalf("a wrong checksum: %v", err)
	}
	if s := b.o.Runners.Read(); s.Good != nil {
		t.Fatalf("%+v", s)
	}
	b.Close()

	// The same image as an update: the one that is installed is broken, so the network
	// block has not been checked. Nothing is downloaded a second time after it.
	img.Runner = &right
	b = open()
	b.o.Files = func() (Files, error) { return Files{}, errors.New("damaged") }
	if err := b.PrepareImage(t.Context(), "", false); err != nil {
		t.Fatal(err)
	}
	if s := b.o.Runners.Read(); s.Ahead == nil || s.Good != nil || b.proven {
		t.Fatalf("%+v, jobs may run: %v", s, b.proven)
	}
	b.Close()

	b = open()
	b.fetch = func(context.Context, ghrunner.Release, string) error { return errors.New("it is here already") }
	if err := runner.Gate(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	v, err := b.boot(t.Context(), b.newID(), 2, 2048)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.run(t.Context(), request{Script: `set -e; cd /opt/actions-runner; bin/Runner.Listener --version; docker info > /dev/null; echo done`}); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if _, err := v.c.expect(t.Context(), "finished", func(s string) { out.WriteString(s) }); err != nil {
		t.Error(err)
	}
	if err := v.Destroy(context.Background()); err != nil {
		t.Error(err)
	}
	if got := out.String(); v.RunnerVersion != right.Version || got != right.Version+"\ndone\n" {
		t.Errorf("%s: %q", v.RunnerVersion, got)
	}
}
