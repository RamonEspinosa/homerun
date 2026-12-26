package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/credential"
	"github.com/RamonEspinosa/homerun/internal/disk"
	"github.com/RamonEspinosa/homerun/internal/dispatch"
	"github.com/RamonEspinosa/homerun/internal/githubapi"
	"github.com/RamonEspinosa/homerun/internal/runner"
	"github.com/RamonEspinosa/homerun/internal/runner/fake"
	"github.com/RamonEspinosa/homerun/internal/secret"
)

func launch(t *testing.T, p config.Paths, b runner.Backend) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, p, use(b), slog.New(slog.DiscardHandler), Options{Every: 5 * time.Millisecond, GateWait: time.Hour})
	}()
	stopped := false
	stop = func() {
		if !stopped {
			stopped = true
			cancel()
			if err := <-done; err != nil {
				t.Error(err)
			}
		}
	}
	t.Cleanup(stop)
	return stop
}

func until(t *testing.T, p config.Paths, what string, ok func(Status) bool) Status {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(2 * time.Millisecond) {
		s, running, err := ReadStatus(p)
		if err == nil && running && ok(s) {
			return s
		}
		if time.Now().After(end) {
			t.Fatalf("timed out: %s: %+v %v %v", what, s, running, err)
		}
	}
}

func paths(t *testing.T) config.Paths {
	return config.Paths{ConfigDir: filepath.Join(folder(t), "c"), StateDir: filepath.Join(folder(t), "s")}
}

// folder is in memory if possible. These tests have time limits, and a busy SD
// card was seen to take 85 seconds to sync one small file.
func folder(t *testing.T) string {
	const memory = "/dev/shm"
	if free, err := disk.FreeMB(memory); err != nil || free < disk.KeepMB+256 {
		return t.TempDir()
	}
	d, err := os.MkdirTemp(memory, "service-test-")
	if err != nil {
		return t.TempDir()
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	return d
}

func TestClosedGateRegistersNothing(t *testing.T) {
	p := paths(t)
	stop := launch(t, p, &fake.Backend{ReadyErr: errors.New("no isolation")})
	until(t, p, "asks for setup", func(s Status) bool { return strings.Contains(s.Problem, "setup") })
	set := config.Defaults()
	set.AddRepo("o/r")
	set.MaxJobs = 3
	if err := config.Save(p, set); err != nil {
		t.Fatal(err)
	}
	until(t, p, "asks for a login", func(s Status) bool { return strings.Contains(s.Problem, "login") })
	if err := credential.Save(p, credential.Credential{Token: secret.New("sample")}); err != nil {
		t.Fatal(err)
	}
	s := until(t, p, "settings are read", func(s Status) bool { return s.Problem == "" && s.Limit == 3 })
	if !strings.Contains(s.JobsOff, "jobs are off") || len(s.Targets) != 0 {
		t.Errorf("%+v", s)
	}
	if left, _ := Registered(p); len(left) != 0 {
		t.Error("something was registered behind a closed gate")
	}
	if err := Run(context.Background(), p, func() runner.Backend { t.Error("a second service opened the backend"); return fake.New() }, slog.Default(), Options{}); !errors.Is(err, ErrRunning) {
		t.Errorf("a second service: %v", err)
	}
	stop()
	if _, running, _ := ReadStatus(p); running {
		t.Error("still shown as running")
	}
}

func TestSettingsChangesApplyLive(t *testing.T) {
	p := paths(t)
	set := config.Defaults()
	_ = config.Save(p, set)
	_ = credential.Save(p, credential.Credential{Token: secret.New("sample")})
	b := fake.New()
	launch(t, p, b)
	cached := set.Caches()
	limit := 0
	defer func() {
		if last := b.Setups[len(b.Setups)-1]; last.Limit != limit || last.CPUs != set.JobCPUs || !last.Prestart || last.Cache || b.Setups[0].Cache != cached {
			t.Errorf("the backend was told %+v", last)
		}
	}()
	first := until(t, p, "the gate is open", func(s Status) bool { return s.JobsOff == "" && s.Problem == "" && s.Limit > 0 })
	limit = first.Limit + 1 // another than this machine gets by itself, or nothing would be waited for
	set.MaxJobs, set.Cache = limit, config.CacheOff
	_ = config.Save(p, set)
	until(t, p, "the new limit", func(s Status) bool { return s.Limit == limit })
	_ = config.WriteFile(p.SettingsFile(), []byte("{broken"))
	until(t, p, "the problem", func(s Status) bool { return strings.Contains(s.Problem, "not valid") && s.Limit == limit })
}

func TestLeftJobs(t *testing.T) {
	now := time.Now()
	old := now.Add(-time.Hour)
	jobs := []githubapi.Job{
		{Status: "queued", Labels: []string{"CI-x"}, Created: old},
		{Status: "queued", Labels: []string{"ci-x"}, Created: now},
		{Status: "in_progress", Labels: []string{"ci-x"}, Created: old},
		{Status: "queued", Labels: []string{"ubuntu-latest"}, Created: old},
	}
	if n := left(jobs, "ci-x", now); n != 1 {
		t.Errorf("%d", n)
	}
	// No homerun takes these, however long they wait.
	jobs = append(jobs,
		githubapi.Job{Status: "queued", Labels: []string{"self-hosted", "CI-x"}, Created: old},
		githubapi.Job{Status: "queued", Labels: []string{"self-hosted", "ci-x"}, Created: now},
		githubapi.Job{Status: "queued", Labels: []string{"self-hosted", "gpu"}, Created: old},
		githubapi.Job{Status: "queued", Labels: []string{"self-hosted"}, Created: old})
	if n := mixed(jobs, "ci-x", now); n != 1 {
		t.Errorf("%d jobs with more labels", n)
	}
}

func TestUnwritableStatusDoesNotStopTheService(t *testing.T) {
	p := paths(t)
	_ = os.MkdirAll(filepath.Join(statusFile(p), "in the way"), 0o700)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := Run(ctx, p, use(&fake.Backend{ReadyErr: errors.New("no isolation")}), slog.New(slog.DiscardHandler), Options{Every: 5 * time.Millisecond, GateWait: time.Hour}); err != nil {
		t.Error(err)
	}
	if ctx.Err() == nil {
		t.Error("the service ended early")
	}
}

func TestForgetKeepsOtherFiles(t *testing.T) {
	p := paths(t)
	mine := filepath.Join(p.StateDir, "mine")
	for _, f := range []string{p.StateFile(), statusFile(p), p.LockFile(), mine} {
		if err := config.WriteFile(f, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := Forget(p); err != nil {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(p.StateDir); len(left) != 1 || left[0].Name() != "mine" {
		t.Errorf("left: %v", left)
	}
	_ = os.Remove(mine)
	if err := Forget(p); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p.StateDir); err == nil {
		t.Error("the empty folder stayed")
	}
}

func TestUnregisterLeavesTargetsWithRunners(t *testing.T) {
	p := paths(t)
	store, err := dispatch.OpenStore(p.StateFile())
	if err != nil {
		t.Fatal(err)
	}
	_ = store.AddTarget("o/a")
	_ = store.AddRunner("m-1", dispatch.RunnerRecord{Target: "o/a", ID: 1})
	_, err = Unregister(context.Background(), p, config.Defaults(), credential.Credential{}, "o/a")
	if err == nil || !strings.Contains(err.Error(), "running jobs") {
		t.Error(err)
	}
	if left, _ := Registered(p); len(left) != 1 {
		t.Error("the service can no longer finish the removal")
	}
}

// Uninstall must not stop at a repo that was deleted on GitHub.
func TestUnregisterForgetsARepoThatIsGone(t *testing.T) {
	works := 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" {
			w.WriteHeader(works)
			return
		}
		w.WriteHeader(404)
	}))
	defer srv.Close()
	old := githubapi.DefaultBase
	githubapi.DefaultBase = srv.URL
	defer func() { githubapi.DefaultBase = old }()
	p, s, c := paths(t), config.Defaults(), credential.Credential{Token: secret.New("sample")}
	s.Dispatch = config.DispatchPolling // scale sets always ask the real GitHub
	store, err := dispatch.OpenStore(p.StateFile())
	if err != nil {
		t.Fatal(err)
	}
	_ = store.AddTarget("o/gone")
	works = 401
	if _, err := Unregister(t.Context(), p, s, c, ""); err == nil {
		t.Error("a credential that does not work proves nothing")
	}
	if left, _ := Registered(p); len(left) != 1 {
		t.Error("forgotten too early")
	}
	works = 200
	notes, err := Unregister(t.Context(), p, s, c, "")
	if err != nil || len(notes) != 1 || !strings.Contains(notes[0], "o/gone was deleted or renamed, or") {
		t.Errorf("%q, %v", notes, err)
	}
	if left, _ := Registered(p); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
}

func TestRefusedRepoRegistersNothing(t *testing.T) {
	p := paths(t)
	set := config.Defaults()
	set.AddRepo("o/r")
	_ = config.Save(p, set)
	_ = credential.Save(p, credential.Credential{Token: secret.New("sample")})
	b := fake.New()
	b.ConfigureErr = errors.New("not for o/r")
	stop := launch(t, p, b)
	until(t, p, "the refusal", func(s Status) bool { return strings.Contains(s.Problem, "not for o/r") && len(s.Targets) == 0 })
	stop()
	if left, _ := Registered(p); len(left) != 0 {
		t.Error("a refused repo was registered")
	}
	if !b.Closed {
		t.Error("the backend was not closed")
	}
}

// Only a block that is known to be broken ends jobs; one that could not be
// checked does not.
func TestBrokenBlockEndsRunningJobs(t *testing.T) {
	for _, broken := range []bool{true, false} {
		p, b := paths(t), fake.New()
		if broken {
			b.Proof.Home = []runner.Probe{{Address: "router", Reached: true}}
		} else {
			b.Proof.Internet[0].Reached = false
		}
		_, _ = b.Start(context.Background(), runner.Spec{Name: "from before"})
		stop := launch(t, p, b)
		until(t, p, "the closed gate", func(s Status) bool { return s.JobsOff != "" && !strings.Contains(s.JobsOff, "just started") })
		stop()
		if left := len(b.Live()); (left == 0) != broken {
			t.Errorf("broken %v: %d left", broken, left)
		}
	}
}

// slow is a backend whose check of the network block takes a while.
type slow struct {
	*fake.Backend
	enter, leave chan struct{}
}

func (b *slow) ProveBlocked(ctx context.Context) (runner.Proof, error) {
	b.enter <- struct{}{}
	<-b.leave
	return b.Backend.ProveBlocked(ctx)
}

// Until the first check ends, the file from before a restart would say that all is well.
func TestStatusIsHonestDuringTheFirstCheck(t *testing.T) {
	p := paths(t)
	_ = config.Save(p, config.Defaults())
	_ = credential.Save(p, credential.Credential{Token: secret.New("sample")})
	before := Status{Version: "old", Updated: time.Now(), Isolation: "a firewall", Limit: 2, Saving: true,
		Targets: []dispatch.TargetStatus{{Name: "o/r", State: "listening"}}, Runners: []dispatch.RunnerStatus{{Target: "o/r"}}}
	if err := config.WriteJSON(statusFile(p), before); err != nil {
		t.Fatal(err)
	}
	b := &slow{fake.New(), make(chan struct{}), make(chan struct{})}
	launch(t, p, b)
	<-b.enter
	s, running, err := ReadStatus(p)
	if err != nil || !running || s.Version == "old" || !strings.Contains(s.JobsOff, "just started") || len(s.Targets) != 0 {
		t.Errorf("%+v %v %v", s, running, err)
	}
	// Uninstalling and updating look here for jobs that outlived the restart.
	if len(s.Runners) != 1 || !s.Saving {
		t.Errorf("forgot what may still run: %+v", s)
	}
	if !s.Starting || s.Started.IsZero() { // `update` waits for the end of this
		t.Errorf("does not say that it is starting: %+v", s)
	}
	close(b.leave)
	until(t, p, "the gate is open", func(now Status) bool {
		return now.JobsOff == "" && len(now.Runners) == 0 && !now.Starting && now.Started.Equal(s.Started)
	})
}

func TestADamagedStatusIsNotTakenForNoJobs(t *testing.T) {
	for name, content := range map[string]string{"empty": "", "cut off": `{"runners":[{"na`} {
		p := paths(t)
		if err := config.WriteFile(statusFile(p), []byte(content)); err != nil {
			t.Fatal(err)
		}
		b := &slow{fake.New(), make(chan struct{}), make(chan struct{})}
		stop := launch(t, p, b)
		<-b.enter
		if s, _, err := ReadStatus(p); err != nil || !strings.Contains(strings.Join(s.Hints, " "), "may still be running") {
			t.Errorf("%s: %+v %v", name, s, err)
		}
		close(b.leave)
		stop()
	}
}

func use(b runner.Backend) func() runner.Backend { return func() runner.Backend { return b } }

// Why a job ended stays visible after a restart, even while no job may run.
func TestEndedJobsAreShownAfterARestart(t *testing.T) {
	p := paths(t)
	old := Status{Endings: []dispatch.Ending{{At: time.Now().AddDate(0, 0, -30), Job: "old"}, {At: time.Now(), Repo: "o/r", Job: "test", Reason: dispatch.Reason{Why: "no memory"}}}}
	if err := config.WriteJSON(statusFile(p), old); err != nil {
		t.Fatal(err)
	}
	launch(t, p, &fake.Backend{ReadyErr: errors.New("no isolation")})
	s := until(t, p, "a new status", func(s Status) bool { return s.JobsOff != "" })
	if len(s.Endings) != 1 || s.Endings[0].Job != "test" {
		t.Errorf("%+v", s.Endings)
	}
}

func TestStatusHasEndedJobs(t *testing.T) {
	p := paths(t)
	store, err := dispatch.OpenStore(p.StateFile())
	if err == nil {
		err = store.SetEndings(func() []dispatch.Ending { return []dispatch.Ending{{At: time.Now(), Job: "test"}} })
	}
	if err != nil {
		t.Fatal(err)
	}
	launch(t, p, fake.New())
	until(t, p, "the ended job", func(s Status) bool { return len(s.Endings) == 1 && s.Endings[0].Job == "test" })
}

type listing struct{ *fake.Backend }

func (listing) RunningJobs() (map[string]runner.Job, error) {
	return map[string]runner.Job{"from before": {Repo: "o/r", Name: "test", Run: 7}}, nil
}

// Jobs from before a restart end when the first check finds the block broken.
func TestJobsEndedByABrokenBlockAtTheStartAreNoted(t *testing.T) {
	p, b := paths(t), fake.New()
	b.Proof.Home = []runner.Probe{{Address: "router", Reached: true}}
	_, _ = b.Start(context.Background(), runner.Spec{Name: "from before"})
	launch(t, p, listing{b})
	s := until(t, p, "the note", func(s Status) bool { return len(s.Endings) > 0 })
	if e := s.Endings[0]; len(s.Endings) != 1 || e.Job != "test" || e.Run != 7 || e.Why != runner.AllEnded {
		t.Errorf("%+v", s.Endings)
	}
	store, err := dispatch.OpenStore(p.StateFile())
	if err != nil || len(store.Endings()) != 1 {
		t.Errorf("saved %+v, %v", store.Endings(), err)
	}
}

// Each size is registered under a name of its own, also once it is not listed any more.
func TestUnregisterFindsASizeThatWasRemoved(t *testing.T) {
	var removed []string
	s := config.Defaults()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			removed = append(removed, r.URL.Path)
			w.WriteHeader(204)
			return
		}
		fmt.Fprintf(w, `{"runners":[{"id":1,"name":"%s-a"},{"id":2,"name":"homerun-large-%s-b"}]}`, s.ScaleSetName(), s.Machine)
	}))
	defer srv.Close()
	old := githubapi.DefaultBase
	githubapi.DefaultBase = srv.URL
	defer func() { githubapi.DefaultBase = old }()
	provider := &dispatch.Polling{API: githubapi.New(credential.Credential{Token: secret.New("sample")})}
	target, err := config.ParseID("o/r@large")
	if err != nil {
		t.Fatal(err)
	}
	if err := provider.Unregister(t.Context(), target, options(s, target.Pool)); err != nil || len(removed) != 1 || !strings.HasSuffix(removed[0], "/2") {
		t.Errorf("removed %q, %v", removed, err)
	}
}
