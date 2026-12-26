package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/githubapi"
	"github.com/RamonEspinosa/homerun/internal/runner"
	"github.com/RamonEspinosa/homerun/internal/runner/fake"
	"github.com/RamonEspinosa/homerun/internal/secret"
)

// hub is a stand-in for GitHub: per target, a number of jobs and registrations.
type hub struct {
	mu            sync.Mutex
	jobs          map[string]int
	public        map[string]bool
	repoID        map[string]int64
	allowedErr    error // GitHub's answer about that is not clear
	label         map[string]string
	unregistered  []string
	unregisterErr error
	openErr       map[string]error
	silent        bool // like polling, which does not see every job
	runners       map[int64]string
	busy          map[int64]bool
	nextID        int64
	listeners     map[string]func(Report)
	opens         int
	listenErr     error
	// assigns makes the hub behave like scale sets: jobs stay in queued until
	// the target's offer has room for them, and only then count as wanted.
	assigns     bool
	queued      map[string]int
	news        map[string]chan struct{}
	slowRemoval time.Duration
	over        int // most jobs assigned at once, over all targets
	relistened  map[string]int
	asks        int // how often someone looked for waiting jobs
}

func newHub() *hub {
	return &hub{jobs: map[string]int{}, public: map[string]bool{}, label: map[string]string{},
		runners: map[int64]string{}, busy: map[int64]bool{}, listeners: map[string]func(Report){},
		queued: map[string]int{}, news: map[string]chan struct{}{}}
}

func (h *hub) Allowed(_ context.Context, t config.Target) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.public[t.ID()] {
		return &githubapi.PublicError{Target: t.ID(), ID: h.repoID[t.String()]}
	}
	return h.allowedErr
}

func (h *hub) Open(_ context.Context, t config.Target, o Options, replace bool) (Source, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.openErr[t.ID()]; err != nil {
		return nil, err
	}
	if old, ok := h.label[t.ID()]; ok && old != o.Label && !replace {
		return nil, ErrReplace
	}
	h.label[t.ID()] = o.Label
	h.opens++
	return &hubSource{h, t.ID()}, nil
}

func (h *hub) Unregister(_ context.Context, t config.Target, _ Options) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.unregisterErr != nil {
		return h.unregisterErr
	}
	delete(h.label, t.ID())
	h.unregistered = append(h.unregistered, t.ID())
	return nil
}

// with runs f under the hub's lock.
func (h *hub) with(f func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	f()
}

// set changes a target's number of jobs and tells its listener.
func (h *hub) set(name string, jobs int, r Report) {
	var report func(Report)
	h.with(func() { h.jobs[name] = jobs; report = h.listeners[name] })
	r.Wanted = jobs
	if report != nil {
		report(r)
	}
}

type hubSource struct {
	*hub
	name string
}

func (s *hubSource) Listen(ctx context.Context, offer func() Offer, report func(Report)) error {
	if s.assigns {
		return s.listenAssigned(ctx, offer, report)
	}
	var jobs int
	var err error
	s.with(func() {
		if err = s.listenErr; err == nil {
			jobs = s.jobs[s.name]
			s.listeners[s.name] = report
			if s.relistened == nil {
				s.relistened = map[string]int{}
			}
			s.relistened[s.name]++
		}
	})
	if err != nil {
		return err
	}
	report(Report{Wanted: jobs})
	<-ctx.Done()
	s.with(func() { delete(s.listeners, s.name) })
	return ctx.Err()
}

func (s *hubSource) NewRunner(_ context.Context, name string) (Registration, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	s.runners[s.nextID] = name
	return Registration{ID: s.nextID, JITConfig: secret.New("jit-" + name), Announced: !s.silent}, nil
}

func (s *hubSource) RemoveRunner(_ context.Context, id int64) error {
	time.Sleep(s.slowRemoval)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy[id] {
		return ErrBusy
	}
	delete(s.runners, id)
	return nil
}

var fast = Timing{Tick: 5 * time.Millisecond, Idle: time.Hour, Surplus: 0, Settle: 50 * time.Millisecond,
	MaxJob: time.Hour, Turn: 60 * time.Millisecond, Connect: time.Hour, Gap: 20 * time.Millisecond, Recheck: 5 * time.Millisecond, RetryMin: 10 * time.Millisecond, RetryMax: 20 * time.Millisecond}

type rig struct {
	*testing.T
	hub     *hub
	backend *fake.Backend
	store   *Store
	d       *Dispatcher
	stop    func()
}

// inMemory returns a store that saves nothing, so that a test about something
// else does not depend on the speed of the disk.
func inMemory() *Store {
	return &Store{write: func(string, any) error { return nil }, data: storeData{Runners: map[string]RunnerRecord{}}}
}

func start(t *testing.T, h *hub, b *fake.Backend, store *Store, timing Timing) *rig {
	t.Helper()
	if store == nil {
		store = inMemory()
	}
	ctx, cancel := context.WithCancel(context.Background())
	d, err := New(ctx, b, store, timing, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{t, h, b, store, d, func() { cancel(); d.Wait() }}
	t.Cleanup(r.stop)
	return r
}

func (r *rig) apply(limit int, label string, targets ...string) {
	r.d.Apply(r.plan(limit, label, targets...))
}

func (r *rig) plan(limit int, label string, targets ...string) Plan {
	p := Plan{Provider: r.hub, Revision: label, Options: Options{Name: "m", Label: label}, Limit: limit}
	for _, name := range targets {
		t, _ := config.ParseTarget(name)
		p.Targets = append(p.Targets, t)
	}
	return p
}

func (r *rig) until(what string, ok func() bool) {
	r.Helper()
	for end := time.Now().Add(30 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			ts, rs := r.d.Status()
			r.Fatalf("timed out waiting for: %s\n%+v\n%+v", what, ts, rs)
		}
	}
}

func (r *rig) live(n int) {
	r.Helper()
	r.until(fmt.Sprintf("%d live runners", n), func() bool { return len(r.backend.Live()) == n })
}

func (r *rig) steady(n int) {
	r.Helper()
	r.live(n)
	time.Sleep(30 * time.Millisecond)
	if got := len(r.backend.Live()); got != n {
		r.Fatalf("%d live runners, want %d", got, n)
	}
}

// closed is a backend that cannot isolate anything.
var closed = &fake.Backend{ReadyErr: errors.New("no isolation")}

func TestGateIsRequired(t *testing.T) {
	store, _ := OpenStore(filepath.Join(t.TempDir(), "s"))
	if _, err := New(context.Background(), closed, store, fast, slog.New(slog.DiscardHandler)); !errors.Is(err, runner.ErrGateClosed) {
		t.Fatal(err)
	}
}

// Ten jobs from two repos through one slot: never more than one at a time, all
// get their turn, and the repos alternate.
func TestOneLimitSharedFairly(t *testing.T) {
	r := start(t, newHub(), fake.New(), nil, fast)
	r.hub.jobs["o/a"], r.hub.jobs["o/b"] = 7, 3
	r.apply(1, "l", "o/a", "o/b")
	r.until("both listen", func() bool {
		ts, _ := r.d.Status()
		return ts[0].State == "listening" && ts[1].State == "listening"
	})
	for left := 10; left > 0; left-- {
		r.live(1)
		i := r.backend.Live()[0]
		var jobs int
		r.hub.with(func() { jobs = r.hub.jobs[i.Spec.Target] - 1 })
		r.hub.set(i.Spec.Target, jobs, Report{Completed: []string{i.Name()}})
		i.Finish()
		r.until("the runner is gone", func() bool { return !slices.Contains(r.backend.Live(), i) })
	}
	r.steady(0)
	if r.backend.Peak != 1 || len(r.backend.Started) != 10 {
		t.Errorf("peak %d, started %d", r.backend.Peak, len(r.backend.Started))
	}
	b := 0
	names := map[string]bool{}
	for n, s := range r.backend.Started {
		names[s.Name] = true
		if s.Target == "o/b" {
			b++
		}
		if n == 6 && b != 3 {
			t.Errorf("after 7 jobs o/b had %d turns, want 3", b)
		}
		if s.JITConfig.Reveal() != "jit-"+s.Name {
			t.Error("wrong runner configuration")
		}
	}
	if len(names) != 10 {
		t.Error("a runner name was reused")
	}
	r.until("no registrations are left", func() bool {
		left := 0
		r.hub.with(func() { left = len(r.hub.runners) })
		return left == 0 && len(r.store.Runners()) == 0
	})
}

// GitHub may report a finished job late. The free slot must not go to a runner
// for a job that is already done.
func TestLateCompletionStartsNoExtraRunner(t *testing.T) {
	timing := fast
	timing.Settle = time.Hour
	r := start(t, newHub(), fake.New(), nil, timing)
	r.hub.jobs["o/a"] = 1
	r.apply(1, "l", "o/a")
	r.live(1)
	i := r.backend.Live()[0]
	i.Finish()
	r.steady(0)
	r.hub.set("o/a", 1, Report{Completed: []string{i.Name()}}) // done, and another is waiting
	r.live(1)
}

func TestSlowCleanupAtGitHubDoesNotHoldTheSlot(t *testing.T) {
	h := newHub()
	h.slowRemoval = 3 * time.Second
	r := start(t, h, fake.New(), nil, fast)
	r.hub.jobs["o/a"] = 2
	r.apply(1, "l", "o/a")
	r.live(1)
	first := r.backend.Live()[0]
	r.hub.set("o/a", 1, Report{Completed: []string{first.Name()}})
	began := time.Now()
	first.Finish()
	r.until("the next runner", func() bool { l := r.backend.Live(); return len(l) == 1 && l[0] != first })
	if took := time.Since(began); took > 2*time.Second {
		t.Errorf("the slot was free after %v", took)
	}
}

func TestLostCompletionDoesNotBlockForever(t *testing.T) {
	r := start(t, newHub(), fake.New(), nil, fast)
	r.hub.jobs["o/a"] = 2
	r.apply(1, "l", "o/a")
	r.live(1)
	first := r.backend.Live()[0]
	first.Finish()
	r.until("the next runner", func() bool {
		l := r.backend.Live()
		return len(l) == 1 && l[0] != first
	})
}

func TestCancelledJobFreesItsSlot(t *testing.T) {
	r := start(t, newHub(), fake.New(), nil, fast)
	r.hub.jobs["o/a"] = 1
	r.apply(1, "l", "o/a", "o/b")
	r.live(1)
	r.hub.set("o/a", 0, Report{})
	r.live(0)
	// A runner that just got a job must survive the same situation.
	r.hub.set("o/a", 1, Report{})
	r.live(1)
	rec, _ := r.store.Runner(r.backend.Live()[0].Name())
	r.hub.with(func() { r.hub.busy[rec.ID] = true })
	r.hub.set("o/a", 0, Report{})
	r.steady(1)
}

func TestIdleRunnerIsReplaced(t *testing.T) {
	timing := fast
	timing.Idle = 30 * time.Millisecond
	r := start(t, newHub(), fake.New(), nil, timing)
	r.hub.jobs["o/a"] = 1
	r.apply(1, "l", "o/a")
	r.live(1)
	first := r.backend.Live()[0]
	r.until("a replacement", func() bool { l := r.backend.Live(); return len(l) == 1 && l[0] != first })
	if r.backend.Peak != 1 {
		t.Error("the replacement overlapped")
	}
}

// On a slow machine a start can take longer than Idle.
func TestASlowStartDoesNotCountAsIdle(t *testing.T) {
	timing := fast
	timing.Idle, timing.Surplus = time.Minute, time.Minute
	r := start(t, newHub(), fake.New(), nil, timing)
	r.hub.jobs["o/a"] = 1
	r.apply(1, "l", "o/a")
	r.live(1)
	first := r.backend.Live()[0]
	move := func(f func(x *run)) {
		r.until("the start is noted", func() bool {
			r.d.mu.Lock()
			defer r.d.mu.Unlock()
			x := r.d.runs[first.Name()]
			if x != nil && x.started {
				f(x)
			}
			return x != nil && x.started
		})
	}
	move(func(x *run) { x.since = x.since.Add(-10 * time.Minute) }) // when it was decided
	r.steady(1)
	if r.backend.Live()[0] != first {
		t.Fatal("a runner that has just started was replaced")
	}
	move(func(x *run) { x.up = x.up.Add(-2 * time.Minute) })
	r.until("a replacement", func() bool { l := r.backend.Live(); return len(l) == 1 && l[0] != first })
}

func TestRemovingRepoLetsItsJobFinish(t *testing.T) {
	r := start(t, newHub(), fake.New(), nil, fast)
	r.hub.jobs["o/a"] = 2
	r.apply(1, "l", "o/a", "o/b")
	r.live(1)
	i := r.backend.Live()[0]
	r.hub.set("o/a", 2, Report{Started: []string{i.Name()}})
	r.apply(1, "l", "o/b")
	r.steady(1)
	r.hub.with(func() {
		if len(r.hub.unregistered) != 0 {
			t.Error("unregistered under a running job")
		}
	})
	i.Finish()
	r.until("unregistered", func() bool { return fmt.Sprint(r.store.Targets()) == "[o/b]" })
	r.steady(0) // its second job does not start here
	r.hub.with(func() {
		if fmt.Sprint(r.hub.unregistered) != "[o/a]" {
			t.Error(r.hub.unregistered)
		}
	})
}

// GitHub answers nothing for a repo that was deleted there. Trying again for ever
// would keep it in the status. After any other failure, it must stay.
func TestARepoThatIsGoneCanBeRemoved(t *testing.T) {
	r := start(t, newHub(), fake.New(), nil, fast)
	r.apply(1, "l", "o/a")
	r.until("the note", func() bool { return len(r.store.Targets()) == 1 })
	_ = r.store.AddRunner("m-old", RunnerRecord{Target: "o/a", ID: 9})
	r.hub.with(func() { r.hub.unregisterErr = errors.New("GitHub is down") })
	r.apply(1, "l")
	r.until("the failure", func() bool { ts, _ := r.d.Status(); return len(ts) == 1 && strings.Contains(ts[0].Problem, "is down") })
	if len(r.store.Targets()) != 1 {
		t.Error("forgotten after an outage")
	}
	r.hub.with(func() { r.hub.unregisterErr = fmt.Errorf("wrapped: %w", &GoneError{"o/a"}) })
	r.until("the end of the repo", func() bool { ts, _ := r.d.Status(); return len(ts) == 0 })
	if len(r.store.Targets())+len(r.store.Runners()) != 0 {
		t.Error("its notes stayed")
	}
}

func TestLabelChangeWaitsForJobs(t *testing.T) {
	r := start(t, newHub(), fake.New(), nil, fast)
	r.hub.jobs["o/a"] = 1
	r.apply(1, "old", "o/a")
	r.live(1)
	i := r.backend.Live()[0]
	r.hub.set("o/a", 1, Report{Started: []string{i.Name()}})
	label := func() (l string) { r.hub.with(func() { l = r.hub.label["o/a"] }); return }
	r.apply(1, "new", "o/a")
	r.steady(1)
	if label() != "old" {
		t.Fatal("replaced under a running job")
	}
	r.hub.with(func() { r.hub.jobs["o/a"] = 0 })
	i.Finish()
	r.until("the new label", func() bool { return label() == "new" })
}

func TestLimitChangeKeepsRunningJobs(t *testing.T) {
	r := start(t, newHub(), fake.New(), nil, fast)
	r.hub.jobs["o/a"] = 5
	r.apply(3, "l", "o/a")
	r.live(3)
	r.apply(1, "l", "o/a")
	r.steady(3)
	r.apply(4, "l", "o/a")
	r.live(4)
	r.hub.with(func() {
		if r.hub.opens != 1 {
			t.Error("a new limit reconnected the listener")
		}
	})
}

func TestPauseStartsNothingAndKeepsRunningJobs(t *testing.T) {
	r := start(t, newHub(), fake.New(), nil, fast)
	r.hub.jobs["o/a"] = 1
	r.apply(3, "l", "o/a")
	r.live(1)
	r.d.Pause(true)
	r.hub.set("o/a", 3, Report{})
	r.steady(1)
	r.apply(4, "l", "o/a") // new settings do not end the pause
	r.steady(1)
	r.d.Pause(false)
	r.live(3)
}

func TestRestartKeepsRunningJobs(t *testing.T) {
	h, b := newHub(), fake.New()
	h.jobs["o/a"] = 2
	file, err := OpenStore(filepath.Join(t.TempDir(), "s"))
	if err != nil {
		t.Fatal(err)
	}
	r := start(t, h, b, file, fast)
	r.apply(1, "l", "o/a")
	r.live(1)
	i := b.Live()[0]
	r.until("it is recorded", func() bool { return len(r.store.Runners()) == 1 })
	r.stop()
	if len(b.Live()) != 1 || len(h.runners) != 1 {
		t.Fatal("stopping the service ended a job")
	}
	store, err := OpenStore(r.store.path)
	if err != nil {
		t.Fatal(err)
	}
	r2 := start(t, h, b, store, fast)
	r2.apply(1, "l", "o/a")
	r2.steady(1) // it still holds the only slot
	if b.Live()[0] != i {
		t.Fatal("not the same runner")
	}
	h.set("o/a", 1, Report{Completed: []string{i.Name()}, Results: map[string]runner.Job{i.Name(): {Result: "succeeded"}}})
	if b.Job(i.Name()).Result != "succeeded" {
		t.Error("the backend was not told the result")
	}
	i.Finish()
	r2.until("the second job's runner", func() bool { l := b.Live(); return len(l) == 1 && l[0] != i })
}

func TestCrashLeftoversAreRemoved(t *testing.T) {
	h := newHub()
	h.runners[77], h.nextID = "m-old", 77
	store, _ := OpenStore(filepath.Join(t.TempDir(), "s"))
	_ = store.AddRunner("m-old", RunnerRecord{Target: "o/a", ID: 77})
	_ = store.AddTarget("o/gone")
	b := fake.New()
	_, _ = b.Start(context.Background(), runner.Spec{Name: "m-stray"})
	r := start(t, h, b, store, fast)
	r.apply(1, "l", "o/a")
	r.until("all leftovers are gone", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return len(h.runners) == 0 && fmt.Sprint(h.unregistered) == "[o/gone]" && len(b.Live()) == 0
	})
}

func TestFailedStartsBackOffAndRecover(t *testing.T) {
	r := start(t, newHub(), fake.New(), nil, fast)
	r.backend.FailStarts(fake.ErrStart)
	r.hub.jobs["o/a"] = 1
	r.apply(1, "l", "o/a")
	r.until("the problem shows", func() bool {
		ts, _ := r.d.Status()
		return len(ts) == 1 && strings.Contains(ts[0].Problem, "fake start failure")
	})
	r.backend.FailStarts(nil)
	r.live(1)
	r.until("the problem is gone", func() bool { ts, _ := r.d.Status(); return ts[0].Problem == "" })
	r.hub.with(func() {
		if len(r.hub.runners) != 1 {
			t.Errorf("failed starts left registrations: %v", r.hub.runners)
		}
	})
}

func TestListenerReconnects(t *testing.T) {
	r := start(t, newHub(), fake.New(), nil, fast)
	r.hub.listenErr = errors.New("connection lost")
	r.hub.jobs["o/a"] = 1
	r.apply(1, "l", "o/a")
	r.until("an error in the status", func() bool { ts, _ := r.d.Status(); return ts[0].Problem == "connection lost" })
	r.hub.with(func() { r.hub.listenErr = nil })
	r.live(1)
}

func TestPublicRepoGetsNoRunners(t *testing.T) {
	r := start(t, newHub(), fake.New(), nil, fast)
	r.hub.public["o/a"] = true
	r.hub.jobs["o/a"] = 1
	r.apply(1, "l", "o/a", "o/b")
	r.until("refused", func() bool { ts, _ := r.d.Status(); return strings.Contains(ts[0].Problem, "public") })
	r.steady(0)
	// A repo that becomes public later is dropped and unregistered.
	r.until("o/b is registered", func() bool { return len(r.store.Targets()) == 1 })
	r.hub.with(func() { r.hub.public["o/b"] = true })
	r.until("unregistered", func() bool {
		r.hub.mu.Lock()
		defer r.hub.mu.Unlock()
		return slices.Contains(r.hub.unregistered, "o/b")
	})
	r.hub.set("o/b", 1, Report{})
	r.steady(0)
}

// A runner that waits when its repo becomes public could still get a stranger's
// job, so it goes at once. One that has just got a job finishes it.
func TestIdleRunnersGoWhenTheirRepoBecomesPublic(t *testing.T) {
	two := func(t *testing.T, timing Timing) *rig {
		r := start(t, newHub(), fake.New(), nil, timing)
		r.hub.jobs["o/a"] = 2
		r.apply(3, "l", "o/a")
		r.live(2)
		return r
	}
	// GitHub has not reported this job yet: only it knows that the runner is not idle.
	busy := func(r *rig) *fake.Instance {
		i := r.backend.Live()[0]
		r.hub.with(func() {
			for id, name := range r.hub.runners {
				r.hub.busy[id] = name == i.Name()
			}
			r.hub.public["o/a"] = true
		})
		return i
	}
	finish := func(r *rig, i *fake.Instance) {
		r.Helper()
		r.steady(1)
		if r.backend.Live()[0] != i {
			r.Fatal("the running job was ended")
		}
		r.hub.with(func() {
			if len(r.hub.unregistered) > 0 {
				r.Error("unregistered while a job runs")
			}
		})
		i.Finish()
		r.until("unregistered", func() bool { return len(r.store.Targets()) == 0 })
	}
	t.Run("at the recheck", func(t *testing.T) {
		r := two(t, fast)
		finish(r, busy(r))
	})
	t.Run("when another job comes", func(t *testing.T) {
		timing := fast
		timing.Recheck = time.Hour
		r := two(t, timing)
		i := busy(r)
		r.hub.set("o/a", 3, Report{})
		finish(r, i)
	})
	t.Run("while the service was stopped", func(t *testing.T) {
		r := two(t, fast)
		r.stop()
		i := busy(r)
		again := start(t, r.hub, r.backend, r.store, fast)
		again.apply(3, "l", "o/a")
		finish(again, i)
	})
	t.Run("private again", func(t *testing.T) {
		r := two(t, fast)
		finish(r, busy(r))
		r.hub.with(func() { delete(r.hub.public, "o/a"); r.hub.jobs["o/a"] = 1 })
		r.steady(1)
	})
}

// A person's word lets one public repo in, and no other. Taken back, it counts at once.
func TestAnAllowedPublicRepoGetsJobs(t *testing.T) {
	timing := fast
	timing.RetryMin, timing.RetryMax = time.Hour, time.Hour // only the word brings it back
	r := start(t, newHub(), fake.New(), nil, timing)
	r.hub.public["o/a"], r.hub.public["o/b"] = true, true
	r.hub.repoID = map[string]int64{"o/a": 7, "o/b": 8}
	r.hub.jobs["o/a"], r.hub.jobs["o/b"] = 1, 1
	plan := func(public map[string]int64) {
		p := r.plan(4, "l", "o/a", "o/b")
		p.Public = public
		r.d.Apply(p)
	}
	status := func(i int) TargetStatus { ts, _ := r.d.Status(); return ts[i] }
	plan(nil)
	r.until("both refused", func() bool { return status(0).Problem != "" && status(1).Problem != "" })
	r.steady(0)
	plan(map[string]int64{"o/a": 7, "o/b": 9}) // what is named o/b now is another repo
	r.live(1)
	r.steady(1) // the rechecks change nothing
	if a, b := status(0), status(1); !a.Public || a.Problem != "" || !strings.Contains(b.Problem, "repo add o/b --public") {
		t.Errorf("%+v %+v", a, b)
	}
	if got := r.d.Lapsed(); got != nil {
		t.Errorf("%v count as private", got)
	}
	plan(nil)
	r.live(0)
}

// What was allowed ends when the repo is private: nobody thinks of it months later.
func TestAPrivateRepoNeedsNoWord(t *testing.T) {
	r := start(t, newHub(), fake.New(), nil, fast)
	r.hub.public["o/a"] = true
	r.hub.repoID = map[string]int64{"o/a": 7}
	p := r.plan(1, "l", "o/a")
	p.Public = map[string]int64{"o/a": 7}
	r.d.Apply(p)
	r.until("listening", func() bool { ts, _ := r.d.Status(); return ts[0].State == "listening" })
	if got := r.d.Lapsed(); got != nil {
		t.Errorf("%v", got)
	}
	r.hub.with(func() { delete(r.hub.public, "o/a") })
	r.until("noticed", func() bool { return r.d.Lapsed()["o/a"] == 7 })
}

// An organization lets every public repo in or none, so there is no word for it.
func TestNobodyCanAllowAnOrganization(t *testing.T) {
	group := &githubapi.PublicError{Target: "o", Group: true}
	r := start(t, newHub(), fake.New(), nil, fast)
	r.hub.allowedErr = group
	r.hub.jobs["o"] = 1
	p := r.plan(1, "l", "o")
	p.Public = map[string]int64{"o": 7}
	r.d.Apply(p)
	r.until("refused", func() bool { ts, _ := r.d.Status(); return ts[0].Problem == group.Error() })
	r.steady(0)
}

// Strangers could else fill every place for a day. The limit is that of the job: it
// stays when the word is taken back, the repo is removed, or the service restarts.
func TestJobsOfPublicReposEndSooner(t *testing.T) {
	for name, then := range map[string]func(r *rig, p Plan) *rig{
		"allowed":    func(r *rig, _ Plan) *rig { return r },
		"taken back": func(r *rig, p Plan) *rig { p.Public = nil; r.d.Apply(p); return r },
		"removed":    func(r *rig, p Plan) *rig { p.Public, p.Targets = nil, p.Targets[1:]; r.d.Apply(p); return r },
		"restarted": func(r *rig, p Plan) *rig {
			r.stop()
			again := start(r.T, r.hub, r.backend, r.store, r.d.timing)
			again.d.Apply(p)
			return again
		},
	} {
		t.Run(name, func(t *testing.T) {
			timing := fast
			timing.Public = 400 * time.Millisecond
			r := start(t, newHub(), fake.New(), nil, timing)
			r.hub.public["o/a"] = true
			r.hub.repoID = map[string]int64{"o/a": 7}
			p := r.plan(2, "l", "o/a", "o/b")
			p.Public = map[string]int64{"o/a": 7}
			r.d.Apply(p)
			r.hub.set("o/b", 1, Report{})
			r.live(1)
			private := r.backend.Live()[0]
			r.hub.set("o/a", 1, Report{})
			r.live(2)
			began := time.Now()
			live := r.backend.Live()
			i := live[slices.IndexFunc(live, func(i *fake.Instance) bool { return i.Spec.Target == "o/a" })]
			r.job(i, 1)
			r.job(private, 1)
			r = then(r, p)
			r.until("the public one is ended", func() bool { return !slices.Contains(r.backend.Live(), i) })
			if took := time.Since(began); took > 5*time.Second {
				t.Errorf("after %s", took)
			}
			if name == "restarted" { // this backend does not remember the job
				return
			}
			if es := r.d.Endings(); len(es) == 0 || !strings.Contains(es[len(es)-1].Reason.Why, "the limit for public repos") {
				t.Errorf("%+v", es)
			}
			if !slices.Contains(r.backend.Live(), private) {
				t.Error("the private repo's job was ended")
			}
		})
	}
}

// Public repos together leave a place to the others, if there are others.
func TestPublicReposLeaveAPlace(t *testing.T) {
	begin := func(limit int, public map[string]int64, targets ...string) *rig {
		r := start(t, newHub(), fake.New(), nil, fast)
		r.hub.repoID = map[string]int64{"o/a": 7, "o/c": 9}
		r.hub.public["o/a"], r.hub.public["o/c"] = true, true
		r.hub.assigns = true
		r.hub.queued["o/a"], r.hub.queued["o/c"] = 20, 20
		p := r.plan(limit, "l", targets...)
		p.Public = public
		r.d.Apply(p)
		return r
	}
	both := map[string]int64{"o/a": 7, "o/c": 9}
	r := begin(3, both, "o/a", "o/c", "o/b")
	r.live(2)
	for range 100 {
		if n := len(r.backend.Live()); n > 2 {
			t.Fatalf("%d places are taken by strangers", n)
		}
		time.Sleep(2 * time.Millisecond)
	}
	var news chan struct{}
	r.hub.with(func() { r.hub.queued["o/b"] = 1; news = r.hub.news["o/b"] })
	news <- struct{}{}
	r.until("the private job starts beside them", func() bool {
		return slices.ContainsFunc(r.backend.Live(), func(i *fake.Instance) bool { return i.Spec.Target == "o/b" && !i.Spec.Public })
	})
	for _, i := range r.backend.Live() {
		if i.Spec.Public != (i.Spec.Target != "o/b") {
			t.Errorf("%s: public %v", i.Spec.Target, i.Spec.Public)
		}
	}
	begin(2, both, "o/a", "o/c").live(2) // nobody to leave it to
	begin(1, both, "o/a", "o/b").live(1) // no place to leave
}

func TestPublicReposLeaveRoomAmongSizes(t *testing.T) {
	d := &Dispatcher{plan: Plan{Limit: 7, CPUs: 14, MemoryMB: 28000, Public: map[string]int64{"o/a": 7},
		Pools:   map[string]Pool{"": {CPUs: 2, MemoryMB: 3000}, "large": {CPUs: 1, MemoryMB: 8000}, "wide": {CPUs: 4, MemoryMB: 1000}, "huge": {CPUs: 14, MemoryMB: 28000}},
		Targets: []config.Target{{Owner: "o", Repo: "a"}, {Owner: "o", Repo: "b"}}}}
	a := &target{Target: config.Target{Owner: "o", Repo: "a"}}
	l := load{}
	for _, pool := range []string{"large", "wide"} { // a fourth leaves too little memory, or too few CPUs
		l = load{}
		for i, want := range []bool{false, false, false, true} {
			if got := d.barred(l, &target{Target: a.In(pool)}); got != want {
				t.Errorf("%s job %d: %v", pool, i+1, got)
			}
			l.addFor(pool, d.plan.size(pool), true)
		}
	}
	if d.barred(load{}, &target{Target: a.In("huge")}) {
		t.Error("a job as large as the machine would wait for ever")
	}
	if d.barred(l, &target{Target: config.Target{Owner: "o", Repo: "b"}}) {
		t.Error("the private repo has to leave room")
	}
}

// Without a clear answer, nothing new starts and nothing is ended.
func TestAnUnclearAnswerEndsNothing(t *testing.T) {
	r := start(t, newHub(), fake.New(), nil, fast)
	unclear := func(err error) { r.hub.with(func() { r.hub.allowedErr = err }) }
	unclear(errors.New("GitHub did not say"))
	r.hub.jobs["o/a"] = 1
	r.apply(2, "l", "o/a")
	r.until("the problem in the status", func() bool { ts, _ := r.d.Status(); return ts[0].Problem == "GitHub did not say" })
	r.steady(0)
	unclear(nil)
	r.live(1)
	idle := r.backend.Live()[0]
	unclear(errors.New("GitHub did not say")) // the recheck hears it every 5 ms
	r.hub.set("o/a", 2, Report{})
	r.until("the problem of the second runner", func() bool { ts, _ := r.d.Status(); return strings.Contains(ts[0].Problem, "GitHub did not say") })
	r.steady(1)
	r.hub.with(func() {
		if len(r.hub.unregistered) > 0 {
			r.Error("a healthy repo was unregistered")
		}
	})
	if r.backend.Live()[0] != idle || len(r.store.Targets()) != 1 {
		r.Error("the runner or the registration is gone")
	}
	unclear(nil)
	r.live(2)
}

func (s *hubSource) listenAssigned(ctx context.Context, offer func() Offer, report func(Report)) error {
	news := make(chan struct{}, 1)
	s.with(func() { s.news[s.name] = news })
	report(Report{Wanted: 0})
	for {
		o := offer()
		n, total := 0, 0
		s.with(func() {
			for s.queued[s.name] > 0 && s.jobs[s.name] < o.Jobs {
				s.queued[s.name]--
				s.jobs[s.name]++
			}
			n = s.jobs[s.name]
			for _, j := range s.jobs {
				total += j
			}
			s.over = max(s.over, total)
		})
		report(Report{Wanted: n})
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-o.Changed:
		case <-news:
		}
	}
}

// ends finishes one runner's job, as GitHub and the VM would report it.
func (r *rig) ends(i *fake.Instance) {
	var report chan struct{}
	r.hub.with(func() { r.hub.jobs[i.Spec.Target]--; report = r.hub.news[i.Spec.Target] })
	report <- struct{}{}
	i.Finish()
	r.until("the runner is gone", func() bool { return !slices.Contains(r.backend.Live(), i) })
}

// begins reports that a runner got its job.
func (r *rig) begins(i *fake.Instance) {
	r.d.mu.Lock()
	t := r.d.targets[i.Spec.Target]
	r.d.mu.Unlock()
	r.d.report(t, Report{Wanted: -1, Started: []string{i.Name()}})
}

// Only a cache needs the news of a job's start at once. Without caches, polls
// stay as long as GitHub likes.
func TestShortPollsAreOnlyForCaches(t *testing.T) {
	r := start(t, newHub(), fake.New(), nil, fast)
	r.apply(1, "a", "o/a")
	r.hub.set("o/a", 1, Report{})
	r.live(1)
	r.d.mu.Lock()
	target := r.d.targets["o/a"]
	r.d.mu.Unlock()
	if r.d.offerTo(target).Expecting {
		t.Error("polls are short without caches")
	}
	r.d.mu.Lock()
	r.d.plan.Prompt = true
	r.d.mu.Unlock()
	if !r.d.offerTo(target).Expecting {
		t.Error("polls are long although a cache waits")
	}
	r.begins(r.backend.Live()[0])
	if r.d.offerTo(target).Expecting {
		t.Error("polls stay short after the news")
	}
}

// A busy disk can delay a runner's start for minutes. The news of its job is
// still to come then.
func TestPollsAreShortAfterASlowStart(t *testing.T) {
	timing := fast
	timing.Connect = time.Minute
	r := start(t, newHub(), fake.New(), nil, timing)
	r.apply(1, "a", "o/a")
	r.hub.set("o/a", 1, Report{})
	r.live(1)
	r.until("the start is noted", func() bool {
		r.d.mu.Lock()
		defer r.d.mu.Unlock()
		for _, x := range r.d.runs {
			if x.started {
				x.since = x.since.Add(-4 * time.Minute) // when it was decided
				return true
			}
		}
		return false
	})
	r.d.mu.Lock()
	r.d.plan.Prompt = true
	target := r.d.targets["o/a"]
	r.d.mu.Unlock()
	if !r.d.offerTo(target).Expecting {
		t.Error("polls are long although the runner has just started")
	}
	r.d.mu.Lock()
	for _, x := range r.d.runs {
		x.up = x.up.Add(-2 * time.Minute)
	}
	r.d.mu.Unlock()
	if r.d.offerTo(target).Expecting {
		t.Error("polls stay short for a runner that gets no job")
	}
}

// A job can begin long after its runner's start. What the runner says then only
// makes the service ask GitHub, and only once.
func TestARunnersClaimOnlyCausesOnePoll(t *testing.T) {
	timing := fast
	timing.Connect = time.Minute
	r := start(t, newHub(), fake.New(), nil, timing)
	r.apply(1, "a", "o/a")
	r.hub.set("o/a", 1, Report{})
	r.live(1)
	i := r.backend.Live()[0]
	var target *target
	r.until("the start is noted", func() bool {
		r.d.mu.Lock()
		defer r.d.mu.Unlock()
		x := r.d.runs[i.Name()]
		if x == nil || !x.started {
			return false
		}
		x.since, x.up = x.since.Add(-3*time.Minute), x.up.Add(-3*time.Minute)
		r.d.plan.Prompt, target = true, r.d.targets["o/a"]
		return true
	})
	before := r.d.offerTo(target)
	if before.Expecting {
		t.Fatal("the test proves nothing")
	}
	go i.Ask()
	select {
	case <-before.Changed:
	case <-time.After(20 * time.Second):
		t.Fatal("the open poll was not cut")
	}
	after := r.d.offerTo(target)
	if !after.Expecting || after.Jobs != before.Jobs {
		t.Errorf("before %+v, after %+v", before, after)
	}
	r.d.mu.Lock()
	if r.d.runs[i.Name()].busy {
		t.Error("the claim counts as GitHub's word")
	}
	r.d.mu.Unlock()
	again := make(chan struct{})
	go func() { i.Ask(); close(again) }()
	select {
	case <-again:
		t.Error("a second claim was heard")
	case <-time.After(50 * time.Millisecond):
	}
}

// The machine must never hold more jobs than it can run: the rest stay in
// GitHub's queue, where they are safe. Two repos with a queue must alternate.
func TestOnlyFreeSlotsAreOffered(t *testing.T) {
	r := start(t, newHub(), fake.New(), nil, fast)
	r.hub.assigns = true
	r.hub.queued["o/a"], r.hub.queued["o/b"] = 4, 3
	r.apply(1, "l", "o/a", "o/b", "o/idle")
	var got []string
	for range 7 {
		r.live(1)
		i := r.backend.Live()[0]
		got = append(got, i.Spec.Target)
		r.begins(i)
		time.Sleep(5 * time.Millisecond)
		r.d.mu.Lock()
		for name, tg := range r.d.targets {
			if tg.offer != 0 {
				t.Errorf("%s is offered %d while the machine is full", name, tg.offer)
			}
		}
		r.d.mu.Unlock()
		r.ends(i)
	}
	r.steady(0)
	var over int
	r.hub.with(func() { over = r.hub.over })
	if over != 1 || r.backend.Peak != 1 {
		t.Errorf("%d jobs assigned and %d runners at once; the limit is 1", over, r.backend.Peak)
	}
	for n := range 5 {
		if got[n] == got[n+1] {
			t.Errorf("the repos did not alternate: %v", got)
			break
		}
	}
}

// When runners never connect, GitHub cancels their jobs. The other repo must
// still get its turn.
func TestDeadRunnersDoNotStarveOthers(t *testing.T) {
	timing := fast
	timing.Connect, timing.Idle = 10*time.Millisecond, 50*time.Millisecond
	r := start(t, newHub(), fake.New(), nil, timing)
	r.hub.assigns = true
	r.hub.queued["o/a"], r.hub.queued["o/b"] = 50, 1
	r.apply(1, "l", "o/a", "o/b")
	r.until("a runner for o/b", func() bool {
		for _, i := range r.backend.Live() {
			if i.Spec.Target == "o/b" {
				return true
			}
			time.Sleep(20 * time.Millisecond)
			var news chan struct{}
			r.hub.with(func() { r.hub.jobs[i.Spec.Target], news = 0, r.hub.news[i.Spec.Target] })
			select {
			case news <- struct{}{}:
			default:
			}
		}
		return false
	})
}

// A repo with a long queue gets every slot that the others leave unused.
func TestUnusedSlotsAreNotReserved(t *testing.T) {
	r := start(t, newHub(), fake.New(), nil, fast)
	r.hub.assigns = true
	r.hub.queued["o/b"] = 20
	r.apply(8, "l", "o/a", "o/b", "o/c")
	r.live(8)
	r.hub.with(func() {
		if r.hub.over != 8 {
			t.Errorf("%d jobs assigned", r.hub.over)
		}
	})
}

func TestSingleRepoIsOfferedTheLimit(t *testing.T) {
	r := start(t, newHub(), fake.New(), nil, fast)
	r.hub.assigns = true
	r.hub.queued["o/a"] = 5
	r.apply(2, "l", "o/a")
	r.steady(2)
	r.d.mu.Lock()
	defer r.d.mu.Unlock()
	if o := r.d.targets["o/a"].offer; o != 2 {
		t.Errorf("offered %d", o)
	}
}

// job gives a job to a target's only runner, as the hub and GitHub see it.
func (r *rig) job(i *fake.Instance, wanted int) {
	r.until("it is recorded", func() bool { _, ok := r.store.Runner(i.Name()); return ok })
	rec, _ := r.store.Runner(i.Name())
	r.hub.with(func() { r.hub.busy[rec.ID] = true })
	r.hub.set(i.Spec.Target, wanted, Report{Started: []string{i.Name()}})
}

// A finished runner that is still being cleaned up holds its slot, but must not
// hide the target's next job from the other free slots, nor widen its offer.
func TestCleanupDoesNotHideTheNextJob(t *testing.T) {
	r := start(t, newHub(), fake.New(), nil, fast)
	r.hub.jobs["o/a"] = 1
	r.apply(2, "l", "o/a", "o/b")
	r.live(1)
	first := r.backend.Live()[0]
	r.job(first, 1)
	r.hub.set("o/a", 0, Report{Completed: []string{first.Name()}}) // its VM still runs
	r.until("a free slot is offered", func() bool {
		r.d.mu.Lock()
		defer r.d.mu.Unlock()
		a, b := r.d.targets["o/a"].offer, r.d.targets["o/b"].offer
		if a+b > 1 {
			t.Fatalf("one slot is free, but %d and %d jobs are offered", a, b)
		}
		return a == 1
	})
	r.hub.set("o/a", 1, Report{})
	r.live(2)
}

// While a connection is being restored, the number of jobs is unknown. A runner
// that waits for its job must not be taken for one that nobody needs.
func TestReconnectingKeepsWaitingRunners(t *testing.T) {
	r := start(t, newHub(), fake.New(), nil, fast)
	r.hub.jobs["o/a"] = 1
	r.apply(1, "one", "o/a")
	r.live(1)
	i := r.backend.Live()[0]
	r.hub.with(func() { r.hub.listenErr, r.hub.label["o/a"] = errors.New("connection lost"), "two" })
	r.apply(1, "two", "o/a") // reconnects
	r.until("the connection is lost", func() bool { ts, _ := r.d.Status(); return ts[0].Problem == "connection lost" })
	time.Sleep(50 * time.Millisecond)
	if l := r.backend.Live(); len(l) != 1 || l[0] != i {
		t.Error("the waiting runner was removed")
	}
}

func TestRemovedWhileStoppedDropsIdleRunner(t *testing.T) {
	h, b := newHub(), fake.New()
	h.jobs["o/a"] = 1
	r := start(t, h, b, nil, fast)
	r.apply(1, "l", "o/a")
	r.live(1)
	r.until("it is recorded", func() bool { return len(r.store.Runners()) == 1 })
	r.stop()
	r2 := start(t, h, b, r.store, fast)
	r2.apply(1, "l", "o/b")
	r2.until("o/a is gone", func() bool { return fmt.Sprint(r2.store.Targets()) == "[o/b]" })
	r2.steady(0)
}

// Its runner may still have a job if only the credential lost the repo, so it is
// left alone. But waiting for it is not a failure.
func TestARepoThatIsGoneWaitsForItsLastRunner(t *testing.T) {
	h, b := newHub(), fake.New()
	h.jobs["o/a"] = 1
	r := start(t, h, b, nil, fast)
	r.apply(1, "l", "o/a")
	r.live(1)
	r.until("it is recorded", func() bool { return len(r.store.Runners()) == 1 })
	r.stop()
	h.unregisterErr = &GoneError{"o/a"}
	h.openErr = map[string]error{"o/a": h.unregisterErr}
	r2 := start(t, h, b, r.store, fast)
	r2.apply(1, "l")
	r2.steady(1)
	if ts, _ := r2.d.Status(); len(ts) != 1 || ts[0].Problem != "" {
		t.Errorf("%+v", ts)
	}
	b.Live()[0].Finish()
	r2.until("o/a is gone", func() bool { ts, _ := r2.d.Status(); return len(ts)+len(r2.store.Targets()) == 0 })
}

func TestStartProblemEndsWithItsJob(t *testing.T) {
	r := start(t, newHub(), fake.New(), nil, fast)
	r.backend.FailStarts(fake.ErrStart)
	r.hub.jobs["o/a"] = 1
	r.apply(1, "l", "o/a")
	r.until("the problem shows", func() bool { ts, _ := r.d.Status(); return ts[0].Problem != "" })
	r.until("the problem is gone", func() bool {
		r.hub.set("o/a", 0, Report{}) // cancelled
		time.Sleep(2 * time.Millisecond)
		ts, _ := r.d.Status()
		return ts[0].Problem == "" && ts[0].State == "listening"
	})
}

// The same while another job of the repo runs on, which can take hours.
func TestStartProblemEndsWithItsJobNextToABusyRunner(t *testing.T) {
	timing := fast
	timing.RetryMin, timing.RetryMax = time.Hour, time.Hour
	r := start(t, newHub(), fake.New(), nil, timing)
	r.hub.jobs["o/a"] = 1
	r.apply(2, "l", "o/a")
	r.live(1)
	started := Report{Started: []string{r.backend.Live()[0].Name()}}
	r.until("the runner is up", func() bool { _, rs := r.d.Status(); return len(rs) == 1 && rs[0].State != "starting" })
	problem := func() string { ts, _ := r.d.Status(); return ts[0].Problem }

	r.backend.FailStarts(fake.ErrStart)
	r.hub.set("o/a", 2, started)
	r.until("the problem shows", func() bool { _, rs := r.d.Status(); return problem() != "" && len(rs) == 1 })
	r.hub.set("o/a", 2, started)
	if problem() == "" {
		t.Error("the problem is hidden while a job lacks a runner")
	}
	// The next try is under way, and nobody knows yet whether it works.
	r.d.mu.Lock()
	r.d.runs["m-try"] = &run{name: "m-try", target: "o/a", since: time.Now()}
	r.d.mu.Unlock()
	r.hub.set("o/a", 2, started)
	if problem() == "" {
		t.Error("the problem is hidden by a runner that is not up")
	}
	r.d.mu.Lock()
	delete(r.d.runs, "m-try")
	r.d.mu.Unlock()

	r.hub.set("o/a", 1, started) // cancelled
	if p := problem(); p != "" {
		t.Errorf("status still says %q", p)
	}
}

// A start can fail after its job was cancelled. GitHub then has no more news.
func TestStartProblemWithoutAJobEndsByItself(t *testing.T) {
	r := start(t, newHub(), fake.New(), nil, fast)
	r.hub.jobs["o/a"] = 1
	r.apply(2, "l", "o/a")
	r.live(1)
	r.until("the runner is up", func() bool { _, rs := r.d.Status(); return len(rs) == 1 && rs[0].State != "starting" })
	r.d.mu.Lock()
	x := r.d.targets["o/a"]
	r.d.mu.Unlock()
	wait := r.d.fail(x, fake.ErrStart) // as run does
	r.d.mu.Lock()
	x.notBefore = time.Now().Add(wait)
	r.d.mu.Unlock()
	r.d.again(wait + time.Millisecond)
	r.until("the problem is gone", func() bool { ts, _ := r.d.Status(); return ts[0].Problem == "" && ts[0].State == "listening" })
}

// A count that began before a job ended still includes it.
func TestOldCountStartsNoExtraRunner(t *testing.T) {
	timing := fast
	timing.Settle = time.Hour
	r := start(t, newHub(), fake.New(), nil, timing)
	r.hub.jobs["o/a"] = 1
	r.apply(1, "l", "o/a")
	r.live(1)
	began := time.Now()
	r.backend.Live()[0].Finish()
	r.live(0)
	r.until("the slot is free", func() bool { _, rs := r.d.Status(); return len(rs) == 0 })
	r.hub.set("o/a", 1, Report{Counted: began})
	r.steady(0)
	r.hub.set("o/a", 1, Report{Counted: time.Now()})
	r.live(1)
}

func TestTargetCannotEndJobsOfAnother(t *testing.T) {
	h, b := newHub(), fake.New()
	h.jobs["o/a"] = 1
	r := start(t, h, b, nil, fast)
	r.apply(2, "l", "o/a", "o/b")
	r.live(1)
	name := b.Live()[0].Name()
	r.until("both listen", func() (ok bool) { h.with(func() { ok = h.listeners["o/b"] != nil }); return ok })
	h.set("o/b", 0, Report{Completed: []string{name, "gone"}, Results: map[string]runner.Job{name: {Result: "forged"}, "gone": {Result: "late"}}})
	r.until("the report", func() bool { return b.Job("gone").Result == "late" })
	if got := b.Job(name); got.Result != "" {
		t.Errorf("the backend was told %+v", got)
	}
	r.steady(1)
}

type listingHub struct{ *hub }

func (h listingHub) Open(ctx context.Context, t config.Target, o Options, replace bool) (Source, error) {
	src, err := h.hub.Open(ctx, t, o, replace)
	if err != nil {
		return nil, err
	}
	return listingSource{src.(*hubSource)}, nil
}

type listingSource struct{ *hubSource }

func (s listingSource) Runners(context.Context) (map[string]int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]int64{}
	for id, name := range s.runners {
		out[name] = id
	}
	return out, nil
}

// A power cut can come between signing a runner up and noting it, and GitHub may
// need a while to see that its job is lost.
func TestUnnotedRunnersAreRemovedOnceGitHubLetsThem(t *testing.T) {
	h := newHub()
	h.runners[900], h.runners[901] = "m-lost", "m-busy"
	h.busy[901] = true
	b := fake.New()
	ctx, cancel := context.WithCancel(context.Background())
	d, err := New(ctx, b, inMemory(), fast, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); d.Wait() }()
	h.set("o/a", 1, Report{})
	d.Apply(Plan{Provider: listingHub{h}, Options: Options{Name: "m", Label: "l"}, Limit: 1, Targets: []config.Target{{Owner: "o", Repo: "a"}}})
	wait := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
			good := false
			h.with(func() { good = ok() })
			if good {
				return
			}
			if time.Now().After(end) {
				t.Fatal(what)
			}
		}
	}
	wait("the lost runner stays", func() bool { return h.runners[900] == "" && h.runners[901] != "" })
	h.with(func() { delete(h.busy, 901) })
	wait("the busy one stays", func() bool { return h.runners[901] == "" })
	time.Sleep(30 * time.Millisecond) // several more sweeps
	h.with(func() {
		if len(h.runners) != 1 || len(b.Live()) != 1 {
			t.Errorf("the runner in use was removed: %v", h.runners)
		}
	})
}

// next waits for the one runner that should be there.
func (r *rig) next() (i *fake.Instance) {
	r.Helper()
	r.until("a runner", func() bool {
		l := r.backend.Live()
		if len(l) == 1 {
			i = l[0]
		}
		return i != nil
	})
	return i
}

func (r *rig) gone(i *fake.Instance) {
	r.Helper()
	r.until("the end of "+i.Name(), func() bool { return !slices.Contains(r.backend.Live(), i) })
}

// Without a wait, a machine whose runner is too old for GitHub would start a VM
// after the other for a job that none of them gets, and look healthy.
func TestARunnerThatGitHubRefusesIsNamedAndNotRepeatedAtOnce(t *testing.T) {
	timing := fast
	timing.Settle, timing.RetryMax = time.Millisecond, 300*time.Millisecond
	r := start(t, newHub(), fake.New(), nil, timing)
	r.hub.jobs["o/a"], r.hub.jobs["o/b"] = 1, 0
	r.apply(1, "l", "o/a", "o/b")
	problem := func() string { ts, _ := r.d.Status(); return ts[0].Problem }
	for range 9 { // until the wait is as long as it gets
		i := r.next()
		i.Fail(fmt.Errorf("%w: build an image", runner.ErrRefused))
		r.gone(i)
	}
	started := time.Now()
	if !strings.Contains(problem(), "build an image") {
		t.Errorf("status says %q", problem())
	}
	// Another repo does not wait.
	r.hub.set("o/b", 1, Report{})
	b := r.next()
	if b.Spec.Target != "o/b" || time.Since(started) > 200*time.Millisecond {
		t.Errorf("%s got the slot after %v", b.Spec.Target, time.Since(started))
	}
	r.hub.set("o/b", 0, Report{Completed: []string{b.Name()}})
	b.Finish()
	// The next try starts by itself. While it is not known to work, the problem stays.
	r.gone(b)
	again := r.next()
	if took := time.Since(started); took < 200*time.Millisecond {
		t.Errorf("tried again after %v", took)
	}
	r.hub.set("o/a", 1, Report{})
	if problem() == "" {
		t.Error("the problem went before GitHub accepted a runner")
	}
	r.hub.set("o/a", 1, Report{Started: []string{again.Name()}})
	if problem() != "" {
		t.Errorf("a runner works, but status says %q", problem())
	}
}

// A job can forge the refusal. That must not keep its repo waiting, whether
// GitHub's word that it had a job comes before the claim or after it.
func TestAJobCannotPretendThatItsRunnerWasRefused(t *testing.T) {
	for _, late := range []bool{false, true} {
		timing := fast
		timing.Settle, timing.RetryMax = time.Hour, time.Hour
		r := start(t, newHub(), fake.New(), nil, timing)
		r.hub.jobs["o/a"] = 2
		r.apply(1, "l", "o/a")
		i := r.next()
		if !late {
			r.hub.set("o/a", 2, Report{Started: []string{i.Name()}})
		}
		i.Fail(runner.ErrRefused)
		r.gone(i)
		if late {
			r.hub.set("o/a", 2, Report{Started: []string{i.Name()}})
		}
		r.hub.set("o/a", 1, Report{Completed: []string{i.Name()}})
		r.live(1)
		if ts, _ := r.d.Status(); ts[0].Problem != "" {
			t.Errorf("late %v: status says %q", late, ts[0].Problem)
		}
	}
}

// Polling does not see a job that starts and ends between two polls. So there a
// claimed refusal proves nothing: it must neither delay jobs nor blame the image.
func TestAClaimThatCannotBeCheckedDelaysNothing(t *testing.T) {
	timing := fast
	timing.Settle, timing.RetryMax = 20*time.Millisecond, time.Hour
	h := newHub()
	h.silent = true
	r := start(t, h, fake.New(), nil, timing)
	r.hub.jobs["o/a"] = 1
	r.apply(1, "l", "o/a")
	for range 4 {
		i := r.next()
		i.Fail(runner.ErrRefused)
		r.gone(i)
		if ts, _ := r.d.Status(); ts[0].Problem != "" {
			t.Fatalf("status says %q", ts[0].Problem)
		}
	}
	r.next()
	if h := r.d.Hints(); len(h) != 1 || !strings.Contains(h[0], "a job can also cause that") {
		t.Errorf("hints: %q", h)
	}
}

// Three VMs that start together are one try, so the wait grows by one step.
func TestRefusalsAtTheSameTimeCountOnce(t *testing.T) {
	timing := fast
	timing.Settle, timing.RetryMax = time.Hour, 100*time.Hour
	r := start(t, newHub(), fake.New(), nil, timing)
	r.hub.jobs["o/a"] = 3
	r.apply(3, "l", "o/a")
	r.live(3)
	all := r.backend.Live()
	for _, i := range all {
		i.Fail(runner.ErrRefused)
		r.gone(i)
	}
	r.d.mu.Lock()
	x := r.d.targets["o/a"]
	n, wait := x.refusals, time.Until(x.notBefore)
	r.d.mu.Unlock()
	if n != 1 || wait > 2*time.Hour {
		t.Errorf("%d refusals, a wait of %v", n, wait)
	}
	// GitHub's word about any of them ends the wait, not only about the last.
	r.hub.set("o/a", 3, Report{Started: []string{all[0].Name()}})
	if ts, _ := r.d.Status(); ts[0].Problem != "" {
		t.Errorf("status says %q", ts[0].Problem)
	}
}

// chattyHub has one more message on its way when listening ends.
type chattyHub struct{ *hub }
type chattySource struct {
	*hubSource
	label string
}

func (h chattyHub) Open(ctx context.Context, t config.Target, o Options, replace bool) (Source, error) {
	s, err := h.hub.Open(ctx, t, o, replace)
	if err != nil {
		return nil, err
	}
	return chattySource{s.(*hubSource), o.Label}, nil
}

func (s chattySource) Listen(ctx context.Context, offer func() Offer, report func(Report)) error {
	err := s.hubSource.Listen(ctx, offer, report)
	if s.label == "old" {
		report(Report{Wanted: 1})
		time.Sleep(20 * time.Millisecond)
	}
	return err
}

func (s chattySource) NewRunner(ctx context.Context, name string) (Registration, error) {
	return s.hubSource.NewRunner(ctx, name+"-"+s.label)
}

// A label changes once the jobs with the old one are done. No runner may start on the
// old registration after that, because it is deleted.
func TestALateMessageStartsNothingOnTheOldRegistration(t *testing.T) {
	h := newHub()
	h.jobs["o/a"] = 1
	r := start(t, h, fake.New(), nil, fast)
	plan := func(label string) {
		r.d.Apply(Plan{Provider: chattyHub{h}, Revision: label, Options: Options{Name: "m", Label: label}, Limit: 2, Targets: []config.Target{{Owner: "o", Repo: "a"}}})
	}
	plan("old")
	r.live(1)
	i := r.backend.Live()[0]
	r.begins(i)
	plan("new")
	r.until("it waits for the job", func() bool { all, _ := r.d.Status(); return all[0].State == "finishing jobs before a change" })
	h.set("o/a", 0, Report{Completed: []string{i.Name()}})
	i.Finish()
	r.until("the new registration", func() (ok bool) { h.with(func() { ok = h.label["o/a"] == "new" }); return ok })
	time.Sleep(50 * time.Millisecond)
	h.with(func() {
		old := 0
		for _, name := range h.runners {
			if strings.HasSuffix(name, "-old") {
				old++
			}
		}
		if h.nextID > 1 {
			t.Errorf("%d runners were registered, want only the first; %d on the old label are left", h.nextID, old)
		}
	})
}
