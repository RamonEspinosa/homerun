//go:build linux

package firecracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/cache"
	"github.com/RamonEspinosa/homerun/internal/ghrunner"
	"github.com/RamonEspinosa/homerun/internal/image"
	"github.com/RamonEspinosa/homerun/internal/runner"
)

const ableGuest = `{"type":"ready","contract":1,"features":["late_cache","cache_base","runner_disk"]}`

// github stands for what GitHub publishes.
type github struct {
	version   atomic.Value
	published atomic.Value
	fail      atomic.Bool
	gone      atomic.Bool // what it published before
	asked     atomic.Int64
}

func (g *github) release(v string, age time.Duration) {
	g.version.Store(v)
	g.published.Store(time.Now().Add(-age))
}

// keeping is a rig whose guests can take a runner's disk and whose image has runner
// 2.300.0. try is what the trial of a new runner prints; "" means that it works. jobs
// play the guest of a real job.
func keeping(t *testing.T, ready, try string, jobs func(*guest, request)) (rig, *github) {
	t.Helper()
	g := &github{}
	g.release("2.300.0", 100*24*time.Hour)
	r := fresh(t, nil)
	r.net.ready = ready
	r.net.job = func(gu *guest, q request) {
		dir := filepath.Join(r.net.dir, gu.id)
		say := func(s string) {
			raw, _ := json.Marshal(map[string]string{"type": "log", "data": s})
			gu.say(string(raw))
			time.Sleep(20 * time.Millisecond) // the fake keeps only the last state
		}
		switch {
		case strings.Contains(q.Script, "mkfs.erofs"):
			gu.say(running)
			if raw, err := os.ReadFile(filepath.Join(dir, sourceFile)); err != nil || !strings.HasPrefix(string(raw), "archive") {
				t.Errorf("the VM got no archive: %q %v", raw, err)
			}
			_ = os.WriteFile(filepath.Join(dir, madeFile), []byte(strings.Repeat("d", 1024)), 0o600)
			say("some output\ndisk 1024\n")
			gu.say(finished)
			time.Sleep(20 * time.Millisecond)
		case strings.HasPrefix(q.Script, "version="):
			gu.say(running)
			out := try
			if out == "" {
				out = "works " + strings.TrimPrefix(strings.SplitN(q.Script, "\n", 2)[0], "version=")
			}
			if q.Runner == nil || q.Runner.Size != 1024 || q.Runner.Device != "vdc" {
				t.Errorf("the trial's request has %+v", q.Runner)
			}
			say(out + "\n")
			gu.say(finished)
			time.Sleep(20 * time.Millisecond)
		default:
			jobs(gu, q)
		}
	}
	r.Backend.Close()
	o := r.o
	o.Runners = ghrunner.Open(filepath.Join(o.Dir, "runner"))
	o.Files = func() (Files, error) {
		return Files{Image: image.Image{Manifest: image.Manifest{BootArgs: "quiet", ImageVersion: "2026.01.01", RunnerVersion: "2.300.0"}}}, nil
	}
	b := New(o)
	b.proven = true
	b.runnerTimes = runnerTimes{Step: 5 * time.Millisecond, Every: 20 * time.Millisecond, Retry: 20 * time.Millisecond, Hurry: 20 * time.Millisecond,
		Settle: 3 * 24 * time.Hour, Patient: time.Hour, Leave: time.Hour, Report: 50 * time.Millisecond, Make: time.Minute, First: time.Minute, Again: 20 * time.Millisecond}
	b.latest = func(context.Context) (ghrunner.Release, error) {
		g.asked.Add(1)
		if g.fail.Load() {
			return ghrunner.Release{}, errors.New("offline")
		}
		return ghrunner.Release{Version: g.version.Load().(string), Size: 7, SHA256: "x", Published: g.published.Load().(time.Time)}, nil
	}
	b.withdrawn = func(context.Context, string) (bool, error) { return g.gone.Load(), nil }
	b.fetch = func(_ context.Context, _ ghrunner.Release, to string) error {
		return os.WriteFile(to, []byte("archive"), 0o644)
	}
	t.Cleanup(b.Close)
	return rig{b, r.net}, g
}

func (r rig) keep(t *testing.T) {
	t.Helper()
	if err := r.Configure(runner.Setup{Limit: 3, CPUs: 2, MemoryMB: 1, KeepRunner: true, Targets: []string{"o/r"}}); err != nil {
		t.Fatal(err)
	}
	r.look(t)
}

// look boots a VM, as the network check does first of all: it shows what the image can.
func (r rig) look(t *testing.T) {
	t.Helper()
	v, err := r.boot(t.Context(), r.newID(), 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	r.drop(v)
}

func (r rig) state() ghrunner.State { return r.o.Runners.Read() }

func (r rig) start(t *testing.T, name string) *vm {
	t.Helper()
	s := spec
	s.Name, s.Announced = name, true
	i, err := r.Start(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	return i.(*vm)
}

// works does a job on a runner to its end.
func (r rig) works(t *testing.T, v *vm, result string) {
	t.Helper()
	r.JobStarted(v.Runner, runner.Job{Repo: "o/r"})
	r.JobEnded(v.Runner, runner.Job{Repo: "o/r", Result: result})
	_ = v.Wait(t.Context())
	if err := v.Destroy(t.Context()); err != nil {
		t.Error(err)
	}
}

func TestANewerRunnerIsFetchedTriedAndThenUsedByAll(t *testing.T) {
	t.Parallel()
	seen := make(chan request, 9)
	r, g := keeping(t, ableGuest, "", func(gu *guest, q request) { seen <- q; gu.say(running); <-gu.end })
	g.release("2.301.0", 4*24*time.Hour)
	r.keep(t)
	r.until(t, "the newer runner is ready", func() bool { r.mu.Lock(); defer r.mu.Unlock(); return r.runners.Next != nil })
	first, second := r.start(t, "m-1"), r.start(t, "m-2")
	if first.RunnerVersion != "2.301.0" || second.RunnerVersion != "2.300.0" {
		t.Fatalf("the new one goes into one VM only: %s, %s", first.RunnerVersion, second.RunnerVersion)
	}
	if q := <-seen; q.Runner == nil || q.Runner.Device != "vdc" || q.Runner.Size != 1024 {
		t.Errorf("the first job's request has %+v", q.Runner)
	}
	if q := <-seen; q.Runner != nil {
		t.Errorf("the second job's request has %+v", q.Runner)
	}
	var config struct {
		Drives []struct {
			Path string `json:"path_on_host"`
			RO   bool   `json:"is_read_only"`
		} `json:"drives"`
	}
	raw, _ := os.ReadFile(filepath.Join(first.Dir, "config.json"))
	if err := json.Unmarshal(raw, &config); err != nil || len(config.Drives) != 3 || config.Drives[2].Path != "box/runner.img" || !config.Drives[2].RO {
		t.Errorf("drives: %+v %v", config, err)
	}
	r.JobStarted("m-1", runner.Job{})
	r.JobEnded("m-1", runner.Job{Result: "succeeded"})
	r.until(t, "it is the good one", func() bool { s := r.state(); return s.Good != nil && s.Good.Version == "2.301.0" && s.Next == nil })
	r.until(t, "all get it", func() bool { r.mu.Lock(); defer r.mu.Unlock(); return r.runners.Good != nil })
	if v := r.start(t, "m-3"); v.RunnerVersion != "2.301.0" {
		t.Error(v.RunnerVersion)
	}
	if v := r.start(t, "m-4"); v.RunnerVersion != "2.301.0" {
		t.Error(v.RunnerVersion)
	}
	if left, _ := filepath.Glob(filepath.Join(r.o.Dir, "runner", "[^.]*")); len(left) != 2 {
		t.Errorf("left: %v", left)
	}
}

// The guest finds the disk by its place, which is after the drives of a cache.
func TestTheRunnersDiskComesAfterThoseOfACache(t *testing.T) {
	t.Parallel()
	seen := make(chan request, 1)
	r, g := keeping(t, ableGuest, "", func(gu *guest, q request) { seen <- q; gu.say(running); <-gu.end })
	c, err := cache.Open(cache.Options{Dir: t.TempDir(), LimitMB: 1000, DiskMB: 4, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	g.release("2.301.0", 4*24*time.Hour)
	r.keep(t)
	r.until(t, "ready", func() bool { r.mu.Lock(); defer r.mu.Unlock(); return r.runners.Next != nil })
	r.mu.Lock()
	r.o.Cache, r.setup.Cache = c, true
	r.mu.Unlock()
	r.start(t, "m-1")
	if q := <-seen; q.Runner == nil || q.Runner.Device != "vde" {
		t.Errorf("%+v", q.Runner)
	}
}

func TestAFreshReleaseWaitsUnlessTheOldRunnerIsRefused(t *testing.T) {
	t.Parallel()
	refuse := func(gu *guest, _ request) {
		gu.say(running)
		time.Sleep(20 * time.Millisecond)
		gu.say(`{"type":"finished","exit_code":7,"cache":null}`)
		time.Sleep(20 * time.Millisecond)
	}
	r, g := keeping(t, ableGuest, "", refuse)
	g.release("2.301.0", time.Hour)
	r.keep(t)
	r.until(t, "GitHub was asked", func() bool { return g.asked.Load() > 3 })
	if s := r.state(); s.Next != nil {
		t.Fatal("a release of today was taken at once")
	}
	v := r.start(t, "m-1")
	if err := v.Wait(t.Context()); !errors.Is(err, runner.ErrRefused) || strings.Contains(err.Error(), "image/build.sh") {
		t.Errorf("%v", err)
	}
	_ = v.Destroy(t.Context())
	r.until(t, "it is fetched now", func() bool { return r.state().Next != nil })
	r.until(t, "a job can get it", func() bool { r.mu.Lock(); defer r.mu.Unlock(); return r.runners.Next != nil })
	if a, b := r.start(t, "m-2"), r.start(t, "m-3"); a.RunnerVersion != "2.301.0" || b.RunnerVersion != "2.300.0" {
		t.Error("the trial with one job was skipped", a.RunnerVersion, b.RunnerVersion)
	}
}

func TestARunnerThatDoesNotStartIsNeverUsed(t *testing.T) {
	t.Parallel()
	r, g := keeping(t, ableGuest, "Segmentation fault", func(gu *guest, q request) { gu.say(running); <-gu.end })
	g.release("2.301.0", 4*24*time.Hour)
	r.keep(t)
	r.until(t, "it is put aside", func() bool { return len(r.state().Bad) == 1 })
	if s := r.state(); s.Next != nil || !strings.Contains(s.Problem, "2.301.0 did not work here") {
		t.Errorf("%+v", s)
	}
	v := r.startDone(t, "m-1")
	if v.RunnerVersion != "2.300.0" {
		t.Error(v.RunnerVersion)
	}
	r.works(t, v, "succeeded")
	g.release("2.302.0", 4*24*time.Hour) // the next one gets its own chance
	r.until(t, "the next one is tried", func() bool { return len(r.state().Bad) == 2 })
	if _, err := os.Stat(filepath.Join(r.o.Dir, "runner", "2.301.0")); err == nil {
		t.Error("the disk is still there")
	}
}

func TestWithoutUpdatesTheLastGoodRunnerStays(t *testing.T) {
	t.Parallel()
	r, g := keeping(t, ableGuest, "", func(gu *guest, q request) { gu.say(running); <-gu.end })
	g.release("2.301.0", 4*24*time.Hour)
	r.keep(t)
	r.until(t, "ready", func() bool { r.mu.Lock(); defer r.mu.Unlock(); return r.runners.Next != nil })
	r.works(t, r.startDone(t, "m-1"), "succeeded")
	r.until(t, "good", func() bool { r.mu.Lock(); defer r.mu.Unlock(); return r.runners.Good != nil })
	if err := r.Configure(runner.Setup{Limit: 1, CPUs: 2, MemoryMB: 1, Targets: []string{"o/r"}}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	asked := g.asked.Load()
	g.release("2.302.0", 4*24*time.Hour)
	time.Sleep(200 * time.Millisecond)
	if g.asked.Load() != asked {
		t.Error("GitHub is still asked")
	}
	if v := r.start(t, "m-2"); v.RunnerVersion != "2.301.0" {
		t.Error(v.RunnerVersion)
	}
}

// startDone is start for a guest that ends when its VM is ended.
func (r rig) startDone(t *testing.T, name string) *vm {
	v := r.start(t, name)
	go func() {
		time.Sleep(50 * time.Millisecond)
		if g := r.net.guest(v.ID); g != nil { // else it is gone already
			g.kill()
		}
	}()
	return v
}

func TestAnImageFromBeforeKeepsItsOwnRunner(t *testing.T) {
	t.Parallel()
	r, g := keeping(t, "", "", func(gu *guest, q request) {
		if q.Runner != nil {
			t.Error("the guest was sent a runner")
		}
		gu.say(running)
		<-gu.end
	})
	g.release("2.301.0", 4*24*time.Hour)
	r.keep(t)
	r.until(t, "it is noted", func() bool { return r.state().Unable == "2026.01.01" })
	time.Sleep(50 * time.Millisecond)
	if g.asked.Load() != 0 || r.state().Next != nil {
		t.Error("a runner was fetched that nothing can use")
	}
	if v := r.start(t, "m-1"); v.RunnerVersion != "2.300.0" {
		t.Error(v.RunnerVersion)
	}
}

func TestADamagedRunnerDiskIsNotUsed(t *testing.T) {
	t.Parallel()
	r, g := keeping(t, ableGuest, "", func(gu *guest, q request) { gu.say(running); <-gu.end })
	g.release("2.301.0", 4*24*time.Hour)
	r.keep(t)
	r.until(t, "ready", func() bool { r.mu.Lock(); defer r.mu.Unlock(); return r.runners.Next != nil })
	g.fail.Store(true) // or it is there again at once
	if err := os.WriteFile(r.o.Runners.Path("2.301.0"), []byte(strings.Repeat("e", 1024)), 0o644); err != nil {
		t.Fatal(err)
	}
	if v := r.start(t, "m-1"); v.RunnerVersion != "2.300.0" {
		t.Error(v.RunnerVersion)
	}
}

func TestARunnerIsNotMadeWhileAJobRuns(t *testing.T) {
	t.Parallel()
	r, g := keeping(t, ableGuest, "", func(gu *guest, q request) { gu.say(running); <-gu.end })
	r.keep(t)
	v := r.start(t, "m-1")
	g.release("2.301.0", 4*24*time.Hour)
	r.until(t, "GitHub said so", func() bool { n := r.state().Newest; return n != nil && n.Version == "2.301.0" })
	time.Sleep(700 * time.Millisecond)
	if r.state().Next != nil {
		t.Error("it was made beside a job")
	}
	r.net.guest(v.ID).kill()
	_ = v.Wait(t.Context())
	_ = v.Destroy(t.Context())
	r.until(t, "it is made after the job", func() bool { return r.state().Next != nil })
}

func TestOfflineChangesNothingForJobs(t *testing.T) {
	t.Parallel()
	r, g := keeping(t, ableGuest, "", func(gu *guest, q request) { gu.say(running); <-gu.end })
	g.fail.Store(true)
	r.keep(t)
	r.until(t, "it is tried again", func() bool { return g.asked.Load() > 2 })
	if s := r.state(); !strings.Contains(s.Problem, "offline") || !s.Checked.IsZero() {
		t.Errorf("%+v", s)
	}
	r.start(t, "m-1")
	g.fail.Store(false)
	r.until(t, "the note goes", func() bool { return r.state().Problem == "" })
}

// result reports a job on a runner that then goes away.
func (r rig) result(t *testing.T, name, result string) string {
	t.Helper()
	before := r.state().Next
	v := r.startDone(t, name)
	r.works(t, v, result)
	if before == nil || result == "succeeded" {
		time.Sleep(2 * r.runnerTimes.Report)
		return v.RunnerVersion
	}
	r.until(t, "the miss of "+name+" is counted", func() bool {
		now := r.state().Next
		return now == nil || now.Misses != before.Misses || now.Old != before.Old || !now.Rests.Equal(before.Rests)
	})
	return v.RunnerVersion
}

func untilNext(t *testing.T, r rig) {
	t.Helper()
	r.until(t, "a newer runner is ready", func() bool { r.mu.Lock(); defer r.mu.Unlock(); return r.runners.Next != nil && !r.making })
}

func still(gu *guest, _ request) { gu.say(running); <-gu.end }

func TestJobsThatFailAnywayDoNotBlameTheRunner(t *testing.T) {
	t.Parallel()
	r, g := keeping(t, ableGuest, "", still)
	g.release("2.301.0", 4*24*time.Hour)
	r.keep(t)
	untilNext(t, r)
	for i := range 2 * ghrunner.Tries {
		want := map[bool]string{true: "2.301.0", false: "2.300.0"}[i < ghrunner.Tries]
		if v := r.result(t, fmt.Sprintf("n-%d", i), "failed"); v != want {
			t.Fatal(i, v)
		}
	}
	if v := r.result(t, "n-9", "succeeded"); v != "2.301.0" {
		t.Fatalf("the new one had no second turn: %s", v)
	}
	r.until(t, "it is good", func() bool { return r.state().Good != nil })
}

func TestManyJobsAtOnceStillTryOneNewRunner(t *testing.T) {
	t.Parallel()
	r, g := keeping(t, ableGuest, "", still)
	g.release("2.301.0", 4*24*time.Hour)
	r.keep(t)
	untilNext(t, r)
	got := make(chan string, 8)
	for i := range 8 {
		go func() {
			s := spec
			s.Name, s.Announced = fmt.Sprintf("m-%d", i), true
			v, err := r.Start(t.Context(), s)
			if err != nil {
				t.Error(err)
				got <- ""
				return
			}
			got <- v.(*vm).RunnerVersion
		}()
	}
	n := 0
	for range 8 {
		if <-got == "2.301.0" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d jobs got the new runner", n)
	}
}

// GitHub may have reported the job, and even its end, before the VM says 7.
func TestAJobCannotClaimThatItsRunnerWasRefused(t *testing.T) {
	t.Parallel()
	r, g := keeping(t, ableGuest, "", func(gu *guest, _ request) {
		gu.say(running)
		time.Sleep(60 * time.Millisecond)
		gu.say(`{"type":"finished","exit_code":7,"cache":null}`)
		time.Sleep(20 * time.Millisecond)
	})
	g.release("2.301.0", time.Hour)
	r.keep(t)
	for i, ended := range []bool{true, false} {
		v := r.start(t, fmt.Sprintf("m-%d", i))
		r.JobStarted(v.Runner, runner.Job{})
		if ended {
			r.JobEnded(v.Runner, runner.Job{Result: "succeeded"})
		}
		_ = v.Wait(t.Context())
		_ = v.Destroy(t.Context())
	}
	s := spec
	s.Name = "polled" // GitHub does not say which jobs it had
	i, err := r.Start(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	_ = i.Wait(t.Context())
	time.Sleep(300 * time.Millisecond)
	if st := r.state(); st.Refused != "" || st.Next != nil {
		t.Errorf("%+v", st)
	}
}

func TestAWaitingVMGivesWayToANewRunner(t *testing.T) {
	r, g := keeping(t, ableGuest, "", still)
	free, err := availableMB()
	if err != nil {
		t.Fatal(err)
	}
	r.keep(t)
	// The waiting VM takes all but what must stay free anyway.
	if err := r.Configure(runner.Setup{Limit: 1, CPUs: 2, MemoryMB: free - keepMemoryMB - 500, Prestart: true, KeepRunner: true, Targets: []string{"o/r"}}); err != nil {
		t.Fatal(err)
	}
	r.until(t, "a VM waits", r.hasWaiting)
	g.release("2.301.0", 4*24*time.Hour)
	untilNext(t, r)
	r.until(t, "a VM waits again", r.hasWaiting)
}

func TestAWithdrawnRunnerIsNotUsed(t *testing.T) {
	t.Parallel()
	r, g := keeping(t, ableGuest, "", still)
	g.release("2.301.0", 4*24*time.Hour)
	r.keep(t)
	untilNext(t, r)
	r.result(t, "m-1", "succeeded")
	r.until(t, "it is good", func() bool { return r.state().Good != nil })
	g.release("2.300.5", 20*24*time.Hour) // only not the newest any more
	r.until(t, "GitHub said so", func() bool { n := r.state().Newest; return n != nil && n.Version == "2.300.5" })
	if r.state().Good == nil {
		t.Fatal("it is still there at GitHub")
	}
	g.gone.Store(true)
	r.until(t, "it is not used", func() bool { s := r.state(); return s.Good == nil })
	r.until(t, "the older one comes", func() bool { s := r.state(); return s.Next != nil && s.Next.Version == "2.300.5" })
}

func TestWithoutADiskToWriteToGitHubIsNotFlooded(t *testing.T) {
	t.Parallel()
	r, g := keeping(t, ableGuest, "", still)
	r.runnerTimes.Every, r.runnerTimes.Retry, r.runnerTimes.Hurry = time.Hour, time.Hour, time.Hour
	if err := os.WriteFile(filepath.Join(r.o.Dir, "runner"), nil, 0o600); err != nil { // no folder can be there
		if err := errors.Join(os.MkdirAll(r.o.Dir, 0o700), os.WriteFile(filepath.Join(r.o.Dir, "runner"), nil, 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	r.keep(t)
	r.until(t, "GitHub was asked", func() bool { return g.asked.Load() > 0 })
	time.Sleep(200 * time.Millisecond)
	if n := g.asked.Load(); n != 1 {
		t.Errorf("asked %d times", n)
	}
}

// The service runs with this umask, and a VM reads its files as another user.
func TestWhatAVMReadsCanBeReadByIt(t *testing.T) {
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)
	other, err := os.MkdirTemp("/dev/shm", "homerun-test-")
	if err != nil {
		t.Skip(err)
	}
	defer os.RemoveAll(other)
	from := filepath.Join(t.TempDir(), "a")
	if err := errors.Join(os.WriteFile(from, []byte("x"), 0o600), os.Chmod(from, 0o644)); err != nil {
		t.Fatal(err)
	}
	made := filepath.Join(t.TempDir(), "made")
	for _, to := range []string{filepath.Join(filepath.Dir(from), "b"), filepath.Join(other, "b")} {
		if err := linkOrCopy(from, to); err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(sparse(made, 1024), takeFile(made, to+"-disk", 512)); err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{to, to + "-disk"} {
			if i, err := os.Stat(f); err != nil || i.Mode().Perm() != 0o644 {
				t.Errorf("%s: %v %v", f, i.Mode(), err)
			}
		}
	}
}

func TestAProblemThatStaysIsNoted(t *testing.T) {
	t.Parallel()
	r, g := keeping(t, ableGuest, "", still)
	r.keep(t)
	v := r.start(t, "m-1") // it never ends
	g.release("2.301.0", 4*24*time.Hour)
	r.until(t, "it is noted", func() bool { s := r.state(); return !s.Behind.IsZero() && s.Waits == "jobs run all the time" })
	r.net.guest(v.ID).kill()
	r.works(t, v, "succeeded")
	untilNext(t, r)
	r.result(t, "m-2", "succeeded")
	r.until(t, "the note goes", func() bool { s := r.state(); return s.Behind.IsZero() && s.Waits == "" })
}

// With polling, GitHub reports most results, but not every start.
func TestPollingFindsOutThatANewRunnerWorks(t *testing.T) {
	t.Parallel()
	r, g := keeping(t, ableGuest, "", still)
	g.release("2.301.0", 4*24*time.Hour)
	r.keep(t)
	untilNext(t, r)
	i, err := r.Start(t.Context(), spec) // not announced
	if err != nil {
		t.Fatal(err)
	}
	r.JobEnded(spec.Name, runner.Job{Result: "succeeded"})
	r.until(t, "it is good", func() bool { return r.state().Good != nil })
	_ = i.Destroy(t.Context())
}

// polled is a job that GitHub says nothing about, except its result if there is one.
func (r rig) polled(t *testing.T, name, result string) string {
	t.Helper()
	s := spec
	s.Name = name
	i, err := r.Start(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	v := i.(*vm)
	go func() { time.Sleep(20 * time.Millisecond); r.net.guest(v.ID).kill() }()
	if result != "" {
		r.JobEnded(name, runner.Job{Result: result, Repo: "o/r"})
	}
	_ = v.Wait(t.Context())
	_ = v.Destroy(t.Context())
	time.Sleep(2 * r.runnerTimes.Report)
	return v.RunnerVersion
}

func TestPollingNeverStaysOnADeadRunner(t *testing.T) {
	t.Parallel()
	const older, newer = "2.300.0", "2.301.0"
	for name, c := range map[string]struct {
		dead  string // its runners take no job
		doubt bool   // the new one failed before
	}{"the new one": {newer, false}, "the old one": {older, true}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, g := keeping(t, ableGuest, "", still)
			g.release(newer, 4*24*time.Hour)
			r.keep(t)
			untilNext(t, r)
			if c.doubt {
				for i := range ghrunner.Tries {
					if v := r.polled(t, fmt.Sprintf("f-%d", i), "failed"); v != newer {
						t.Fatal(v)
					}
				}
			}
			dead := 0
			for i := range 8 {
				n := fmt.Sprintf("m-%d", i)
				r.mu.Lock()
				v, _ := r.pick(image.Image{Manifest: image.Manifest{RunnerVersion: older}}, nil)
				r.mu.Unlock()
				if v == c.dead {
					r.polled(t, n, "")
					dead++
				} else {
					r.polled(t, n, "succeeded")
				}
			}
			if dead > ghrunner.Tries {
				t.Errorf("%d of 8 jobs got the dead runner", dead)
			}
		})
	}
	// Both dead, such as while GitHub has a fault: each has its turns.
	r, g := keeping(t, ableGuest, "", still)
	g.release(newer, 4*24*time.Hour)
	r.keep(t)
	untilNext(t, r)
	seen := ""
	for i := range 3 * ghrunner.Tries {
		seen += map[string]string{older: "o", newer: "n"}[r.polled(t, fmt.Sprintf("b-%d", i), "")]
	}
	if seen != "nnnooonnn" {
		t.Error(seen)
	}
}

func TestTurnedOffTheTrialStops(t *testing.T) {
	t.Parallel()
	r, g := keeping(t, ableGuest, "", still)
	g.release("2.301.0", 4*24*time.Hour)
	r.keep(t)
	untilNext(t, r)
	off := runner.Setup{Limit: 1, CPUs: 2, MemoryMB: 1, Targets: []string{"o/r"}}
	if err := r.Configure(off); err != nil {
		t.Fatal(err)
	}
	if v := r.start(t, "m-1"); v.RunnerVersion != "2.300.0" {
		t.Error("the trial goes on with", v.RunnerVersion)
	}
	// Also in the middle of making one.
	r, g = keeping(t, ableGuest, "", still)
	fetching, ended := make(chan bool), make(chan bool)
	r.fetch = func(ctx context.Context, _ ghrunner.Release, _ string) error {
		close(fetching)
		<-ctx.Done()
		close(ended)
		return ctx.Err()
	}
	g.release("2.301.0", 4*24*time.Hour)
	r.keep(t)
	<-fetching
	if err := r.Configure(off); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Error("the download goes on")
	}
}

func TestARefusalIsAskedAboutEveryTenMinutes(t *testing.T) {
	b := New(Options{})
	defer b.Close()
	b.jitter = b.runnerTimes.Every / 4
	now := time.Now()
	at := func(ago time.Duration) ghrunner.State {
		return ghrunner.State{Tried: now.Add(-ago), Checked: now.Add(-ago)}
	}
	if !b.askDue(at(11*time.Minute), true) || b.askDue(at(9*time.Minute), true) {
		t.Error("not every 10 minutes")
	}
	if b.askDue(at(13*time.Hour), false) || !b.askDue(at(16*time.Hour), false) {
		t.Error("all machines ask at once, or too seldom")
	}
}

// Whatever is wrong with a new runner, only a few jobs in a row get it.
func TestARunnerThatBringsNothingLosesItsTurn(t *testing.T) {
	t.Parallel()
	const older, newer = "2.300.0", "2.301.0"
	for name, one := range map[string]func(r rig, name string) *vm{
		"it ends without a job": func(r rig, name string) *vm {
			v := r.startDone(t, name)
			_ = v.Wait(t.Context())
			return v
		},
		"it stays, but takes no job": func(r rig, name string) *vm { return r.start(t, name) },
		"its jobs fail": func(r rig, name string) *vm {
			v := r.startDone(t, name)
			r.JobStarted(name, runner.Job{})
			r.JobEnded(name, runner.Job{Result: "failed"})
			return v
		},
		"its jobs are canceled": func(r rig, name string) *vm {
			v := r.startDone(t, name)
			r.JobEnded(name, runner.Job{Result: "canceled"})
			return v
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, g := keeping(t, ableGuest, "", still)
			g.release(newer, 4*24*time.Hour)
			r.keep(t)
			untilNext(t, r)
			for i := range ghrunner.Tries {
				v := one(r, fmt.Sprintf("n-%d", i))
				if v.RunnerVersion != newer {
					t.Fatal(i, v.RunnerVersion)
				}
				if err := v.Destroy(t.Context()); err != nil {
					t.Fatal(err)
				}
				time.Sleep(3 * r.runnerTimes.Report)
			}
			for i := range ghrunner.Tries + 1 {
				if v := r.result(t, fmt.Sprintf("o-%d", i), "succeeded"); v != older {
					t.Fatal(i, v)
				}
			}
			s := r.state()
			if s.Next == nil || s.Next.Rests.IsZero() || s.Good != nil {
				t.Errorf("%+v", s)
			}
		})
	}
}

// All jobs may ask for another size than the waiting VM has.
func TestAWaitingVMDoesNotKeepTheNewRunnerFromJobs(t *testing.T) {
	t.Parallel()
	const newer = "2.301.0"
	r, g := keeping(t, ableGuest, "", still)
	g.release(newer, 4*24*time.Hour)
	r.keep(t)
	untilNext(t, r)
	if err := r.Configure(runner.Setup{Limit: 3, CPUs: 2, MemoryMB: 1, Prestart: true, KeepRunner: true, Targets: []string{"o/r"}}); err != nil {
		t.Fatal(err)
	}
	r.until(t, "a VM waits with it", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.waiting != nil && r.waiting.RunnerVersion == newer
	})
	large := spec
	large.Name, large.Announced, large.Size = "large", true, runner.Size{CPUs: 4, MemoryMB: 2}
	i, err := r.Start(t.Context(), large)
	if err != nil {
		t.Fatal(err)
	}
	if v := i.(*vm).RunnerVersion; v != newer {
		t.Fatal("the job got", v)
	}
	// Now the waiting VM has lost its place, so its job must not be a second try.
	if v := r.start(t, "usual"); v.RunnerVersion == newer {
		t.Error("two jobs try the new runner at once")
	}
	r.JobEnded("large", runner.Job{Result: "succeeded"})
	r.until(t, "it is good", func() bool { return r.state().Good != nil })
}

func TestAWrongClockDoesNotPutARunnerAsideForEver(t *testing.T) {
	t.Parallel()
	r, g := keeping(t, ableGuest, "", still)
	if err := r.o.Runners.Change(func(s *ghrunner.State) { s.Bad = map[string]time.Time{"2.301.0": time.Now().AddDate(5, 0, 0)} }); err != nil {
		t.Fatal(err)
	}
	r.changeRunners(func(*ghrunner.State) {})
	g.release("2.301.0", 4*24*time.Hour)
	r.keep(t)
	untilNext(t, r)
}
