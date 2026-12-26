package service

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/credential"
	"github.com/RamonEspinosa/homerun/internal/dispatch"
	"github.com/RamonEspinosa/homerun/internal/ghrunner"
	"github.com/RamonEspinosa/homerun/internal/githubapi"
	"github.com/RamonEspinosa/homerun/internal/image"
	"github.com/RamonEspinosa/homerun/internal/release"
	releases "github.com/RamonEspinosa/homerun/internal/release/fake"
	"github.com/RamonEspinosa/homerun/internal/runner"
	"github.com/RamonEspinosa/homerun/internal/runner/fake"
	"github.com/RamonEspinosa/homerun/internal/secret"
	"github.com/RamonEspinosa/homerun/internal/update"
)

type updating struct {
	*testing.T
	p   config.Paths
	srv *releases.Server
	x   *update.Updater
	o   Options
}

// updatable is a machine with settings and version v1, for which v2 and an image
// are published.
func updatable(t *testing.T) *updating {
	version, built, at := app.Version, app.Built, app.CommitTime
	app.Version, app.Built, app.CommitTime = "v1", "release", "1000"
	t.Cleanup(func() { app.Version, app.Built, app.CommitTime = version, built, at })
	u := &updating{T: t, p: paths(t), srv: releases.New(t)}
	set := config.Defaults()
	if err := errors.Join(config.Save(u.p, set), credential.Save(u.p, credential.Credential{Token: secret.New("sample")})); err != nil {
		t.Fatal(err)
	}
	u.x = &update.Updater{Paths: u.p, Exe: filepath.Join(folder(t), app.Name),
		Source: func() (release.Source, error) { return u.srv.Source(), nil },
		Ask: func(context.Context, string) (update.About, error) {
			return update.About{Version: "v2", Contract: image.OldestContract, Newest: image.Contract}, nil
		}}
	files := map[string][]byte{app.Name: []byte("v2")}
	if runtime.GOOS == "linux" {
		files[app.Name+"-root"] = []byte("root v2")
	}
	for name := range files {
		_ = os.WriteFile(filepath.Join(filepath.Dir(u.x.Exe), name), []byte("v1"), 0o755)
	}
	u.srv.Publish(release.Index{Program: u.srv.Program("v2", time.Unix(2000, 0), files), Image: u.srv.Image("2027.01.01", image.OldestContract, []byte("disk"))})
	u.o = Options{Every: 5 * time.Millisecond, GateWait: 10 * time.Millisecond, OnlineWait: 10 * time.Millisecond, Updates: u.x,
		UpdateTiming: UpdateTiming{Every: time.Hour, Retry: time.Hour, Patient: time.Hour, Quiet: 20 * time.Millisecond,
			Prove: time.Hour, Hang: time.Hour, Alive: time.Hour}}
	return u
}

// run starts the service and returns a channel that gets its end.
func (u *updating) run(b runner.Backend) (ended chan error, stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	ended = make(chan error, 1)
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		ended <- Run(ctx, u.p, use(b), slog.New(slog.DiscardHandler), u.o)
	}()
	stop = func() { cancel(); <-gone }
	u.Cleanup(stop)
	return ended, stop
}

// restarts waits until the service ends by itself, as after an update.
func (u *updating) restarts(ended chan error) {
	u.Helper()
	select {
	case err := <-ended:
		if err != nil {
			u.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		s, _ := update.Read(u.p)
		u.Fatalf("the service did not restart: %+v", s)
	}
}

func (u *updating) wait(what string, ok func(update.State) bool) {
	u.Helper()
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(2 * time.Millisecond) {
		s, err := update.Read(u.p)
		if err == nil && ok(s) {
			return
		}
		if time.Now().After(end) {
			u.Fatalf("timed out: %s: %+v %v", what, s, err)
		}
	}
}

func (u *updating) has(version string) {
	u.Helper()
	if raw, _ := os.ReadFile(u.x.Exe); string(raw) != version {
		u.Errorf("%q is installed, not %s", raw, version)
	}
}

func TestServiceUpdatesItself(t *testing.T) {
	u := updatable(t)
	ended, _ := u.run(fake.New())
	u.restarts(ended)
	u.has("v2")
	if s, _ := update.Read(u.p); s.Trial == nil || s.Trial.Program != "v2" || s.Trial.Image != "2027.01.01" {
		t.Fatalf("%+v", s.Trial)
	}
	_, _ = u.run(fake.New())
	u.wait("confirmed", func(s update.State) bool { return s.Trial == nil })
	u.has("v2")
}

// `homerun update` may download at the same time. That is no reason to wait for long.
func TestTheServiceGoesOnAfterACommandWasBusy(t *testing.T) {
	u := updatable(t)
	var ended chan error
	if err := update.Files(u.p, func() error {
		ended, _ = u.run(fake.New())
		time.Sleep(300 * time.Millisecond)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	u.restarts(ended) // for the program, the image or both, whatever was here first
	if s, _ := update.Read(u.p); s.Trial == nil {
		t.Errorf("%+v", s)
	}
}

// The same if the command begins between the download of the program and of the image.
func TestTheServiceGetsTheImageAfterACommandWasBusy(t *testing.T) {
	u := updatable(t)
	if _, err := u.x.Look(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if err := u.x.GetProgram(t.Context()); err != nil {
		t.Fatal(err)
	}
	u.o.UpdateTiming.First = time.Hour
	var ended chan error
	if err := update.Files(u.p, func() error {
		ended, _ = u.run(fake.New())
		time.Sleep(300 * time.Millisecond)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	u.restarts(ended)
	if s, _ := update.Read(u.p); s.Trial == nil || s.Trial.Image != "2027.01.01" {
		t.Errorf("%+v", s.Trial)
	}
}

// The new version's check finds that jobs reach the home network.
func TestUpdateWithAHoleIsTakenBack(t *testing.T) {
	u := updatable(t)
	ended, _ := u.run(fake.New())
	u.restarts(ended)
	bad := fake.New()
	bad.Proof.Home = []runner.Probe{{Address: "192.168.1.1", Reached: true}}
	ended, _ = u.run(bad)
	u.restarts(ended)
	u.has("v1")
	s, _ := update.Read(u.p)
	if s.Trial != nil || len(s.Refused) != 2 || !strings.Contains(s.Last, "192.168.1.1") {
		t.Errorf("%+v", s)
	}
	// The old one goes on, and does not try the same again.
	ended, _ = u.run(fake.New())
	u.wait("a look", func(n update.State) bool { return n.Checked.After(s.Checked) })
	until(t, u.p, "jobs can run", func(s Status) bool { return s.JobsOff == "" })
	select {
	case <-ended:
		t.Error("the refused version was installed again")
	case <-time.After(100 * time.Millisecond):
	}
	u.has("v1")
}

type lacksRunner struct {
	*fake.Backend
	why error
}

func (b lacksRunner) Prepare(context.Context) error { return b.why }
func (b lacksRunner) Preparing() bool               { return false }

// The version before is the only one that works, also if jobs were off for a moment when
// the service switched. So a runner that is missing never counts as working.
func TestAnUpdateWithoutARunnerIsNeverConfirmed(t *testing.T) {
	for _, why := range []error{errors.New("503 Service Unavailable"), ghrunner.ErrWrong} {
		for _, off := range []bool{false, true} {
			u := updatable(t)
			ended, _ := u.run(fake.New())
			u.restarts(ended)
			u.has("v2")
			s, _ := update.Read(u.p)
			s.Trial.Off = off
			if err := config.WriteJSON(filepath.Join(u.p.StateDir, "update.json"), s); err != nil {
				t.Fatal(err)
			}
			u.o.UpdateTiming.Alive, u.o.UpdateTiming.Prove = 20*time.Millisecond, 200*time.Millisecond
			ended, _ = u.run(lacksRunner{fake.New(), why})
			u.restarts(ended)
			u.has("v1")
			if s, _ := update.Read(u.p); s.Trial != nil || !strings.Contains(s.Last, why.Error()) {
				t.Errorf("off %v: %+v", off, s)
			}
		}
	}
}

// getter is a backend that gets the runner for a newer image, or fails.
type getter struct {
	*fake.Backend
	get func(dir string) error
}

func (b getter) PrepareImage(_ context.Context, dir string, _ bool) error { return b.get(dir) }

// Jobs go on with the image before for as long as the runner of the next one is not
// here. Nothing is downloaded twice, and nothing restarts.
func TestAnImageWaitsForItsRunner(t *testing.T) {
	for name, c := range map[string]struct {
		fail error
		want string // in the state
	}{
		"offline": {errors.New("503"), "waits for GitHub's runner"},
		"unfit":   {runner.ErrUnfit, "was not installed"},
		"a job":   {runner.ErrNotNow, ""},
	} {
		t.Run(name, func(t *testing.T) { waitsForItsRunner(t, c.fail, c.want) })
	}
}

func waitsForItsRunner(t *testing.T, fail error, want string) {
	u := updatable(t)
	u.srv.Publish(release.Index{Image: u.srv.Image("2027.01.01", image.Contract, []byte("disk"))})
	u.o.UpdateTiming.Retry = 30 * time.Millisecond
	var tries atomic.Int64
	var works atomic.Bool
	b := getter{fake.New(), func(dir string) error {
		tries.Add(1)
		if !works.Load() {
			return fail
		}
		img, err := image.Open(dir)
		if err != nil {
			return err
		}
		store := ghrunner.Open(ghrunner.Dir(u.p))
		_ = os.MkdirAll(filepath.Dir(store.Making()), 0o700)
		_ = os.WriteFile(store.Making(), []byte("disk"), 0o600)
		disk, _ := image.Sum(store.Making())
		made := ghrunner.Runner{Version: img.Runner.Version, Disk: disk}
		_, err = store.Adopt(made, func(s *ghrunner.State) { s.Ahead, s.AheadFor = &made, img.Runner.SHA256 })
		return err
	}}
	ended, _ := u.run(b)
	if fail == runner.ErrUnfit {
		u.wait("given up", func(s update.State) bool { return s.Image == nil && strings.Contains(s.Last, want) })
	} else {
		until(t, u.p, "tried again and again", func(Status) bool { return tries.Load() > 3 })
		if s, _ := update.Read(u.p); s.Image == nil || !strings.Contains(s.Problem, want) || want == "" && s.Problem != "" {
			t.Errorf("%+v", s)
		}
	}
	select {
	case <-ended:
		t.Fatalf("the service switched to an image without its runner")
	case <-time.After(100 * time.Millisecond):
	}
	until(t, u.p, "jobs go on", func(s Status) bool { return s.JobsOff == "" })
	if _, err := image.Peek(image.Dir(u.p)); err == nil {
		t.Errorf("it is installed")
	}
	if n := len(u.srv.Requests); n != 2 { // the kernel and the root disk
		t.Errorf("%d downloads", n)
	}
	if fail == runner.ErrUnfit {
		if tries.Load() != 1 {
			t.Errorf("tried %d times", tries.Load())
		}
		return
	}
	works.Store(true)
	u.restarts(ended)
	if img, err := image.Open(image.Dir(u.p)); err != nil || img.ImageVersion != "2027.01.01" || len(u.srv.Requests) != 2 {
		t.Errorf("%+v %v, %v", img, err, u.srv.Requests)
	}
}

// fetching is a backend that gets its first runner in the background.
type fetching struct {
	*fake.Backend
	busy, here *atomic.Bool
}

func (b fetching) Preparing() bool { return b.busy.Load() }
func (b fetching) Prepare(context.Context) error {
	if b.here.Load() {
		return nil
	}
	b.busy.Store(true)
	return runner.ErrPreparing
}

// The rest of the service goes on during a download, and jobs begin right after it.
func TestTheServiceGoesOnWhileItGetsTheRunner(t *testing.T) {
	u := updatable(t)
	u.srv.Publish(release.Index{})
	u.o.GateWait = time.Hour
	b := fetching{fake.New(), new(atomic.Bool), new(atomic.Bool)}
	_, _ = u.run(b)
	until(t, u.p, "it says why", func(s Status) bool { return strings.Contains(s.JobsOff, "it is being downloaded") })
	if err := os.WriteFile(u.p.SettingsFile(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	until(t, u.p, "settings are read", func(s Status) bool { return s.Problem != "" })
	if err := config.Save(u.p, config.Defaults()); err != nil {
		t.Fatal(err)
	}
	b.here.Store(true)
	b.busy.Store(false)
	until(t, u.p, "jobs can run", func(s Status) bool { return s.JobsOff == "" && s.Problem == "" })
}

// brief is a backend whose download ends before the service looks again.
type brief struct {
	*fake.Backend
	asked *atomic.Int64
}

func (b brief) Preparing() bool { return false }
func (b brief) Prepare(context.Context) error {
	if b.asked.Add(1) == 1 {
		return runner.ErrPreparing
	}
	return errors.New("429 Too Many Requests")
}

func TestADownloadThatEndsAtOnceIsNoticed(t *testing.T) {
	u := updatable(t)
	u.srv.Publish(release.Index{})
	u.o.GateWait = time.Hour
	b := brief{fake.New(), new(atomic.Int64)}
	_, _ = u.run(b)
	until(t, u.p, "it says why", func(s Status) bool { return strings.Contains(s.JobsOff, "429") })
	time.Sleep(100 * time.Millisecond)
	if n := b.asked.Load(); n != 2 {
		t.Errorf("asked %d times, though it has to wait now", n)
	}
}

// Without internet, the new version cannot show anything, and is not to blame.
func TestOutageDoesNotCountAgainstAnUpdate(t *testing.T) {
	u := updatable(t)
	ended, _ := u.run(fake.New())
	u.restarts(ended)
	u.o.UpdateTiming.Prove = 50 * time.Millisecond
	online := make(chan struct{})
	u.o.Online = func(context.Context) error {
		select {
		case <-online:
			return nil
		default:
			return errOffline
		}
	}
	closed := fake.New()
	closed.ReadyErr = errors.New("no such file")
	ended, _ = u.run(closed)
	until(t, u.p, "waits", func(s Status) bool { return strings.Contains(s.JobsOff, "cannot be reached") })
	select {
	case <-ended:
		t.Fatal("taken back during an outage")
	case <-time.After(300 * time.Millisecond):
	}
	u.has("v2")
	close(online)
	u.restarts(ended) // but now it is
	u.has("v1")
	if s, _ := update.Read(u.p); !strings.Contains(s.Last, "no such file") {
		t.Errorf("%+v", s)
	}
}

func TestUpdatesOff(t *testing.T) {
	u := updatable(t)
	set, _ := config.Load(u.p)
	set.Updates = config.UpdatesOff
	if err := config.Save(u.p, set); err != nil {
		t.Fatal(err)
	}
	ended, _ := u.run(fake.New())
	until(t, u.p, "runs", func(s Status) bool { return s.JobsOff == "" && s.Version != "" })
	time.Sleep(50 * time.Millisecond)
	if s, _ := update.Read(u.p); !s.Checked.IsZero() {
		t.Error("it looked for updates")
	}
	// A person asks for them.
	ctx := context.Background()
	if _, err := u.x.Look(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(u.x.GetProgram(ctx), u.x.GetImage(ctx, nil), u.x.Request()); err != nil {
		t.Fatal(err)
	}
	u.restarts(ended)
	u.has("v2")
}

// What was wrong before the update says nothing against the new version.
func TestOldProblemDoesNotCountAgainstAnUpdate(t *testing.T) {
	u := updatable(t)
	refuses := func() *fake.Backend {
		b := fake.New()
		b.ConfigureErr = errors.New("not for o/r")
		return b
	}
	ended, _ := u.run(refuses())
	u.restarts(ended)
	u.o.UpdateTiming.Alive, u.o.UpdateTiming.Prove = 50*time.Millisecond, 100*time.Millisecond
	_, _ = u.run(refuses())
	u.wait("a verdict", func(s update.State) bool { return s.Trial == nil })
	u.has("v2")
}

func TestUpdateWaitsForTheRunningJob(t *testing.T) {
	u := updatable(t)
	// A job from before this start of the service.
	b := fake.New()
	store, err := dispatch.OpenStore(u.p.StateFile())
	if err == nil {
		_, err = b.Start(context.Background(), runner.Spec{Name: "busy"})
	}
	if err := errors.Join(err, store.AddRunner("busy", dispatch.RunnerRecord{Target: "o/r", ID: 1})); err != nil {
		t.Fatal(err)
	}
	set, _ := config.Load(u.p)
	set.MaxJobs = 1
	if err := config.Save(u.p, set); err != nil {
		t.Fatal(err)
	}
	ended, _ := u.run(b)
	u.wait("downloaded", func(s update.State) bool { return s.Program != nil && s.Program.Ready })
	select {
	case <-ended:
		t.Fatal("it switched although a job was running")
	case <-time.After(300 * time.Millisecond):
	}
	u.has("v1")
	live := b.Live()
	if len(live) != 1 {
		t.Fatalf("the job was ended: %d", len(live))
	}
	live[0].Finish()
	u.restarts(ended)
	u.has("v2")
}

func TestWrongClockKeepsJobsOff(t *testing.T) {
	var date time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Date", date.UTC().Format(http.TimeFormat))
	}))
	old := githubapi.DefaultBase
	githubapi.DefaultBase = srv.URL
	defer func() { githubapi.DefaultBase = old }()
	date = time.Now().Add(time.Minute)
	if err := Online(context.Background()); err != nil {
		t.Error(err)
	}
	date = time.Now().Add(3 * time.Hour)
	if err := Online(context.Background()); !errors.Is(err, errClock) || !strings.Contains(err.Error(), date.Format("15:04")) {
		t.Errorf("a clock that is 3 hours behind: %v", err)
	}
	srv.Close()
	if err := Online(context.Background()); !errors.Is(err, errOffline) {
		t.Errorf("no network: %v", err)
	}
}

// After a power cut, the machine starts with the wrong time and no network, and
// with damaged and half-written files.
func TestStartAfterAPowerCut(t *testing.T) {
	u := updatable(t)
	u.o.Updates = nil
	left := filepath.Join(u.p.StateDir, ".tmp-123")
	_ = os.MkdirAll(u.p.StateDir, 0o700)
	_ = os.WriteFile(u.p.StateFile(), []byte("\x00\x00\x00"), 0o600)
	_ = os.WriteFile(filepath.Join(u.p.StateDir, "status.json"), nil, 0o600)
	_ = os.WriteFile(left, []byte("half"), 0o600)
	clear := filepath.Join(u.p.StateDir, "job-vms", "cache", "clear")
	_ = os.MkdirAll(clear, 0o700)
	halfClear, wholeClear := filepath.Join(clear, ".tmp-123"), filepath.Join(clear, "1.json")
	_ = os.WriteFile(halfClear, []byte(`{"re`), 0o600)
	_ = os.WriteFile(wholeClear, []byte(`{"repo":"o/r"}`), 0o600)
	answers := make(chan error, 3)
	answers <- errOffline
	answers <- errClock
	answers <- nil
	u.o.Online = func(context.Context) error { return <-answers }
	_, _ = u.run(fake.New())
	until(t, u.p, "jobs can run", func(s Status) bool { return s.JobsOff == "" && s.Problem == "" && s.Version != "" })
	if _, err := os.Stat(u.p.StateFile() + ".damaged"); err != nil {
		t.Errorf("the damaged file was not kept: %v", err)
	}
	fresh := filepath.Join(u.p.StateDir, ".tmp-456")
	go func() {
		time.Sleep(20 * time.Millisecond)
		_ = os.WriteFile(fresh, []byte("being written"), 0o600)
	}()
	tidy(context.Background(), halfWritten(u.p, u.x.Exe), 60*time.Millisecond, slog.New(slog.DiscardHandler))
	if _, err := os.Stat(left); err == nil {
		t.Error("a half-written file is still there")
	}
	if _, err := os.Stat(halfClear); err == nil {
		t.Error("a half-written request to clear caches is still there")
	}
	if _, err := os.Stat(wholeClear); err != nil {
		t.Error("a request to clear caches was lost:", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Error("a file that a command is writing was deleted")
	}
}

// keeper is a backend with caches.
type keeper struct {
	*fake.Backend
	saving atomic.Bool
	asked  atomic.Int64 // for room, in MB
}

func (k *keeper) Refused() []string { return []string{"o/r, job \"x\": too large"} }
func (k *keeper) Saving() bool      { return k.saving.Load() }
func (k *keeper) MakeRoom(mb int)   { k.asked.Store(int64(mb)) }

// The last job is over, but a restart would drop what it left for the next one.
func TestUpdateWaitsForTheCache(t *testing.T) {
	u := updatable(t)
	b := &keeper{Backend: fake.New()}
	b.saving.Store(true)
	ended, _ := u.run(b)
	u.wait("downloaded", func(s update.State) bool { return s.Program != nil && s.Program.Ready })
	until(t, u.p, "says so", func(s Status) bool { return s.Saving && s.JobsOff == "" && len(s.Refused) == 1 })
	select {
	case <-ended:
		t.Fatal("it switched while a cache was being saved")
	case <-time.After(300 * time.Millisecond):
	}
	u.has("v1")
	if s, _ := update.Read(u.p); s.Image == nil || s.Image.Ready {
		t.Error("the image took space that the cache may need")
	}
	b.saving.Store(false)
	u.restarts(ended)
	u.has("v2")
	if b.asked.Load() < 1 {
		t.Error("caches were not asked to make room for the image")
	}
}

func TestUnsignedReleasesAreNotLookedAt(t *testing.T) {
	u := updatable(t)
	release.Open = "" // the server's cleanup puts it back
	ended, stop := u.run(fake.New())
	until(t, u.p, "jobs can run", func(s Status) bool { return s.JobsOff == "" && s.Version != "" })
	select {
	case <-ended:
		t.Fatal("it restarted")
	case <-time.After(200 * time.Millisecond):
	}
	stop()
	if s, _ := update.Read(u.p); !s.Checked.IsZero() || s.Program != nil || s.Image != nil || s.Problem != "" {
		t.Errorf("%+v", s)
	}
	if len(u.srv.Requests) > 0 {
		t.Error(u.srv.Requests)
	}
	u.has("v1")
}

// A new version that fails while it opens the caches must be taken back, too.
func TestTheBackendIsOpenedAfterTheStartIsCounted(t *testing.T) {
	u := updatable(t)
	ended, _ := u.run(fake.New())
	u.restarts(ended)
	for range 3 {
		func() {
			defer func() { _ = recover() }()
			_ = Run(t.Context(), u.p, func() runner.Backend { panic("broken") }, slog.New(slog.DiscardHandler), u.o)
		}()
	}
	err := Run(t.Context(), u.p, func() runner.Backend { t.Error("opened again"); return fake.New() }, slog.New(slog.DiscardHandler), u.o)
	if err != nil {
		t.Error(err)
	}
	u.has("v1")
}
