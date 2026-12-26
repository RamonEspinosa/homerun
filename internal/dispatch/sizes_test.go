package dispatch

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/githubapi"
	"github.com/RamonEspinosa/homerun/internal/runner"
	"github.com/RamonEspinosa/homerun/internal/runner/fake"
)

// waitingHub also answers whether jobs wait, as GitHub's REST API does.
type waitingHub struct{ *hub }

type waitingSource struct{ *hubSource }

func (h waitingHub) Open(ctx context.Context, t config.Target, o Options, replace bool) (Source, error) {
	s, err := h.hub.Open(ctx, t, o, replace)
	if err != nil {
		return nil, err
	}
	return waitingSource{s.(*hubSource)}, nil
}

// Waiting gives the jobs of each target IDs from a thousand of its own.
func (s waitingSource) Waiting(context.Context) (map[int64]string, error) {
	out := map[int64]string{}
	s.with(func() {
		s.asks++
		for name, label := range s.label {
			first := int64(1000)
			if strings.Contains(name, "@") {
				first = 2000
			}
			for i := range min(s.queued[name], 100) {
				out[first+int64(i)] = label
			}
		}
	})
	return out, nil
}

// sized plans for 12 CPUs and 12 GB: a usual job takes 2 and 3, a large one 4 and 8.
func (r *rig) sized(p Provider, large bool, names ...string) {
	usual := runner.Size{CPUs: 2, MemoryMB: 3 << 10}
	plan := Plan{Provider: p, Revision: "s", Options: Options{Name: "m", Label: "ci"}, Limit: 4, CPUs: 12, MemoryMB: 12 << 10, Usual: usual,
		Named: func(pool string) Options { return Options{Name: "m-" + pool, Label: "ci-" + pool} }}
	if large {
		plan.KeepRoom = true
		plan.Pools = map[string]Pool{"": {Options: plan.Options, CPUs: 2, MemoryMB: 3 << 10}, "large": {Options: plan.Named("large"), CPUs: 4, MemoryMB: 8 << 10}}
	}
	for _, name := range names {
		t, err := config.ParseTarget(name)
		if err != nil {
			r.Fatal(err)
		}
		if plan.Targets = append(plan.Targets, t); large {
			plan.Targets = append(plan.Targets, t.In("large"))
		}
	}
	r.d.Apply(plan)
}

func patient() Timing {
	timing := fast
	timing.Patience, timing.Look = 40*time.Millisecond, 40*time.Millisecond
	return timing
}

func (r *rig) count(pool string) (n int) {
	for _, i := range r.backend.Live() {
		if i.Spec.Pool == pool {
			n++
		}
	}
	return n
}

// endsAt is ends for a target of any pool.
func (r *rig) endsAt(id string, i *fake.Instance) {
	var news chan struct{}
	left := 0
	r.hub.with(func() { r.hub.jobs[id]--; left, news = r.hub.jobs[id], r.hub.news[id] })
	r.d.mu.Lock()
	t := r.d.targets[id]
	r.d.mu.Unlock()
	r.d.report(t, Report{Wanted: left, Completed: []string{i.Name()}})
	news <- struct{}{}
	i.Finish()
	r.until("the runner is gone", func() bool { return !slices.Contains(r.backend.Live(), i) })
}

// begun tells that every runner got its job, as GitHub does within seconds.
func (r *rig) begun() {
	for _, i := range r.backend.Live() {
		id := i.Spec.Target
		if i.Spec.Pool != "" {
			id += "@" + i.Spec.Pool
		}
		r.d.mu.Lock()
		t, x := r.d.targets[id], r.d.runs[i.Name()]
		news := t != nil && x != nil && !x.busy
		r.d.mu.Unlock()
		if news {
			r.d.report(t, Report{Wanted: -1, Started: []string{i.Name()}})
		}
	}
}

func TestSizesRunSideBySide(t *testing.T) {
	r := start(t, newHub(), fake.New(), nil, fast)
	r.hub.jobs["o/a"], r.hub.jobs["o/a@large"] = 0, 1
	r.sized(r.hub, true, "o/a")
	r.live(1)
	r.hub.set("o/a", 3, Report{})
	r.steady(2) // 8 + 3 of 12 GB
	if r.count("large") != 1 || r.count("") != 1 {
		t.Errorf("%d large and %d usual jobs", r.count("large"), r.count(""))
	}
	r.hub.with(func() {
		if r.hub.label["o/a"] != "ci" || r.hub.label["o/a@large"] != "ci-large" {
			t.Errorf("labels: %v", r.hub.label)
		}
	})
}

// GitHub does not say that a job waits while it is offered no room, and each small
// job takes the room that the one before leaves.
func TestALargeJobGetsRoomBesideAStreamOfSmallOnes(t *testing.T) {
	h := newHub()
	h.assigns = true
	h.queued["o/a"] = 1000
	r := start(t, h, fake.New(), nil, patient())
	r.sized(waitingHub{h}, true, "o/a")
	r.until("a full machine", func() bool { return r.count("") == 4 })
	h.with(func() { h.queued["o/a@large"] = 1 })
	for ended := 0; r.count("large") == 0; ended++ {
		if ended > 60 {
			t.Fatal("the large job starves")
		}
		r.begun()
		time.Sleep(20 * time.Millisecond)
		for _, i := range r.backend.Live() {
			if i.Spec.Pool == "" {
				r.endsAt("o/a", i)
				break
			}
		}
	}
	h.with(func() {
		if h.queued["o/a"] == 0 {
			t.Error("the stream ended, so this proves nothing")
		}
	})
	r.until("small jobs beside it", func() bool { return r.count("") == 1 })
}

// Keeping room for jobs that do not exist would waste the machine.
func TestNoRoomIsKeptForLargeJobsThatDoNotWait(t *testing.T) {
	h := newHub()
	h.assigns = true
	h.queued["o/a"] = 1000
	r := start(t, h, fake.New(), nil, patient())
	r.sized(waitingHub{h}, true, "o/a")
	r.until("a full machine", func() bool { return r.count("") == 4 })
	h.with(func() { h.asks = 0 })
	r.until("GitHub was asked again and again", func() (ok bool) { h.with(func() { ok = h.asks >= 3 }); return ok })
	r.d.mu.Lock()
	claim := len(r.d.targets["o/a@large"].waiting)
	r.d.mu.Unlock()
	if claim > 0 || r.count("") != 4 {
		t.Errorf("room is kept for %d jobs, %d run", claim, r.count(""))
	}
}

// The job for which room was kept may be canceled meanwhile.
func TestKeptRoomIsGivenBack(t *testing.T) {
	h := newHub()
	h.assigns = true
	h.queued["o/a"], h.queued["o/a@large"] = 4, 0
	r := start(t, h, fake.New(), nil, patient())
	r.sized(waitingHub{h}, true, "o/a")
	r.until("a full machine", func() bool { return r.count("") == 4 })
	r.begun()
	h.with(func() { h.queued["o/a@large"] = 1 })
	claimed := func() bool {
		r.d.mu.Lock()
		defer r.d.mu.Unlock()
		return len(r.d.targets["o/a@large"].waiting) > 0
	}
	r.until("room is kept", claimed)
	h.with(func() { h.queued["o/a@large"] = 0; h.queued["o/a"] = 9 })
	r.endsAt("o/a", r.backend.Live()[0]) // not enough for the large one yet
	r.until("small jobs again", func() bool { return r.count("") == 4 && !claimed() })
}

// GitHub's list may still name a job that nobody can get.
func TestRoomIsNotOfferedForEver(t *testing.T) {
	h := newHub()
	h.assigns = true
	h.queued["o/a"] = 4
	r := start(t, h, fake.New(), nil, patient())
	r.sized(lyingHub{h}, true, "o/a")
	r.until("a full machine", func() bool { return r.count("") == 4 })
	r.begun()
	time.Sleep(2 * patient().Patience)
	h.with(func() { h.queued["o/a"] = 9 })
	for range 3 {
		r.endsAt("o/a", r.backend.Live()[0])
	}
	r.until("small jobs again", func() bool { return r.count("") == 4 })
}

type lyingHub struct{ *hub }
type lyingSource struct{ *hubSource }

func (h lyingHub) Open(ctx context.Context, t config.Target, o Options, replace bool) (Source, error) {
	s, err := h.hub.Open(ctx, t, o, replace)
	if err != nil {
		return nil, err
	}
	return lyingSource{s.(*hubSource)}, nil
}

func (lyingSource) Waiting(context.Context) (map[int64]string, error) {
	return map[int64]string{1: "ci-large"}, nil
}

// Removing or renaming a size must not interrupt its job, nor touch the usual
// registration, and its job goes on taking up memory.
func TestARemovedSizeEndsAfterItsJobs(t *testing.T) {
	h := newHub()
	named := map[string]string{}
	h.jobs["o/a@large"] = 1
	r := start(t, h, fake.New(), nil, fast)
	r.sized(namingHub{h, named}, true, "o/a")
	r.live(1)
	large := r.backend.Live()[0]
	r.begun()
	r.sized(namingHub{h, named}, false, "o/a")
	h.set("o/a", 4, Report{})
	r.steady(2) // 8 + 3 of 12 GB
	if r.count("large") != 1 {
		t.Fatal("the job was ended")
	}
	r.d.mu.Lock()
	gone := r.d.targets["o/a@large"]
	r.d.mu.Unlock()
	r.d.report(gone, Report{Wanted: 0, Completed: []string{large.Name()}})
	large.Finish()
	r.live(4)
	r.until("the registration is removed", func() bool { return !slices.Contains(r.store.Targets(), "o/a@large") })
	h.with(func() {
		if len(named) != 1 || named["o/a@large"] != "m-large" {
			t.Errorf("unregistered %v", named)
		}
	})
}

// namingHub notes under which name a target is unregistered.
type namingHub struct {
	*hub
	names map[string]string
}

func (h namingHub) Unregister(ctx context.Context, t config.Target, o Options) error {
	h.with(func() { h.names[t.ID()] = o.Name })
	return h.hub.Unregister(ctx, t, o)
}

// sizedInstance knows its size, as a VM does from its record.
type sizedBackend struct{ *fake.Backend }
type sizedInstance struct{ *fake.Instance }

func (sizedInstance) Size() runner.Size { return runner.Size{CPUs: 4, MemoryMB: 11 << 10} }

func (b sizedBackend) Recover(ctx context.Context) (out []runner.Instance, err error) {
	all, err := b.Backend.Recover(ctx)
	for _, i := range all {
		out = append(out, sizedInstance{i.(*fake.Instance)})
	}
	return out, err
}

// The settings may have changed while the service was down.
func TestARunnerFromBeforeARestartTakesWhatItHas(t *testing.T) {
	h, b, store := newHub(), fake.New(), inMemory()
	if _, err := b.Start(t.Context(), runner.Spec{Name: "m-large-x", Target: "o/a", Pool: "large"}); err != nil {
		t.Fatal(err)
	}
	_ = store.AddTarget("o/a@large")
	_ = store.AddRunner("m-large-x", RunnerRecord{Target: "o/a@large", ID: 1})
	h.jobs["o/a"], h.jobs["o/a@large"] = 4, 1
	ctx, cancel := context.WithCancel(t.Context())
	d, err := New(ctx, sizedBackend{b}, store, fast, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{t, h, b, store, d, func() { cancel(); d.Wait() }}
	t.Cleanup(r.stop)
	r.sized(h, true, "o/a")
	r.steady(1) // 11 of 12 GB
}

func TestAJobMayWaitAlthoughSlotsAreFree(t *testing.T) {
	r := start(t, newHub(), fake.New(), nil, fast)
	r.hub.jobs["o/a"] = 2
	r.sized(r.hub, true, "o/a")
	r.live(2)
	if !r.d.Tight() {
		t.Error("a large job has room beside 6 of 12 GB")
	}
	r.sized(r.hub, false, "o/a")
	if r.d.Tight() {
		t.Error("without sizes, only slots count")
	}
}

// asking counts questions and always gives the same answer.
type askingHub struct {
	*hub
	jobs map[int64]string
	err  error
}
type askingSource struct {
	*hubSource
	h askingHub
}

func (h askingHub) Open(ctx context.Context, t config.Target, o Options, replace bool) (Source, error) {
	s, err := h.hub.Open(ctx, t, o, replace)
	if err != nil {
		return nil, err
	}
	return askingSource{s.(*hubSource), h}, nil
}

func (s askingSource) Waiting(context.Context) (map[int64]string, error) {
	s.with(func() { s.asks++ })
	return s.h.jobs, s.h.err
}

func (h askingHub) asked() (n int) {
	h.with(func() { n = h.asks })
	return n
}

func crowded(t *testing.T, h askingHub, names ...string) *rig {
	h.assigns = true
	h.queued["o/a"] = 4
	r := start(t, h.hub, fake.New(), nil, patient())
	r.sized(h, true, names...)
	r.until("a full machine", func() bool { return r.count("") == 4 })
	r.begun()
	return r
}

func TestNobodyLooksForJobsWhilePaused(t *testing.T) {
	h := askingHub{hub: newHub()}
	r := crowded(t, h, "o/a")
	r.until("a first question", func() bool { return h.asked() > 0 })
	r.d.Pause(true)
	time.Sleep(10 * time.Millisecond)
	before := h.asked()
	time.Sleep(5 * patient().Patience)
	if n := h.asked() - before; n != 0 {
		t.Errorf("%d questions while paused", n)
	}
	r.d.Pause(false)
	r.until("the next question", func() bool { return h.asked() > before })
}

// GitHub's limit is one for all repos.
func TestARateLimitStopsAllQuestions(t *testing.T) {
	h := askingHub{hub: newHub(), err: &githubapi.Error{Status: 429, Wait: time.Hour}}
	r := crowded(t, h, "o/a")
	r.until("the refusal", func() bool { return h.asked() > 0 })
	r.sized(h, true, "o/a", "o/b", "o/c")
	time.Sleep(5 * patient().Patience)
	if n := h.asked(); n != 1 {
		t.Errorf("%d questions, although GitHub asked to stay away", n)
	}
}

// lateHub lets a test do something while a runner registers.
type lateHub struct {
	*hub
	meanwhile func()
}
type lateSource struct {
	*hubSource
	meanwhile func()
}

func (h lateHub) Open(ctx context.Context, t config.Target, o Options, replace bool) (Source, error) {
	s, err := h.hub.Open(ctx, t, o, replace)
	if err != nil {
		return nil, err
	}
	return lateSource{s.(*hubSource), h.meanwhile}, nil
}

func (s lateSource) NewRunner(ctx context.Context, name string) (Registration, error) {
	if strings.Contains(name, "large") {
		s.meanwhile()
	}
	return s.hubSource.NewRunner(ctx, name)
}

// Room was granted for the size of that moment, so the job gets no other.
func TestAJobGetsTheSizeItWasCountedWith(t *testing.T) {
	h := newHub()
	h.jobs["o/a"], h.jobs["o/a@large"] = 1, 0
	r := start(t, h, fake.New(), nil, fast)
	grown := make(chan struct{})
	r.sized(lateHub{h, func() { <-grown }}, true, "o/a")
	r.live(1)
	h.set("o/a@large", 1, Report{})
	r.until("it registers", func() bool { _, all := r.d.Status(); return len(all) == 2 })
	r.d.mu.Lock()
	r.d.plan.Pools["large"] = Pool{Options: r.d.plan.Pools["large"].Options, CPUs: 4, MemoryMB: 11 << 10}
	r.d.mu.Unlock()
	close(grown)
	r.live(2)
	total := 0
	for _, i := range r.backend.Live() {
		total += i.Spec.Size.MemoryMB
	}
	if want := (3 + 8) << 10; total != want {
		t.Errorf("the VMs get %d MB, want %d of %d", total, want, 12<<10)
	}
}

// A size or repo can be removed while its jobs run. How they end is still worth knowing.
func TestJobsOfARemovedSizeAreRecordedToTheirEnd(t *testing.T) {
	for _, late := range []bool{false, true} { // GitHub's word can come before or after the VM's end
		h := newHub()
		h.jobs["o/a@large"] = 1
		r := start(t, h, fake.New(), nil, fast)
		r.sized(h, true, "o/a")
		r.live(1)
		i := r.backend.Live()[0]
		job := runner.Job{Repo: "o/a", Name: "build", Run: 7}
		h.set("o/a@large", 1, Report{Started: []string{i.Name()}, Jobs: map[string]runner.Job{i.Name(): job}})
		r.sized(h, false, "o/a")
		r.until("it finishes its jobs", func() bool { all, _ := r.d.Status(); return all[1].State == "finishing jobs before removal" })
		r.until("somebody listens again", func() (ok bool) {
			h.with(func() { ok = h.listeners["o/a@large"] != nil && h.relistened["o/a@large"] > 1 })
			return ok
		})
		job.Result, job.Began, job.Ended = "succeeded", time.Now().Add(-time.Minute), time.Now()
		done := Report{Completed: []string{i.Name()}, Results: map[string]runner.Job{i.Name(): job}}
		if late {
			i.Finish()
			r.live(0)
		}
		h.set("o/a@large", 0, done)
		i.Finish()
		r.until("the registration is removed", func() bool { return !slices.Contains(r.store.Targets(), "o/a@large") })
		r.d.mu.Lock()
		got := slices.Clone(r.d.jobs)
		r.d.mu.Unlock()
		if len(got) != 1 || got[0].Result != "succeeded" || got[0].Job != "build" || got[0].Ended.IsZero() {
			t.Errorf("late %v: remembered %+v", late, got)
		}
	}
}

func TestKeptRoomIsLogged(t *testing.T) {
	h := newHub()
	h.assigns = true
	h.queued["o/a"] = 4
	var log lockedBuffer
	ctx, cancel := context.WithCancel(t.Context())
	b := fake.New()
	d, err := New(ctx, b, inMemory(), patient(), slog.New(slog.NewTextHandler(&log, nil)))
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{t, h, b, d.store, d, func() { cancel(); d.Wait() }}
	t.Cleanup(r.stop)
	r.sized(waitingHub{h}, true, "o/a")
	r.until("a full machine", func() bool { return r.count("") == 4 })
	r.begun()
	h.with(func() { h.queued["o/a@large"] = 1 })
	const kept, given = `msg="the next room is kept for a waiting job" target=o/a@large`, `msg="a job gets the room that was kept for it" target=o/a@large`
	r.until("the first line", func() bool { return strings.Contains(log.String(), kept) })
	for r.count("large") == 0 {
		r.endsAt("o/a", r.backend.Live()[0])
	}
	r.until("the second line", func() bool { return strings.Contains(log.String(), given) })
	if text := log.String(); strings.Count(text, kept) != 1 || strings.Count(text, given) != 1 {
		t.Errorf("not once each:\n%s", text)
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}
