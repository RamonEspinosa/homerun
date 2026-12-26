//go:build live

// Package livetest checks the GitHub side against the real service, with the
// fake runner backend: scale sets, sessions and runner registrations are real,
// but nothing ever connects as a runner, so no job code runs.
//
//	HOMERUN_LIVE_TOKEN_FILE  a private file with a token for the repo
//	HOMERUN_LIVE_REPO        owner/repo, private
//	HOMERUN_LIVE_STOP        a file; TestTwoRepos ends once it exists
//
// TestTwoRepos needs a workflow in that repo for pushes to live-test/ branches,
// with a job that asks for homerun-live-a on branches live-test/a*, and for
// homerun-live-b on others. Push live-test/a1, live-test/b1 and so on once it
// prints READY. Cancelling an assigned job's run stands for its end.
package livetest

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/credential"
	"github.com/RamonEspinosa/homerun/internal/dispatch"
	"github.com/RamonEspinosa/homerun/internal/githubapi"
	"github.com/RamonEspinosa/homerun/internal/runner/fake"
)

const label = "homerun-live-a"

type env struct {
	*testing.T
	api    *githubapi.Client
	cred   credential.Credential
	target config.Target
	log    *slog.Logger
}

func setup(t *testing.T) env {
	token, err := credential.ReadTokenFile(os.Getenv("HOMERUN_LIVE_TOKEN_FILE"))
	if err != nil {
		t.Fatal(err)
	}
	target, err := config.ParseTarget(os.Getenv("HOMERUN_LIVE_REPO"))
	if err != nil {
		t.Fatal(err)
	}
	c := credential.Credential{Token: token}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return env{t, githubapi.New(c), c, target, log}
}

func (e env) plan(p dispatch.Provider, name string, targets ...config.Target) dispatch.Plan {
	return dispatch.Plan{Provider: p, Options: dispatch.Options{Name: name, Label: label}, Targets: targets, Limit: 1}
}

func (e env) start(ctx context.Context) (*dispatch.Dispatcher, *dispatch.Store, *fake.Backend) {
	e.Helper()
	store, err := dispatch.OpenStore(filepath.Join(e.TempDir(), "state.json"))
	if err != nil {
		e.Fatal(err)
	}
	b := fake.New()
	d, err := dispatch.New(ctx, b, store, dispatch.DefaultTiming, e.log)
	if err != nil {
		e.Fatal(err)
	}
	return d, store, b
}

func (e env) wait(d *dispatch.Dispatcher, what string, limit time.Duration, ok func(dispatch.TargetStatus) bool) {
	e.Helper()
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(time.Second) {
		if ts, _ := d.Status(); len(ts) == 1 && ok(ts[0]) {
			return
		}
	}
	ts, rs := d.Status()
	e.Errorf("timed out: %s: %+v %+v", what, ts, rs)
}

func listening(t dispatch.TargetStatus) bool { return t.State == "listening" }

// noRunnersLeft checks with the REST API, independently of the scale set one.
func (e env) noRunnersLeft(name string) {
	e.Helper()
	rs, err := e.api.Runners(context.Background(), e.target)
	if err != nil {
		e.Error(err)
	}
	for _, r := range rs {
		if strings.HasPrefix(r.Name, name) {
			e.Errorf("left at GitHub: %+v", r)
		}
	}
	e.log.Info("REST API lists registered runners", "count", len(rs), "after", name)
}

func TestCredential(t *testing.T) {
	e := setup(t)
	if err := e.api.CheckTarget(context.Background(), e.target); err != nil {
		t.Fatal(err)
	}
	repos, err := e.api.ListRepos(context.Background())
	e.log.Info("credential works", "target", e.target.String(), "expires", e.api.TokenExpires(), "repos_offered", len(repos), "error", err)
}

// twins makes two scale sets in one repo look like two repos.
type twins struct {
	*dispatch.ScaleSets
	real config.Target
}

func (p twins) options(t config.Target) dispatch.Options {
	return dispatch.Options{Name: "homerun-livetest-" + t.Repo, Label: "homerun-live-" + t.Repo}
}

func (p twins) Allowed(ctx context.Context, _ config.Target) error {
	return p.ScaleSets.Allowed(ctx, p.real)
}

func (p twins) Open(ctx context.Context, t config.Target, _ dispatch.Options, replace bool) (dispatch.Source, error) {
	return p.ScaleSets.Open(ctx, p.real, p.options(t), replace)
}

func (p twins) Unregister(ctx context.Context, t config.Target, _ dispatch.Options) error {
	return p.ScaleSets.Unregister(ctx, p.real, p.options(t))
}

func TestTwoRepos(t *testing.T) {
	e := setup(t)
	stopFile := os.Getenv("HOMERUN_LIVE_STOP")
	if stopFile == "" {
		t.Fatal("set HOMERUN_LIVE_STOP")
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	p := twins{&dispatch.ScaleSets{Cred: e.cred, API: e.api, Log: e.log}, e.target}
	a, b := config.Target{Owner: "twin", Repo: "a"}, config.Target{Owner: "twin", Repo: "b"}
	defer func() { // whatever happens
		for _, x := range []config.Target{a, b} {
			if err := p.Unregister(context.Background(), x, dispatch.Options{}); err != nil {
				t.Error(err)
			}
		}
	}()
	d, store, backend := e.start(ctx)
	d.Apply(e.plan(p, "homerun-twins", a, b))
	for end := time.Now().Add(time.Minute); ; time.Sleep(time.Second) {
		if ts, _ := d.Status(); listening(ts[0]) && listening(ts[1]) {
			break
		}
		if time.Now().After(end) {
			t.Fatal("not listening")
		}
	}
	e.log.Info("READY")
	most := 0
	for {
		if _, err := os.Stat(stopFile); err == nil {
			break
		}
		ts, rs := d.Status()
		assigned := ts[0].Waiting + ts[0].Running + ts[1].Waiting + ts[1].Running
		if assigned > most || len(rs) > 1 {
			e.log.Info("new maximum", "assigned", assigned, "runners", len(rs))
			most = max(most, assigned)
		}
		time.Sleep(200 * time.Millisecond)
	}
	e.log.Info("RESULT", "most_jobs_assigned_at_once", most, "most_runners_at_once", backend.Peak, "runners_started", len(backend.Started))
	if backend.Peak > 1 {
		t.Error("more runners than the limit")
	}
	d.Apply(e.plan(p, "homerun-polling")) // like `repo remove`
	for end := time.Now().Add(3 * time.Minute); len(store.Targets()) > 0; time.Sleep(time.Second) {
		if time.Now().After(end) {
			t.Fatal("the targets were not unregistered")
		}
	}
	e.noRunnersLeft("homerun-twins")
	stop()
	d.Wait()
}

// TestDeletingSetRemovesRunners shows whether uninstall must remove runners
// before their scale set.
func TestDeletingSetRemovesRunners(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	p := &dispatch.ScaleSets{Cred: e.cred, API: e.api, Log: e.log}
	o := dispatch.Options{Name: "homerun-livetest-gone", Label: "homerun-live-gone"}
	src, err := p.Open(ctx, e.target, o, false)
	if err != nil {
		t.Fatal(err)
	}
	r, err := src.NewRunner(ctx, o.Name+"-1")
	if err != nil {
		t.Error(err)
	}
	before, err := e.api.Runners(ctx, e.target)
	e.log.Info("registered", "runners", before, "error", err)
	if _, err := p.Open(ctx, e.target, dispatch.Options{Name: o.Name, Label: "homerun-live-other"}, false); !errors.Is(err, dispatch.ErrReplace) {
		t.Errorf("a changed label: %v", err)
	}
	if err := p.Unregister(ctx, e.target, o); err != nil {
		t.Error(err)
	}
	after, err := e.api.Runners(ctx, e.target)
	e.log.Info("after deleting the scale set", "runners", after, "error", err)
	for _, x := range after {
		if x.ID == r.ID {
			t.Error("the runner is still registered")
		}
	}
	if err := p.Unregister(ctx, e.target, o); err != nil {
		t.Errorf("unregistering twice: %v", err)
	}
}

func TestPolling(t *testing.T) {
	e := setup(t)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	p := &dispatch.Polling{API: e.api, Every: 15 * time.Second}
	if err := e.api.CheckActions(ctx, e.target); err != nil {
		t.Skip(err)
	}
	d, store, b := e.start(ctx)
	d.Apply(e.plan(p, "homerun-polling", e.target))
	e.wait(d, "the queued jobs", time.Minute, func(t dispatch.TargetStatus) bool { return t.Waiting > 0 })
	for end := time.Now().Add(time.Minute); len(b.Live()) == 0 && time.Now().Before(end); time.Sleep(time.Second) {
	}
	e.log.Info("polling found the jobs", "runners_started", len(b.Live()))
	d.Apply(e.plan(p, "homerun-polling"))
	for end := time.Now().Add(3 * time.Minute); len(store.Targets()) > 0 && time.Now().Before(end); time.Sleep(time.Second) {
	}
	e.noRunnersLeft("homerun-polling")
}
