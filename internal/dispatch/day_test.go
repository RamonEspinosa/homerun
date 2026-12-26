package dispatch

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/runner"
	"github.com/RamonEspinosa/homerun/internal/runner/fake"
	"github.com/RamonEspinosa/homerun/internal/secret"
)

// day is GitHub during a simulated day with the real timings: jobs wait in a queue
// per target, are assigned as offers allow, and take as long as they say. It behaves
// as in the service's log of two real streams of 40 jobs on 2026-12-25:
//
//   - An offer is what the latest poll said. GitHub fills a place the moment a job
//     ends, before this machine hears of that and can offer less.
//   - Jobs that have just started are not counted for a moment, so as many more are
//     assigned: 10 with 7 offered when 3 started at once. They stay assigned, also
//     while 0 are offered, and wait for a runner.
//   - It assigns about two jobs at a time.
//   - It takes back a job that has had no runner for 5 minutes, and queues it again.
//   - News and offers take about half a second, a VM about 4 s, and a job begins 5.6 to
//     13.4 s after its runner.
type day struct {
	mu       sync.Mutex
	waits    map[string][]time.Duration // how long each job takes
	late     map[string]time.Duration   // when they come, if not at once
	comes    map[string][]time.Duration // when each one comes, for a target that sends some now and then
	slow     time.Duration              // GitHub can take so long to answer a new offer
	offered  map[string]int
	fresh    map[string][]time.Time // when jobs started, as long as GitHub does not count them
	most     map[string]int         // assigned at once
	lacking  map[string][]time.Time // when jobs were assigned that no runner has taken yet
	back     int                    // how many were taken back for that
	free     float64                // the part of the memory that nobody used, over time
	taken    map[string]int
	assigned map[string]int
	began    map[string][]time.Duration // when, since the start
	stranded map[string]bool            // listed, but never assigned
	odd      string                     // whose first job stays listed, though others are assigned
	looks    int
	start    time.Time
	sources  map[string]*daySource
	id       int64
	random   *rand.Rand
}

type daySource struct {
	*day
	name, target, label string
	news                chan struct{}
	report              func(Report)
}

func (h *day) Allowed(context.Context, config.Target) error             { return nil }
func (h *day) Unregister(context.Context, config.Target, Options) error { return nil }
func (h *day) Open(_ context.Context, t config.Target, o Options, _ bool) (Source, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := &daySource{day: h, name: t.ID(), target: t.String(), label: o.Label, news: make(chan struct{}, 1)}
	h.sources[t.ID()] = s
	return s, nil
}

func (s *daySource) RemoveRunner(context.Context, int64) error { return nil }
func (s *daySource) NewRunner(_ context.Context, name string) (Registration, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.id++
	return Registration{ID: s.id, JITConfig: secret.New("jit"), Announced: true}, nil
}

func (s *daySource) left() int {
	if s.stranded[s.name] || time.Since(s.start) < s.late[s.name] {
		return 0
	}
	n := len(s.waits[s.name])
	if times := s.comes[s.name]; times != nil {
		n, _ = slices.BinarySearch(times, time.Since(s.start)+1)
	}
	return n - s.taken[s.name]
}

const (
	way       = 500 * time.Millisecond // to GitHub or back
	uncounted = 1500 * time.Millisecond
)

// fill assigns jobs as far as the latest offer allows, in GitHub's eyes. Callers hold mu.
func (s *daySource) fill() {
	s.fresh[s.name] = slices.DeleteFunc(s.fresh[s.name], func(at time.Time) bool { return time.Since(at) >= uncounted })
	for n := 0; s.assigned[s.name]-len(s.fresh[s.name]) < s.offered[s.name] && s.left() > 0; n++ {
		if n == 2 {
			time.AfterFunc(uncounted, func() {
				s.mu.Lock()
				defer s.mu.Unlock()
				s.fill()
				s.tell()
			})
			break
		}
		s.assigned[s.name]++
		s.taken[s.name]++
		s.lacking[s.name] = append(s.lacking[s.name], time.Now())
		time.AfterFunc(patience, s.takeBack)
	}
	s.most[s.name] = max(s.most[s.name], s.assigned[s.name])
}

// patience is how long GitHub waits for a runner to take a job.
const patience = 5 * time.Minute

func (s *daySource) takeBack() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(s.lacking[s.name]) > 0 && time.Since(s.lacking[s.name][0]) >= patience {
		s.lacking[s.name] = s.lacking[s.name][1:]
		s.assigned[s.name]--
		s.taken[s.name]--
		s.back++
	}
	s.fill()
	s.tell()
}

func (s *daySource) tell() {
	select {
	case s.news <- struct{}{}:
	default:
	}
}

func (s *daySource) Listen(ctx context.Context, offer func() Offer, report func(Report)) error {
	s.report = report
	for _, wait := range append(slices.Clone(s.comes[s.name]), s.late[s.name]) {
		time.AfterFunc(wait, s.tell)
	}
	for {
		o := offer()
		time.Sleep(way)
		s.mu.Lock()
		more := o.Jobs > s.offered[s.name] && s.slow > 0
		s.mu.Unlock()
		if more {
			select {
			case <-o.Changed: // the poll is cut before GitHub has answered
				continue
			case <-time.After(s.between(0, s.slow)):
			}
		}
		s.mu.Lock()
		s.offered[s.name] = o.Jobs
		s.fill()
		s.mu.Unlock()
		for changed := false; !changed; {
			s.mu.Lock()
			s.fill()
			n := s.assigned[s.name]
			s.mu.Unlock()
			time.Sleep(way)
			report(Report{Wanted: n})
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-o.Changed:
				changed = true
			case <-s.news:
			}
		}
	}
}

// dayBackend runs each job for as long as it takes.
type dayBackend struct {
	*fake.Backend
	h      *day
	budget runner.Size
	sizes  map[string]runner.Size
	over   func(string)
}

func (b dayBackend) Start(ctx context.Context, s runner.Spec) (runner.Instance, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(b.h.between(3500*time.Millisecond, 5*time.Second)):
	}
	inst, err := b.Backend.Start(ctx, s)
	if err != nil {
		return nil, err
	}
	used := runner.Size{}
	for _, i := range b.Live() {
		used.CPUs, used.MemoryMB = used.CPUs+b.sizes[i.Spec.Pool].CPUs, used.MemoryMB+b.sizes[i.Spec.Pool].MemoryMB
	}
	if used.CPUs > b.budget.CPUs || used.MemoryMB > b.budget.MemoryMB {
		b.over(fmt.Sprintf("%+v in use of %+v", used, b.budget))
	}
	id := config.Target{Pool: s.Pool}.ID()
	id = s.Target + strings.TrimPrefix(id, config.Target{}.ID())
	h := b.h
	i := inst.(*fake.Instance)
	go func() {
		wait := func(d time.Duration) bool {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(d):
				return true
			}
		}
		if !wait(h.between(5600*time.Millisecond, 9*time.Second)) {
			return
		}
		h.mu.Lock()
		for len(h.lacking[id]) == 0 { // its job was taken back, so it waits for another
			h.mu.Unlock()
			alive, stop := context.WithTimeout(ctx, time.Second)
			err := i.Wait(alive)
			stop()
			if ctx.Err() != nil || err == nil { // removed for having none
				return
			}
			h.mu.Lock()
		}
		h.lacking[id] = h.lacking[id][1:]
		long, src := h.waits[id][len(h.began[id])], h.sources[id]
		h.began[id] = append(h.began[id], time.Since(h.start))
		h.fresh[id] = append(h.fresh[id], time.Now())
		src.fill()
		h.mu.Unlock()
		if !wait(way) {
			return
		}
		src.report(Report{Wanted: -1, Started: []string{i.Name()}})
		src.tell()
		if !wait(long) {
			return
		}
		h.mu.Lock()
		h.assigned[id]--
		n := h.assigned[id] // GitHub says this first, and only then what it filled up
		src.fill()
		h.mu.Unlock()
		if !wait(way) {
			return
		}
		src.report(Report{Wanted: n, Completed: []string{i.Name()}})
		src.tell()
		i.Finish()
	}()
	return inst, nil
}

func (h *day) between(least, most time.Duration) time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	return least + time.Duration(h.random.Float64()*float64(most-least))
}

// live runs a day (or less) and returns when jobs of each target began.
func (h *day) live(t *testing.T, budget runner.Size, sizes map[string]runner.Size, long time.Duration) map[string][]time.Duration {
	h.taken, h.assigned, h.began, h.sources, h.start = map[string]int{}, map[string]int{}, map[string][]time.Duration{}, map[string]*daySource{}, time.Now()
	if h.random == nil {
		h.random = rand.New(rand.NewPCG(1, 2))
	}
	h.offered, h.fresh, h.most = map[string]int{}, map[string][]time.Time{}, map[string]int{}
	h.lacking, h.back = map[string][]time.Time{}, 0
	ctx, cancel := context.WithCancel(t.Context())
	d, err := New(ctx, dayBackend{fake.New(), h, budget, sizes, func(s string) { t.Error(s) }}, inMemory(), DefaultTiming, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	plan := Plan{Provider: h, Revision: "d", Options: Options{Name: "m", Label: "ci"}, Limit: 30, CPUs: budget.CPUs, MemoryMB: budget.MemoryMB, KeepRoom: true, Pools: map[string]Pool{}}
	plan.Usual = sizes[""]
	if len(sizes) == 1 { // as the service does without job sizes
		plan.Pools, plan.KeepRoom = nil, false
		plan.Limit = min(budget.CPUs/plan.Usual.CPUs, budget.MemoryMB/plan.Usual.MemoryMB)
	}
	for name, size := range sizes {
		if plan.Pools == nil {
			break
		}
		plan.Pools[name] = Pool{Options: Options{Name: "m-" + name, Label: "ci-" + name}, CPUs: size.CPUs, MemoryMB: size.MemoryMB}
	}
	for _, id := range slices.Sorted(maps.Keys(h.waits)) {
		target, err := config.ParseID(id)
		if err != nil {
			t.Fatal(err)
		}
		plan.Targets = append(plan.Targets, target)
	}
	d.Apply(plan)
	for range int(long / (10 * time.Second)) {
		time.Sleep(10 * time.Second)
		used := 0
		for _, i := range d.backend.(dayBackend).Live() {
			used += sizes[i.Spec.Pool].MemoryMB
		}
		h.free += 1 - float64(used)/float64(budget.MemoryMB)
	}
	h.free /= float64(int(long / (10 * time.Second)))
	cancel()
	d.Wait()
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.began
}

// jobs take about so long, but do not end in step.
func jobs(n int, about time.Duration) (all []time.Duration) {
	random := rand.New(rand.NewPCG(1, uint64(about)))
	for range n {
		all = append(all, time.Duration((0.6+0.8*random.Float64())*float64(about)))
	}
	return all
}

var (
	usualSize = runner.Size{CPUs: 2, MemoryMB: 3072}
	twoSizes  = map[string]runner.Size{"": usualSize, "large": {CPUs: 4, MemoryMB: 8192}}
	laptop    = runner.Size{CPUs: 14, MemoryMB: 30208}
)

func TestADayOfTwoSizes(t *testing.T) {
	const many = 5000
	u, l := jobs(many, 5*time.Minute), jobs(many, 15*time.Minute)
	three := maps.Clone(twoSizes)
	three["xl"] = runner.Size{CPUs: 8, MemoryMB: 16384}
	six := slices.Insert(slices.Clone(l), 12, 6*time.Hour)
	for _, c := range []struct {
		name   string
		budget runner.Size
		sizes  map[string]runner.Size
		waits  map[string][]time.Duration
		least  map[string]int // jobs a day
	}{
		{"both many", laptop, twoSizes, map[string][]time.Duration{"o/a": u, "o/a@large": l}, map[string]int{"o/a": 500, "o/a@large": 120}},
		{"5 usual", laptop, twoSizes, map[string][]time.Duration{"o/a": u[:5], "o/a@large": l}, map[string]int{"o/a": 5, "o/a@large": 200}},
		{"5 large", laptop, twoSizes, map[string][]time.Duration{"o/a": u, "o/a@large": l[:5]}, map[string]int{"o/a": 1500, "o/a@large": 5}},
		{"one large fits", runner.Size{CPUs: 6, MemoryMB: 12288}, twoSizes, map[string][]time.Duration{"o/a": u, "o/a@large": l}, map[string]int{"o/a": 150, "o/a@large": 40}},
		{"nothing beside a large one", runner.Size{CPUs: 4, MemoryMB: 8192}, twoSizes, map[string][]time.Duration{"o/a": u, "o/a@large": l}, map[string]int{"o/a": 40, "o/a@large": 40}},
		{"two repos", laptop, twoSizes, map[string][]time.Duration{"o/a": u, "o/a@large": l, "o/b": u, "o/b@large": l}, map[string]int{"o/a": 200, "o/a@large": 60, "o/b": 200, "o/b@large": 60}},
		{"two large sizes", laptop, three, map[string][]time.Duration{"o/a": u, "o/a@large": l, "o/a@xl": l}, map[string]int{"o/a": 150, "o/a@large": 50, "o/a@xl": 40}},
		{"a large job of 6 h", laptop, twoSizes, map[string][]time.Duration{"o/a": u, "o/a@large": six}, map[string]int{"o/a": 500, "o/a@large": 100}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				h := &day{waits: c.waits}
				began := h.live(t, c.budget, c.sizes, 24*time.Hour)
				var text []string
				for _, id := range slices.Sorted(maps.Keys(c.waits)) {
					at, gap := began[id], time.Duration(0)
					for i := range at {
						if i > 0 {
							gap = max(gap, at[i]-at[i-1])
						}
					}
					if len(at) > 0 && len(at) < len(c.waits[id]) { // some always wait
						gap = max(gap, 24*time.Hour-at[len(at)-1])
						if gap > time.Hour {
							t.Errorf("%s waited for %v although others got room", id, gap)
						}
					}
					early := 0
					for _, x := range at {
						if x < 6*time.Hour {
							early++
						}
					}
					text = append(text, fmt.Sprintf("%s %d (%d in 6 h, longest gap %s)", id, len(at), early, gap.Round(time.Minute)))
					if len(at) < c.least[id] {
						t.Errorf("only %d jobs of %s, want %d", len(at), id, c.least[id])
					}
				}
				if h.back > 5 { // GitHub gives up on a job after some times; the runs before had 0 to 3
					t.Errorf("%d jobs were assigned and found no room for 5 minutes", h.back)
				}
				t.Logf("%s; %.0f looks an hour, %d taken back, %.0f%% of the memory free", strings.Join(text, ", "), float64(h.looks)/24, h.back, 100*h.free)
			})
		})
	}
}

// GitHub can list a job for hours that it never assigns. That must not cost the
// others much, nor delay a real job of the same size.
func TestAStrandedJobDelaysNoOther(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		waits := map[string][]time.Duration{"o/a": jobs(5000, 5*time.Minute), "o/a@large": jobs(1, 15*time.Minute)}
		h := &day{waits: waits, stranded: map[string]bool{"o/a@large": true}}
		time.AfterFunc(20*time.Hour, func() { // a second one comes, which GitHub assigns
			h.mu.Lock()
			defer h.mu.Unlock()
			h.waits["o/a@large"] = jobs(2, 15*time.Minute)
			h.taken["o/a@large"], h.stranded["o/a@large"] = 1, false
			h.odd = "o/a@large"
		})
		began := h.live(t, laptop, twoSizes, 24*time.Hour)
		if n := len(began["o/a"]); n < 1700 {
			t.Errorf("%d usual jobs a day beside a stranded one", n)
		}
		if at := began["o/a@large"]; len(at) != 1 || at[0] > 20*time.Hour+15*time.Minute {
			t.Fatalf("the real one began at %v", at)
		}
		t.Logf("%d usual jobs, the real large one after %v", len(began["o/a"]), began["o/a@large"][0]-20*time.Hour)
	})
}

// realStreams are the seconds that the usual jobs of the two real streams took.
var realStreams = [][]int{
	{57, 71, 56, 63, 76, 65, 77, 51, 58, 67, 54, 66, 81, 75, 61, 67, 53, 78, 54, 60, 56, 72, 77, 77, 63, 65, 51, 59, 68, 69, 58, 61, 68, 50, 48, 70},
	{75, 79, 51, 56, 71, 70, 55, 76, 59, 77, 71, 63, 60, 68, 58, 74, 58, 64, 65, 61, 69, 76, 69, 62, 68, 62, 65, 49, 53, 56, 53, 50, 55, 52, 53, 73},
}

// stream is what the real test did: 36 usual jobs of about a minute on 14 CPUs and
// 28.8 GB, and large ones that come a little later.
func stream(t *testing.T, seed uint64, usual []int, large int, after time.Duration) (waits []time.Duration, before int, h *day) {
	var all []time.Duration
	for _, s := range usual {
		all = append(all, time.Duration(s)*time.Second)
	}
	h = &day{random: rand.New(rand.NewPCG(seed, 0)), waits: map[string][]time.Duration{"o/a": all, "o/a@large": slices.Repeat([]time.Duration{53 * time.Second}, large)}, late: map[string]time.Duration{"o/a@large": after}}
	began := h.live(t, runner.Size{CPUs: 14, MemoryMB: 29485}, twoSizes, 20*time.Minute)
	for _, at := range began["o/a@large"] {
		waits = append(waits, (at - after).Round(time.Second))
	}
	for _, at := range began["o/a"] {
		if at > after && len(waits) > 0 && at < began["o/a@large"][0] {
			before++
		}
	}
	if len(began["o/a"]) != 36 || len(waits) != large {
		t.Errorf("%d usual and %d large jobs ran", len(began["o/a"]), len(waits))
	}
	return waits, before, h
}

func TestAStreamAsOnTheRealMachine(t *testing.T) {
	for i, c := range []struct {
		large int
		after time.Duration
	}{{1, 52 * time.Second}, {4, 47 * time.Second}} {
		var first, last []time.Duration
		var meanwhile, assigned []int
		for seed := range uint64(20) {
			synctest.Test(t, func(t *testing.T) {
				waits, before, h := stream(t, seed, realStreams[i], c.large, c.after)
				if len(waits) > 0 {
					first, last = append(first, waits[0]), append(last, waits[len(waits)-1])
				}
				meanwhile, assigned = append(meanwhile, before), append(assigned, h.most["o/a"])
			})
		}
		slices.Sort(first)
		slices.Sort(last)
		slices.Sort(meanwhile)
		slices.Sort(assigned)
		// Only what GitHub had assigned by then may come before the large job: about 3 more
		// than fit. Without the kept room it took over 5 minutes, and nearly all others.
		if first[len(first)-1] > 90*time.Second || meanwhile[19] > 5 || assigned[19] > 12 {
			t.Error("the large jobs did not get the next room")
		}
		mid := len(first) / 2
		t.Logf("%d large, 20 times: the first waited %v to %v, mostly %v, the last mostly %v; %d to %d usual jobs began meanwhile, mostly %d; %d to %d assigned", c.large,
			first[0], first[len(first)-1], first[mid], last[mid], meanwhile[0], meanwhile[19], meanwhile[10], assigned[0], assigned[19])
	}
}

// Without job sizes, all repos still share the machine.
func TestADayOfSeveralRepos(t *testing.T) {
	short, long := jobs(5000, 5*time.Minute), jobs(5000, 30*time.Minute)
	one := map[string]runner.Size{"": usualSize}
	place := func(n int) runner.Size { return runner.Size{CPUs: 2 * n, MemoryMB: 3072 * n} }
	for _, c := range []struct {
		name   string
		budget runner.Size
		waits  map[string][]time.Duration
		least  map[string]int
	}{
		{"3 repos, 7 places", place(7), map[string][]time.Duration{"o/a": short, "o/b": short, "o/c": short}, map[string]int{"o/a": 500, "o/b": 500, "o/c": 500}},
		{"3 repos, 2 places", place(2), map[string][]time.Duration{"o/a": short, "o/b": short, "o/c": short}, map[string]int{"o/a": 120, "o/b": 120, "o/c": 120}},
		{"3 repos, 1 place", place(1), map[string][]time.Duration{"o/a": short, "o/b": short, "o/c": short}, map[string]int{"o/a": 60, "o/b": 60, "o/c": 60}},
		{"8 repos, 3 places", place(3), map[string][]time.Duration{"o/a": short, "o/b": short, "o/c": short, "o/d": short, "o/e": short, "o/f": short, "o/g": short, "o/h": short}, map[string]int{"o/a": 60, "o/b": 60, "o/c": 60, "o/d": 60, "o/e": 60, "o/f": 60, "o/g": 60, "o/h": 60}},
		{"long and short jobs", place(3), map[string][]time.Duration{"o/a": short, "o/b": long, "o/c": long}, map[string]int{"o/a": 40, "o/b": 30, "o/c": 30}},
		{"1 busy, 2 with few", place(3), map[string][]time.Duration{"o/a": short, "o/b": short[:5], "o/c": short[:5]}, map[string]int{"o/a": 600, "o/b": 5, "o/c": 5}},
		{"1 busy with jobs of 1 min, 2 idle", place(3), map[string][]time.Duration{"o/a": jobs(9000, time.Minute), "o/b": nil, "o/c": nil}, map[string]int{"o/a": 2700}},
		{"1 repo with jobs of 1 min", place(3), map[string][]time.Duration{"o/a": jobs(9000, time.Minute)}, map[string]int{"o/a": 3300}},
		{"1 repo", place(3), map[string][]time.Duration{"o/a": short}, map[string]int{"o/a": 700}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				h := &day{waits: c.waits}
				began := h.live(t, c.budget, one, 24*time.Hour)
				var text []string
				for _, id := range slices.Sorted(maps.Keys(c.waits)) {
					at, gap := append([]time.Duration{0}, began[id]...), time.Duration(0)
					if len(began[id]) < len(c.waits[id]) {
						at = append(at, 24*time.Hour)
					}
					for i := range at[1:] {
						gap = max(gap, at[i+1]-at[i])
					}
					text = append(text, fmt.Sprintf("%s %d (longest gap %s)", id, len(began[id]), gap.Round(time.Minute)))
					if len(began[id]) < c.least[id] || gap > time.Hour {
						t.Errorf("%s: %d jobs, want %d; it waited up to %v", id, len(began[id]), c.least[id], gap)
					}
				}
				t.Logf("%s; %.0f looks an hour, %d taken back, %.0f%% of the memory free", strings.Join(text, ", "), float64(h.looks)/24, h.back, 100*h.free)
			})
		})
	}
}
