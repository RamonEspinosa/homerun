//go:build linux

package firecracker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/ghrunner"
	"github.com/RamonEspinosa/homerun/internal/image"
	"github.com/RamonEspinosa/homerun/internal/runner"
)

// lacking is keeping with an image that has no runner inside, and names 2.300.0. get
// stands for the download: it is told which one, and may fail.
func lacking(t *testing.T, try string, get func(ghrunner.Release) error) (rig, *github) {
	t.Helper()
	r, g := keeping(t, ableGuest, try, func(gu *guest, _ request) { gu.say(running); <-gu.end })
	first := &image.Runner{Version: "2.300.0", File: image.File{Size: 7, SHA256: strings.Repeat("a", 64)}}
	r.o.Files = func() (Files, error) {
		return Files{Image: image.Image{Manifest: image.Manifest{Contract: 2, BootArgs: "quiet", ImageVersion: "2026.01.02", Runner: first}}}, nil
	}
	fetch := r.fetch
	r.fetch = func(ctx context.Context, n ghrunner.Release, to string) error {
		if err := get(n); err != nil {
			return err
		}
		return fetch(ctx, n, to)
	}
	return r, g
}

// names installs another image, which names this runner.
func (r rig) names(version string) {
	first := &image.Runner{Version: version, File: image.File{Size: 7, SHA256: strings.Repeat("b", 64)}}
	r.o.Files = func() (Files, error) {
		return Files{Image: image.Image{Manifest: image.Manifest{Contract: 2, BootArgs: "quiet", ImageVersion: "2026.02.02", Runner: first}}}, nil
	}
}

func (r rig) ask(t *testing.T, keep bool) {
	t.Helper()
	if err := r.Configure(runner.Setup{Limit: 3, CPUs: 2, MemoryMB: 1, KeepRunner: keep, Targets: []string{"o/r"}}); err != nil {
		t.Fatal(err)
	}
}

func TestAnImageWithoutARunnerGetsItBeforeTheFirstJob(t *testing.T) {
	t.Parallel()
	var got []ghrunner.Release
	r, _ := lacking(t, "", func(n ghrunner.Release) error { got = append(got, n); return nil })
	if _, err := r.boot(t.Context(), r.newID(), 1, 1); !errors.Is(err, runner.ErrUnprepared) || r.net.starts != 0 {
		t.Fatalf("a VM for a job started without a runner: %v", err)
	}
	r.proven = false
	if err := r.Prepare(t.Context()); err == nil || len(got) != 0 {
		t.Fatalf("a runner was tried behind a block that was not checked: %v", err)
	}
	r.proven = true
	for range 2 { // the second time there is nothing to do
		if err := r.Prepare(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if len(got) != 1 || got[0].Version != "2.300.0" || got[0].SHA256 != strings.Repeat("a", 64) || got[0].Size != 7 ||
		!strings.HasPrefix(got[0].URL, "https://github.com/actions/runner/releases/download/v2.300.0/") {
		t.Errorf("fetched %+v", got)
	}
	r.ask(t, true)
	for _, name := range []string{"m-1", "m-2"} {
		if v := r.start(t, name); v.RunnerVersion != "2.300.0" || v.disk == nil {
			t.Errorf("%s has the runner %q, disk %v", name, v.RunnerVersion, v.disk)
		}
	}
}

func TestAWrongFirstRunnerIsNeverUsed(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		try string
		get error
	}{
		"another checksum":  {"", ghrunner.ErrWrong},
		"it does not start": {"Segmentation fault", nil},
	} {
		var tries atomic.Int64
		r, _ := lacking(t, c.try, func(ghrunner.Release) error { tries.Add(1); return c.get })
		r.runnerTimes.Retry = time.Hour
		for range 3 {
			if err := r.Prepare(t.Context()); err == nil {
				t.Errorf("%s: no error", name)
			}
			time.Sleep(2 * r.runnerTimes.Again)
		}
		if tries.Load() != 1 {
			t.Errorf("%s: 140 MB were fetched %d times", name, tries.Load())
		}
		r.ask(t, true)
		starts := r.net.starts
		if _, err := r.Start(t.Context(), spec); !errors.Is(err, runner.ErrUnprepared) || r.net.starts != starts {
			t.Errorf("%s: a job started: %v", name, err)
		}
		if s := r.state(); s.Good != nil || s.Next != nil || s.Problem == "" {
			t.Errorf("%s: %+v", name, s)
		}
		if _, err := os.Stat(filepath.Dir(r.o.Runners.Making())); err == nil {
			t.Errorf("%s: the disk is still there", name)
		}
	}
}

// Also with runner_updates off: the first one is no update.
func TestTheFirstRunnerIsTriedAgainByItself(t *testing.T) {
	t.Parallel()
	var online atomic.Bool
	r, g := lacking(t, "", func(ghrunner.Release) error {
		if !online.Load() {
			return errors.New("429 Too Many Requests")
		}
		return nil
	})
	if err := r.Prepare(t.Context()); err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatal(err)
	}
	r.ask(t, false)
	if _, err := r.Start(t.Context(), spec); !errors.Is(err, runner.ErrUnprepared) {
		t.Fatal(err)
	}
	online.Store(true)
	r.until(t, "it is here", func() bool { r.mu.Lock(); defer r.mu.Unlock(); return r.runners.Good != nil })
	if s := r.state(); s.Problem != "" {
		t.Errorf("%+v", s)
	}
	v := r.start(t, "m-1")
	r.works(t, v, "succeeded")

	// A damaged one is found before a job gets it, and fetched again.
	if err := os.WriteFile(r.o.Runners.Path("2.300.0"), []byte(strings.Repeat("x", 1024)), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Start(t.Context(), spec); !errors.Is(err, runner.ErrUnprepared) {
		t.Errorf("a damaged runner got a job: %v", err)
	}
	r.until(t, "it is here again", func() bool { r.mu.Lock(); defer r.mu.Unlock(); return r.runners.Good != nil })
	r.start(t, "m-2")
	if g.asked.Load() != 0 {
		t.Error("GitHub was asked for updates although they are off")
	}
}

// A newer one takes over as from a runner in the image, and GitHub's list alone does not
// take the first one away.
func TestTheFirstRunnerIsReplacedByANewerOne(t *testing.T) {
	t.Parallel()
	r, g := lacking(t, "", func(ghrunner.Release) error { return nil })
	g.gone.Store(true)
	g.release("2.299.0", 9*24*time.Hour)
	if err := r.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.ask(t, true)
	r.until(t, "GitHub was asked", func() bool { return g.asked.Load() > 2 })
	if s := r.state(); s.Good == nil || s.Withdrawn != "" {
		t.Fatalf("the only runner was taken away: %+v", s)
	}
	g.gone.Store(false)
	g.release("2.301.0", 4*24*time.Hour)
	r.until(t, "the newer one is ready", func() bool { r.mu.Lock(); defer r.mu.Unlock(); return r.runners.Next != nil })
	a, b := r.start(t, "m-1"), r.start(t, "m-2")
	if a.RunnerVersion != "2.301.0" || b.RunnerVersion != "2.300.0" {
		t.Error(a.RunnerVersion, b.RunnerVersion)
	}
	r.works(t, a, "succeeded")
	r.until(t, "all get it", func() bool { r.mu.Lock(); defer r.mu.Unlock(); return r.runners.Good.Version == "2.301.0" })
	if err := r.Prepare(t.Context()); err != nil || r.state().Good.Version != "2.301.0" {
		t.Errorf("%v %+v", err, r.state())
	}
}

// Also with updates off, a new image brings the runner that it names. Until that works,
// the one before goes on.
func TestANewerImageBringsItsRunner(t *testing.T) {
	t.Parallel()
	var broken atomic.Bool
	r, _ := lacking(t, "", func(ghrunner.Release) error {
		if broken.Load() {
			return ghrunner.ErrGone
		}
		return nil
	})
	if err := r.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.names("2.310.0")
	broken.Store(true)
	if err := r.Prepare(t.Context()); err != nil {
		t.Error(err)
	}
	r.runnerTimes.Retry = 20 * time.Millisecond
	r.ask(t, false)
	r.until(t, "it failed", func() bool { return r.state().Problem != "" })
	if s := r.state(); s.Good == nil || s.Good.Version != "2.300.0" {
		t.Errorf("%+v", s)
	}
	broken.Store(false)
	r.until(t, "the newer one is here", func() bool { r.mu.Lock(); defer r.mu.Unlock(); return r.runners.Good.Version == "2.310.0" })
	if v := r.start(t, "m-1"); v.RunnerVersion != "2.310.0" {
		t.Error(v.RunnerVersion)
	}
}

// Years later, GitHub may not have the version any more that the image names.
func TestAFirstRunnerThatIsGoneGivesWayToTheNewest(t *testing.T) {
	t.Parallel()
	r, g := lacking(t, "", func(n ghrunner.Release) error {
		if n.Version == "2.300.0" {
			return ghrunner.ErrGone
		}
		return nil
	})
	g.release("2.400.0", 9*24*time.Hour)
	g.fail.Store(true) // the limit on questions counts here, too
	if err := r.Prepare(t.Context()); err == nil {
		t.Error("no error")
	}
	g.fail.Store(false)
	g.release("2.400.0", time.Hour)
	time.Sleep(2 * r.runnerTimes.Again)
	if err := r.Prepare(t.Context()); err == nil || !strings.Contains(err.Error(), "too new") {
		t.Errorf("a release of today was taken: %v", err)
	}
	g.release("2.400.0", 9*24*time.Hour)
	time.Sleep(2 * r.runnerTimes.Again)
	if err := r.Prepare(t.Context()); err != nil || r.state().Good.Version != "2.400.0" {
		t.Errorf("%v %+v", err, r.state())
	}
}

// `setup` tests in a process of its own, maybe beside the service.
func TestTwoProcessesGetTheFirstRunnerOnce(t *testing.T) {
	t.Parallel()
	var tries atomic.Int64
	r, _ := lacking(t, "", func(ghrunner.Release) error { tries.Add(1); time.Sleep(50 * time.Millisecond); return nil })
	o := r.o
	o.Runners = ghrunner.Open(filepath.Join(o.Dir, "runner"))
	other := New(o)
	other.proven, other.fetch, other.runnerTimes = true, r.fetch, r.runnerTimes
	t.Cleanup(other.Close)
	var wg sync.WaitGroup
	for _, b := range []*Backend{r.Backend, other} {
		wg.Go(func() {
			if err := b.Prepare(t.Context()); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	for _, b := range []*Backend{r.Backend, other} {
		if version, d := b.pick(image.Image{}, nil); version != "2.300.0" || d == nil {
			t.Error("one of them does not know it")
		}
	}
	if tries.Load() != 1 {
		t.Errorf("fetched %d times", tries.Load())
	}
}

func TestAnImageWithARunnerNeedsNothing(t *testing.T) {
	t.Parallel()
	r, _ := keeping(t, ableGuest, "", quick)
	r.fetch = func(context.Context, ghrunner.Release, string) error { t.Error("fetched"); return nil }
	if err := r.Prepare(t.Context()); err != nil {
		t.Error(err)
	}
	r.configure(t, false)
	if v := r.start(t, "m-1"); v.RunnerVersion != "2.300.0" || v.disk != nil {
		t.Error(v.RunnerVersion, v.disk)
	}
}

// A state change while a new runner is tried must not take its disk away, nor the one of
// the runner that jobs have.
func TestAStateChangeLeavesTheRunnerThatIsBeingMade(t *testing.T) {
	t.Parallel()
	r, _ := lacking(t, "", func(ghrunner.Release) error { return nil })
	job := r.net.job
	r.net.job = func(g *guest, q request) {
		if strings.HasPrefix(q.Script, "version=") {
			if err := ghrunner.Open(filepath.Join(r.o.Dir, "runner")).Change(func(*ghrunner.State) {}); err != nil {
				t.Error(err)
			}
		}
		job(g, q)
	}
	if err := r.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s := r.state(); s.Good == nil || r.o.Runners.Usable(s.Good) != nil {
		t.Errorf("the runner in use has no disk: %+v", s.Good)
	}
}

// With a runner that works, nothing holds jobs back.
func TestANewerFirstRunnerDoesNotCloseTheGate(t *testing.T) {
	t.Parallel()
	var hang atomic.Bool
	r, _ := lacking(t, "", func(ghrunner.Release) error { return nil })
	if err := r.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	fetch := r.fetch
	r.fetch = func(ctx context.Context, n ghrunner.Release, to string) error {
		if hang.Load() {
			<-ctx.Done()
			return ctx.Err()
		}
		return fetch(ctx, n, to)
	}
	hang.Store(true)
	r.names("2.310.0")
	done := make(chan error, 1)
	go func() { done <- r.Prepare(t.Context()) }()
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a download holds jobs back although a runner is here")
	}
}

// next is a folder with an image that names a runner, as an update leaves it.
func (r rig) next(version string) string {
	first := &image.Runner{Version: version, File: image.File{Size: 7, SHA256: strings.Repeat("c", 64)}}
	r.o.FilesIn = func(string) (Files, error) {
		return Files{Image: image.Image{Manifest: image.Manifest{Contract: 2, BootArgs: "quiet", ImageVersion: "2026.03.03", Runner: first}}}, nil
	}
	return "next"
}

// The runner of a newer image is made in VMs of that image, while jobs go on with the
// present one. It is there at once when the image is installed.
func TestTheRunnerOfANewerImageComesFirst(t *testing.T) {
	t.Parallel()
	seen := make(chan request, 9)
	r, _ := keeping(t, ableGuest, "", func(gu *guest, q request) { seen <- q; gu.say(running); <-gu.end })
	dir := r.next("2.300.0")
	r.ask(t, true)
	r.look(t)
	for range 2 {
		if err := r.PrepareImage(t.Context(), dir, true); err != nil {
			t.Fatal(err)
		}
	}
	r.until(t, "GitHub was asked", func() bool { return !r.state().Checked.IsZero() })
	if s := r.state(); s.Good != nil || s.Ahead == nil || r.o.Runners.Usable(s.Ahead) != nil {
		t.Fatalf("%+v", s)
	}
	if v := r.start(t, "m-1"); v.disk != nil {
		t.Error("the present image got the runner of the next one")
	}
	files, _ := r.o.FilesIn("")
	r.Close()
	o := r.o
	o.Files = func() (Files, error) { return files, nil }
	b := New(o)
	b.proven = true
	b.fetch = func(context.Context, ghrunner.Release, string) error {
		t.Error("fetched again")
		return errors.New("no")
	}
	t.Cleanup(b.Close)
	if err := b.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s := o.Runners.Read(); s.Good == nil || s.Good.Version != "2.300.0" || s.Ahead != nil {
		t.Errorf("%+v", s)
	}
}

func TestWhatPrepareImageReports(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		try  string
		get  error
		want error
	}{
		"wrong checksum": {"", ghrunner.ErrWrong, runner.ErrUnfit},
		"does not start": {"Segmentation fault", nil, runner.ErrUnfit},
		"offline":        {"", errors.New("503"), nil},
	} {
		r, _ := keeping(t, ableGuest, c.try, quick)
		if c.get != nil {
			r.fetch = func(context.Context, ghrunner.Release, string) error { return c.get }
		}
		err := r.PrepareImage(t.Context(), r.next("2.300.0"), false)
		if err == nil || errors.Is(err, runner.ErrUnfit) != (c.want != nil) || errors.Is(err, runner.ErrNotNow) {
			t.Errorf("%s: %v", name, err)
		}
		if s := r.state(); s.Ahead != nil {
			t.Errorf("%s: %+v", name, s)
		}
		if _, err := os.Stat(filepath.Dir(r.o.Runners.Making())); err == nil {
			t.Errorf("%s: the disk is still there", name)
		}
	}
	r, _ := keeping(t, ableGuest, "", func(gu *guest, _ request) { gu.say(running); <-gu.end })
	r.ask(t, true)
	r.start(t, "m-1")
	if err := r.PrepareImage(t.Context(), r.next("2.300.0"), true); !errors.Is(err, runner.ErrNotNow) {
		t.Errorf("beside a job: %v", err)
	}
	if err := r.PrepareImage(t.Context(), r.next("2.300.0"), false); err != nil {
		t.Errorf("after a day without a free moment: %v", err)
	}
}

// The service only looks: the work goes on beside it.
func TestTheServiceDoesNotWaitForTheFirstRunner(t *testing.T) {
	t.Parallel()
	free := make(chan struct{})
	r, _ := lacking(t, "", func(ghrunner.Release) error { <-free; return nil })
	r.o.Service = true
	for range 2 {
		began := time.Now()
		if err := r.Prepare(t.Context()); err == nil || !r.Preparing() || time.Since(began) > 2*time.Second {
			t.Fatal(err, r.Preparing(), time.Since(began))
		}
	}
	close(free)
	r.until(t, "it is here", func() bool { return !r.Preparing() })
	if err := r.Prepare(t.Context()); err != nil {
		t.Error(err)
	}
}

// What a crash left of a disk goes when the service starts.
func TestLeftoversOfMakingAreDeleted(t *testing.T) {
	t.Parallel()
	r, _ := keeping(t, ableGuest, "", quick)
	making := r.o.Runners.Making()
	_ = os.MkdirAll(filepath.Dir(making), 0o700)
	_ = os.WriteFile(making, []byte("half"), 0o600)
	r.ask(t, true)
	r.until(t, "it is gone", func() bool { _, err := os.Stat(filepath.Dir(making)); return err != nil })
}

// A disk that is not there any more never becomes the one that jobs get.
func TestALostDiskIsNotAdopted(t *testing.T) {
	t.Parallel()
	r, _ := lacking(t, "", func(ghrunner.Release) error { return nil })
	if err := r.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	job := r.net.job
	r.net.job = func(g *guest, q request) {
		if strings.HasPrefix(q.Script, "version=") {
			_ = r.o.Runners.Clean()
		}
		job(g, q)
	}
	r.names("2.310.0")
	if err := r.first(t.Context(), image.Runner{Version: "2.310.0", File: image.File{Size: 7, SHA256: strings.Repeat("b", 64)}}, false); err == nil {
		t.Error("no error")
	}
	if s := r.state(); s.Good == nil || s.Good.Version != "2.300.0" || r.o.Runners.Usable(s.Good) != nil {
		t.Errorf("the runner in use is gone: %+v", s.Good)
	}
}

// The runner of the installed image is tried again every hour, also one that did not
// start, so its archive stays. That of an image which is given up goes.
func TestTheArchiveIsKeptForTheNextTry(t *testing.T) {
	t.Parallel()
	r, _ := lacking(t, "Segmentation fault", func(ghrunner.Release) error { return nil })
	archive, _ := r.o.Runners.Temp(ghrunner.ArchiveFile)
	if err := r.Prepare(t.Context()); err == nil {
		t.Fatal("no error")
	}
	if _, err := os.Stat(archive); err != nil {
		t.Error("it will be downloaded again:", err)
	}
	if err := r.PrepareImage(t.Context(), r.next("2.310.0"), false); !errors.Is(err, runner.ErrUnfit) {
		t.Fatal(err)
	}
	if _, err := os.Stat(archive); err == nil {
		t.Error("it stays for an image that is given up")
	}
	newer, g := keeping(t, ableGuest, "Segmentation fault", quick)
	g.release("2.301.0", 4*24*time.Hour)
	newer.keep(t)
	newer.until(t, "it is put aside", func() bool { return len(newer.state().Bad) == 1 })
	archive, _ = newer.o.Runners.Temp(ghrunner.ArchiveFile)
	if _, err := os.Stat(archive); err == nil {
		t.Error("it stays for a version that rests for a week")
	}
}
