//go:build live && linux

package livetest

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/backend"
	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/dispatch"
	"github.com/RamonEspinosa/homerun/internal/githubapi"
	"github.com/RamonEspinosa/homerun/internal/runner"
)

// vmTwins makes two scale sets in one repo look like two repos, for jobs with
// runs-on: homerun-vm-a and homerun-vm-b.
type vmTwins struct{ twins }

func (p vmTwins) options(t config.Target) dispatch.Options {
	return dispatch.Options{Name: "homerun-vmtest-" + t.Repo, Label: "homerun-vm-" + t.Repo}
}

func (p vmTwins) Open(ctx context.Context, t config.Target, _ dispatch.Options, replace bool) (dispatch.Source, error) {
	return p.ScaleSets.Open(ctx, p.real, p.options(t), replace)
}

func (p vmTwins) Unregister(ctx context.Context, t config.Target, _ dispatch.Options) error {
	return p.ScaleSets.Unregister(ctx, p.real, p.options(t))
}

// oneRepo tells the backend which repo the twins really are, so that the test
// network checks the real name.
type oneRepo struct {
	runner.Backend
	real string
}

func (b oneRepo) Start(ctx context.Context, s runner.Spec) (runner.Instance, error) {
	s.Target = b.real
	return b.Backend.Start(ctx, s)
}

// TestVMs runs the real jobs of vm-test/ branches in real VMs on the rootless
// test network, which must pass the network check first. Besides the variables
// above it needs
//
//	HOMERUN_IMAGE_DIR, HOMERUN_TOOLS_DIR  the VM image, Firecracker and slirp4netns
//	HOMERUN_LIVE_MEMORY                   MB per VM, default 1536
//	HOMERUN_LIVE_PRESTART                 "off" or "auto", the default
//
// The repo needs a workflow for pushes to vm-test/ branches, whose jobs ask for
// homerun-vm-a, and for homerun-vm-b on branches vm-test/b*. Push branches
// vm-test/a1, vm-test/b1 and so on once it prints READY.
func TestVMs(t *testing.T) {
	e := setup(t)
	stopFile := os.Getenv("HOMERUN_LIVE_STOP")
	if stopFile == "" {
		t.Fatal("set HOMERUN_LIVE_STOP")
	}
	memory := 1536
	if v := os.Getenv("HOMERUN_LIVE_MEMORY"); v != "" {
		memory, _ = strconv.Atoi(v)
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	paths := config.Paths{StateDir: t.TempDir()}
	b := oneRepo{backend.New(backend.Options{Paths: paths, Log: log, TestRepos: []string{e.target.String()},
		GitHub: func() (*githubapi.Client, error) { return e.api, nil }}), e.target.String()}
	defer func() {
		b.Close()
		if err := backend.Remove(context.Background(), paths); err != nil {
			t.Error(err)
		}
	}()
	store, err := dispatch.OpenStore(filepath.Join(paths.StateDir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	d, err := dispatch.New(ctx, b, store, dispatch.DefaultTiming, log)
	if err != nil {
		t.Fatal(err) // above all when the network check fails
	}
	log.Info("the network check passed")
	err = b.Configure(runner.Setup{Limit: 1, CPUs: 2, MemoryMB: memory, Cache: true, Prestart: os.Getenv("HOMERUN_LIVE_PRESTART") != "off", Targets: []string{e.target.String()}})
	if err != nil {
		t.Fatal(err)
	}
	p := vmTwins{twins{&dispatch.ScaleSets{Cred: e.cred, API: e.api, Log: log}, e.target}}
	one, two := config.Target{Owner: "twin", Repo: "a"}, config.Target{Owner: "twin", Repo: "b"}
	defer func() { // whatever happens
		for _, x := range []config.Target{one, two} {
			if err := p.Unregister(context.Background(), x, dispatch.Options{}); err != nil {
				t.Error(err)
			}
		}
	}()
	d.Apply(e.plan(p, "homerun-vmtest", one, two))
	for end := time.Now().Add(time.Minute); ; time.Sleep(time.Second) {
		if ts, _ := d.Status(); listening(ts[0]) && listening(ts[1]) {
			break
		}
		if time.Now().After(end) {
			t.Fatal("not listening")
		}
	}
	log.Info("READY")
	for {
		if _, err := os.Stat(stopFile); err == nil {
			break
		}
		time.Sleep(time.Second)
	}
	d.Apply(e.plan(p, "homerun-vmtest")) // like `repo remove`: running jobs finish
	for end := time.Now().Add(15 * time.Minute); len(store.Targets()) > 0; time.Sleep(time.Second) {
		if time.Now().After(end) {
			t.Fatal("the targets were not unregistered")
		}
	}
	e.noRunnersLeft("homerun-vmtest")
	stop()
	d.Wait()
}
