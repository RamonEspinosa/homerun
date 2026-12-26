package dispatch

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/githubapi"
	"github.com/RamonEspinosa/homerun/internal/runner"
)

// Timing holds the dispatcher's waits; DefaultTiming is right outside tests.
type Timing struct {
	Tick     time.Duration // how often a runner without a job is reconsidered
	Idle     time.Duration // a runner that gets no job for this long is replaced
	Surplus  time.Duration // age at which a runner nobody needs any more is dropped
	Settle   time.Duration // how long GitHub may take to report a finished job
	MaxJob   time.Duration // a runner older than this is destroyed
	Public   time.Duration // the same for a public repo, where strangers could fill every place
	Turn     time.Duration // how long a target is offered a slot that others want too
	Connect  time.Duration // how long a new runner may take to get its job
	Quiet    time.Duration // how long a target that let its turn pass goes last, at most
	Gap      time.Duration // between taking an offer back and making it to another target
	Gather   time.Duration // how long news about jobs is collected before it is saved
	Recheck  time.Duration // how often targets are checked for having become public
	Patience time.Duration // how long a target may lack room before its waiting jobs are looked for
	Look     time.Duration // how often they are looked for in a repo, at most
	RetryMin time.Duration
	RetryMax time.Duration
}

var DefaultTiming = Timing{
	Tick: 10 * time.Second, Idle: 5 * time.Minute, Surplus: 30 * time.Second, Settle: time.Minute,
	MaxJob: 24 * time.Hour, Public: 6 * time.Hour, Turn: 6 * time.Second, Connect: 2 * time.Minute, Quiet: 5 * time.Minute, Gap: time.Second, Gather: 10 * time.Second, Recheck: 15 * time.Minute, Patience: time.Minute, Look: 3 * time.Minute, RetryMin: 5 * time.Second, RetryMax: 5 * time.Minute,
}

// Plan is everything that can change while the service runs.
type Plan struct {
	Provider Provider
	// Revision changes when open registrations must be opened again, such as
	// for a new credential, label or provider.
	Revision string
	Options  Options
	Targets  []config.Target
	// Public has the repos that a person allowed to be public, as in config.Settings.
	Public map[string]int64
	Limit  int
	// Pools describes the kinds of jobs on a machine that has more than one: Linux
	// and macOS, or different sizes. All kinds then also share CPUs and MemoryMB;
	// Pools[""] is Linux of the usual size.
	Pools          map[string]Pool
	CPUs, MemoryMB int
	// Usual is Pools[""] on a machine without Pools. It counts while a job of a
	// pool that is gone still runs.
	Usual runner.Size
	// Named describes the registration of a pool that is not in Pools any more.
	Named func(pool string) Options
	// KeepRoom lets no size of jobs keep the others out. See keeping.
	KeepRoom bool
	// Prompt asks for news of a job's start at once: its cache waits for that.
	Prompt bool
}

// Pool is one kind of job environment.
type Pool struct {
	Options        Options
	CPUs, MemoryMB int // per job
	Max            int // at once, over all targets; 0 means no limit of its own
}

func (p Plan) allowsPublic(t config.Target) bool {
	return p.publicID(t) != 0
}

func (p Plan) publicID(t config.Target) int64 {
	if t.IsOrg() {
		return 0
	}
	return p.Public[strings.ToLower(t.String())]
}

// servesPrivate reports whether there are targets that strangers cannot fill.
func (p Plan) servesPrivate() bool {
	return slices.ContainsFunc(p.Targets, func(t config.Target) bool { return !p.allowsPublic(t) })
}

// allowed asks GitHub whether a target may send jobs here. A public repo may only if
// a person said so. For an organization nobody can: its public repos would all come in.
//
// What a person said is about one repo, whatever has its name later, and it ends once
// that repo is private: see Lapsed.
func (d *Dispatcher) allowed(ctx context.Context, p Plan, t config.Target) error {
	err := p.Provider.Allowed(ctx, t)
	id := p.publicID(t)
	if id == 0 {
		return err
	}
	if err == nil {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.lapsed == nil {
			d.lapsed = map[string]int64{}
		}
		d.lapsed[strings.ToLower(t.String())] = id
		return nil
	}
	if public := new(githubapi.PublicError); errors.As(err, &public) && !public.Group && !public.Polling && public.ID == id {
		return nil
	}
	return err
}

// Lapsed returns, once, the repos that a person allowed to be public and that are
// private now, with their numbers.
func (d *Dispatcher) Lapsed() map[string]int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := d.lapsed
	d.lapsed = nil
	return out
}

func (p Plan) options(pool string) Options {
	if x, ok := p.Pools[pool]; ok {
		return x.Options
	}
	if pool != "" && p.Named != nil {
		return p.Named(pool) // never the usual one, whose registration must stay
	}
	return p.Options
}

// size is what one job of a pool takes.
func (p Plan) size(pool string) runner.Size {
	if x, ok := p.Pools[pool]; ok {
		return runner.Size{CPUs: x.CPUs, MemoryMB: x.MemoryMB}
	}
	return p.Usual
}

// load is what some jobs take up.
type load struct {
	jobs, cpus, memoryMB int
	pools                map[string]int
	mixed                bool  // some are not of the usual kind
	public               *load // the part of public repos
}

func (l *load) add(pool string, size runner.Size) {
	l.jobs++
	l.cpus += size.CPUs
	l.memoryMB += size.MemoryMB
	l.mixed = l.mixed || pool != ""
	if l.pools == nil {
		l.pools = map[string]int{}
	}
	l.pools[pool]++
}

// fits reports whether one more job has room. full means that only its own
// pool's limit is in the way. Callers hold mu.
func (d *Dispatcher) fits(l load, pool string) (ok, full bool) {
	p := d.plan
	x := p.size(pool)
	switch most := p.Pools[pool].Max; {
	case most > 0 && l.pools[pool] >= most:
		return false, true
	case l.jobs >= d.limit():
		return false, false
	case len(p.Pools) == 0 && !l.mixed || l.jobs == 0: // a job that is too large may still run alone
		return true, false
	}
	return l.cpus+x.CPUs <= p.CPUs && l.memoryMB+x.MemoryMB <= p.MemoryMB, false
}

// addFor also counts a job of a public repo as such.
func (l *load) addFor(pool string, size runner.Size, public bool) {
	l.add(pool, size)
	if public {
		if l.public == nil {
			l.public = &load{}
		}
		l.public.add(pool, size)
	}
}

// barred reports whether a job of a public repo has to leave the room that is free.
// Strangers can fill every place that they get, for hours. So together they leave room
// for one job of the usual size to the other repos, if there are any. One public job may
// run in any case, also the only one that this machine has room for. Callers hold mu.
func (d *Dispatcher) barred(l load, t *target) bool {
	if l.public == nil || !d.plan.allowsPublic(t.Target) || !d.plan.servesPrivate() {
		return false
	}
	x, usual := d.plan.size(t.Pool), d.plan.size("")
	return l.public.jobs+2 > d.limit() || len(d.plan.Pools) > 0 &&
		(l.public.cpus+x.CPUs+usual.CPUs > d.plan.CPUs || l.public.memoryMB+x.MemoryMB+usual.MemoryMB > d.plan.MemoryMB)
}

func poolOf(id string) string {
	_, pool, _ := strings.Cut(id, "@")
	return pool
}

// Dispatcher runs the jobs of all targets under one limit.
type Dispatcher struct {
	backend runner.Backend
	timing  Timing
	log     *slog.Logger
	store   *Store
	ctx     context.Context
	wg      sync.WaitGroup

	mu       sync.Mutex
	plan     Plan
	targets  map[string]*target
	order    []string         // targets in the order they were listed
	runs     map[string]*run  // every run holds one slot
	turns    int              // counts turns, to order targets by their last one
	lowered  time.Time        // when an offer was last taken back
	quiet    time.Time        // until when GitHub wants no questions about waiting jobs
	looks    map[string]*look // by repo
	paused   bool             // no new runners, whatever the plan says
	held     map[string]int   // places of pools that something else than a job takes
	endings  []Ending         // of jobs, by this machine; oldest first
	unclear  []unclear
	saves    saver       // of endings
	jobs     []JobRecord // that have ended here; oldest first
	jobSaves saver
	lapsed   map[string]int64 // see Lapsed
}

type target struct {
	config.Target
	removed  bool
	restart  context.CancelFunc // ends the current session
	source   Source             // the latest one; kept after its session for removals
	open     bool               // the session is up, so runners may start
	draining bool               // waiting for its runs to end, so idle ones should go
	public   bool               // strangers could send jobs, so idle runs go at once
	wanted   int
	since    time.Time // when it began to lack a runner, or got the latest one
	offer    int       // jobs GitHub may give it here, including those it has
	changed  chan struct{}
	turn     int       // targets with the lowest turn are offered a slot first
	turnFrom time.Time // since when it is offered one of the slots in turn
	quiet    time.Time // until when it goes last, because it did not use its turn
	// settling holds runners that are gone but may still be counted in wanted.
	settling  map[string]time.Time
	failures  int
	notBefore time.Time
	state     string
	problem   string
	drained   chan struct{} // closed when the last run ends, if someone waits
	// refusals counts the tries in a row in which GitHub turned runners away as too
	// old, and refused names those of the latest one. Their word is all there is for
	// that, so news from GitHub of any job here ends it.
	refusals int
	refused  map[string]bool
	doubted  time.Time // when a runner last claimed that without a way to check it
	keeping
}

type run struct {
	name    string
	target  string
	size    runner.Size
	id      int64
	since   time.Time
	public  bool       // strangers could send its job
	born    time.Time  // like since, but not later after a restart
	up      time.Time  // when the environment was up; zero if before a restart
	asked   time.Time  // when it first claimed that its job began
	started bool       // the environment is up
	busy    bool       // it has a job
	done    bool       // GitHub reported the job's end
	ending  bool       // being removed
	removed bool       // no longer registered; used by its own goroutine only
	job     runner.Job // as GitHub described it; empty until then, and with polling
	outcome runner.Job // GitHub's description of it with the result
	checked bool       // GitHub reports every job of it, so silence means it had none
}

// ready is since when the runner can take a job. A busy disk can delay its start
// for minutes, which must not count as time in which it got no job.
func (r *run) ready() time.Time {
	if r.up.IsZero() {
		return r.since
	}
	return r.up
}

// New checks the gate and picks up runners left from before a restart. There is
// no way to get a Dispatcher without a passing gate.
func New(ctx context.Context, b runner.Backend, store *Store, t Timing, log *slog.Logger) (*Dispatcher, error) {
	if err := runner.Gate(ctx, b); err != nil {
		return nil, err
	}
	d := &Dispatcher{backend: b, timing: t, log: log, store: store, ctx: ctx, targets: map[string]*target{}, runs: map[string]*run{}, endings: store.Endings()}
	var damaged error
	if d.jobs, damaged = ReadJobs(store.path); damaged != nil {
		log.Warn("the list of recent jobs starts anew", "error", damaged)
	}
	d.addEndings()
	left, err := b.Recover(ctx)
	if err != nil {
		return nil, fmt.Errorf("looking for runners from before the restart: %w", err)
	}
	type found struct {
		r     *run
		inst  runner.Instance
		known bool
	}
	var all []found
	for _, inst := range left {
		rec, known := store.Runner(inst.Name())
		r := &run{name: inst.Name(), target: rec.Target, id: rec.ID, since: time.Now(), public: rec.Public, born: rec.Since, started: true, ending: !known}
		if x, ok := inst.(runner.Described); ok {
			r.job, _ = x.Described()
		}
		if x, ok := inst.(runner.Sized); ok {
			r.size = x.Size()
		}
		d.runs[r.name] = r
		all = append(all, found{r, inst, known})
	}
	for _, f := range all {
		d.wg.Go(func() {
			if !f.known {
				d.finish(f.r, f.inst, false)
				return
			}
			log.Info("runner survived the restart", "runner", f.r.name, "target", f.r.target)
			d.watch(f.r, f.inst)
		})
	}
	return d, nil
}

// Wait returns after ctx has ended and all listening has stopped. Running jobs
// keep running, for the next start to pick up.
func (d *Dispatcher) Wait() {
	<-d.ctx.Done()
	d.mu.Lock() // whoever started something before the end has counted it by now
	d.mu.Unlock()
	d.wg.Wait()
}

// Apply switches to a new plan. Running jobs are not touched: targets that left
// the plan stop listening, finish their jobs, and are then unregistered.
func (d *Dispatcher) Apply(p Plan) {
	d.mu.Lock()
	defer d.mu.Unlock()
	reopen := p.Revision != d.plan.Revision
	if polling, ok := p.Provider.(*Polling); ok {
		polling.follow(d.plan.Provider)
	}
	before := d.plan
	d.plan = p
	listed := map[string]bool{}
	for _, t := range p.Targets {
		listed[strings.ToLower(t.ID())] = true
		d.ensure(t, false)
	}
	// Registrations from an earlier run of the service that are not listed now.
	for _, name := range d.store.Targets() {
		if t, err := config.ParseID(name); err == nil && !listed[strings.ToLower(name)] {
			d.ensure(t, true)
		}
	}
	for id, t := range d.targets {
		if gone := !listed[id]; gone != t.removed || reopen || before.publicID(t.Target) != p.publicID(t.Target) {
			t.removed = gone
			t.failures = 0
			t.notBefore = time.Time{}
			if t.restart != nil {
				t.restart()
			}
		}
	}
	d.schedule()
}

// Pause stops or resumes starting runners. Running jobs go on, and everything
// stays registered, so waiting jobs keep waiting at GitHub.
func (d *Dispatcher) Pause(on bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.paused = on
	d.schedule()
}

// Hold sets how many of a pool's Max places are taken by something else than a
// job, so that GitHub is not offered them.
func (d *Dispatcher) Hold(pool string, n int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.held[pool] == n {
		return
	}
	if d.held == nil {
		d.held = map[string]int{}
	}
	d.held[pool] = n
	d.schedule()
}

// limit is the number of runners allowed now. Callers hold mu.
func (d *Dispatcher) limit() int {
	if d.paused {
		return 0
	}
	return d.plan.Limit
}

func (d *Dispatcher) ensure(ct config.Target, removed bool) {
	id := strings.ToLower(ct.ID())
	if d.targets[id] != nil {
		return
	}
	t := &target{Target: ct, removed: removed, settling: map[string]time.Time{}, state: "connecting", changed: make(chan struct{})}
	d.targets[id] = t
	d.order = append(d.order, id)
	d.wg.Go(func() { d.serve(id, t) })
}

// serve keeps one target listening until it is removed or the service stops.
func (d *Dispatcher) serve(id string, t *target) {
	for d.ctx.Err() == nil {
		d.mu.Lock()
		ctx, cancel := context.WithCancel(d.ctx)
		t.restart = cancel
		removed, plan := t.removed, d.plan
		d.mu.Unlock()

		var err error
		if removed {
			if err = d.retire(ctx, id, t, plan); err == nil {
				cancel()
				return
			}
		} else {
			err = d.session(ctx, t, plan)
		}
		if ctx.Err() == nil { // else: interrupted by a new plan or by the end of the service
			wait := d.fail(t, err)
			d.log.Error("target is not listening", "target", t.ID(), "error", err, "retry_in", wait.Round(time.Second))
			select {
			case <-ctx.Done():
			case <-time.After(wait):
			}
		}
		cancel()
	}
}

// fail records a problem and returns how long to stay away.
func (d *Dispatcher) fail(t *target, err error) time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	t.failures++
	t.state, t.problem = "error", err.Error()
	wait := min(d.timing.RetryMin<<min(t.failures-1, 10), d.timing.RetryMax)
	var refused *githubapi.Error
	if errors.As(err, &refused) {
		wait = max(wait, refused.Wait)
	}
	return wait
}

func (d *Dispatcher) session(ctx context.Context, t *target, plan Plan) error {
	d.setState(t, "connecting")
	if err := d.allowed(ctx, plan, t.Target); err != nil {
		return d.refuse(ctx, t, plan, err)
	}
	d.mu.Lock()
	t.public = false
	d.mu.Unlock()
	// Recorded first: a registration must never exist without a note of it.
	if err := d.store.AddTarget(t.ID()); err != nil {
		return err
	}
	src, err := plan.Provider.Open(ctx, t.Target, plan.options(t.Pool), false)
	if errors.Is(err, ErrReplace) {
		d.setState(t, "finishing jobs before a change")
		if err := d.drain(ctx, t); err != nil {
			return err
		}
		src, err = plan.Provider.Open(ctx, t.Target, plan.options(t.Pool), true)
	}
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	d.mu.Lock()
	t.source, t.wanted = src, 0
	clear(t.settling)
	d.mu.Unlock()
	d.sweep(ctx, t)

	d.wg.Go(func() { d.recheck(ctx, cancel, t, plan) }) // it writes to the store
	defer func() {
		d.mu.Lock()
		t.open = false
		d.schedule()
		d.mu.Unlock()
	}()
	err = src.Listen(ctx, func() Offer { return d.offerTo(t) }, func(r Report) { d.report(t, d.own(t, r)) })
	var public *githubapi.PublicError
	if cause := context.Cause(ctx); errors.As(cause, &public) {
		return d.refuse(context.WithoutCancel(ctx), t, plan, cause)
	}
	if err == nil {
		err = errors.New("listening ended unexpectedly")
	}
	return err
}

// refuse handles a target that may not send jobs. A public one is also
// unregistered once its running jobs are done, so nothing queues up for it. Its
// idle runners go at once: they could still get a stranger's job. GitHub refuses
// to remove one that has a job already, and that job goes on.
func (d *Dispatcher) refuse(ctx context.Context, t *target, plan Plan, why error) error {
	var public *githubapi.PublicError
	if !errors.As(why, &public) || !slices.Contains(d.store.Targets(), t.ID()) {
		return why
	}
	d.mu.Lock()
	t.open, t.public = false, true
	idle := d.live(t) == 0
	orphaned := !idle && t.source == nil
	d.mu.Unlock()
	if orphaned { // from before a restart; without a source, idle ones would stay
		src, err := plan.Provider.Open(ctx, t.Target, plan.options(t.Pool), false)
		if err != nil {
			return errors.Join(why, err)
		}
		d.mu.Lock()
		t.source = src
		d.mu.Unlock()
	}
	if !idle {
		return why
	}
	if err := plan.Provider.Unregister(ctx, t.Target, plan.options(t.Pool)); err != nil {
		return errors.Join(why, err)
	}
	return errors.Join(why, d.store.RemoveTarget(t.ID()))
}

func (d *Dispatcher) recheck(ctx context.Context, cancel context.CancelCauseFunc, t *target, plan Plan) {
	tick := time.NewTicker(d.timing.Recheck)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			var public *githubapi.PublicError
			if err := d.allowed(ctx, plan, t.Target); errors.As(err, &public) {
				cancel(err)
				return
			}
			d.sweep(ctx, t)
		}
	}
}

// retire ends a target that left the plan.
func (d *Dispatcher) retire(ctx context.Context, id string, t *target, plan Plan) error {
	d.setState(t, "finishing jobs before removal")
	d.mu.Lock()
	orphaned := t.source == nil && d.live(t) > 0
	d.mu.Unlock()
	if orphaned { // from before a restart; without a source, idle ones would stay
		src, err := plan.Provider.Open(ctx, t.Target, plan.options(t.Pool), false)
		var gone *GoneError // then only the ends of its runners are left to wait for
		if err != nil && !errors.Is(err, ErrReplace) && !errors.As(err, &gone) {
			return err
		}
		d.mu.Lock()
		t.source = src
		d.mu.Unlock()
	}
	if err := d.drain(ctx, t); err != nil {
		return err
	}
	var gone *GoneError
	if err := plan.Provider.Unregister(ctx, t.Target, plan.options(t.Pool)); errors.As(err, &gone) {
		d.log.Warn("target removed only here", "target", t.ID(), "reason", gone)
	} else if err != nil {
		return fmt.Errorf("removing the registration: %w", err)
	}
	if err := d.store.RemoveTarget(t.ID()); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !t.removed {
		return errors.New("listed again")
	}
	delete(d.targets, id)
	d.order = slices.DeleteFunc(d.order, func(k string) bool { return k == id })
	d.log.Info("target removed", "target", t.ID())
	return nil
}

// drain waits until the target has no runners. None start meanwhile, because
// its session is not open. It still listens, without an offer, for how the jobs end.
func (d *Dispatcher) drain(ctx context.Context, t *target) error {
	d.mu.Lock()
	if d.live(t) == 0 {
		d.mu.Unlock()
		return nil
	}
	if t.drained == nil {
		t.drained = make(chan struct{})
	}
	t.draining = true
	done, src := t.drained, t.source
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		t.draining = false
		d.mu.Unlock()
	}()
	if src != nil { // it ends before draining does: a late message must not start a runner
		listening, stop := context.WithCancel(ctx)
		var heard sync.WaitGroup
		heard.Go(func() { d.hearOut(listening, t, src) })
		defer heard.Wait()
		defer stop()
	}
	select {
	case <-done:
	case <-ctx.Done():
		return ctx.Err()
	}
	if src == nil {
		return nil
	}
	// GitHub's word on the last job can come a little after its VM has ended.
	for until := time.Now().Add(d.timing.Settle); time.Now().Before(until) && d.unsettled(t); {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d.timing.Settle / 50):
		}
	}
	return nil
}

func (d *Dispatcher) unsettled(t *target) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(t.settling) > 0
}

// hearOut listens for the ends of jobs, but takes no new ones. Failing to is not worth
// more than another try: the jobs end anyway.
func (d *Dispatcher) hearOut(ctx context.Context, t *target, src Source) {
	for ctx.Err() == nil {
		err := src.Listen(ctx, func() Offer { return Offer{} }, func(r Report) { d.report(t, d.own(t, r)) })
		if ctx.Err() == nil {
			d.log.Debug("not listening for the last jobs", "target", t.ID(), "error", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(d.timing.RetryMin):
		}
	}
}

// sweep removes registrations of runners that no longer exist here: those noted,
// and those that a power cut or a damaged file kept from being noted. GitHub
// refuses while it takes the runner's job for running, so this is repeated.
func (d *Dispatcher) sweep(ctx context.Context, t *target) {
	d.mu.Lock()
	src := t.source
	d.mu.Unlock()
	noted := d.store.Runners()
	if l, ok := src.(lister); ok {
		all, err := l.Runners(ctx)
		if err != nil && ctx.Err() == nil {
			d.log.Warn("could not look for leftover registrations", "target", t.ID(), "error", err)
		}
		for name, id := range all {
			if _, ok := noted[name]; !ok {
				noted[name] = RunnerRecord{Target: t.ID(), ID: id}
			}
		}
	}
	for name, rec := range noted {
		d.mu.Lock()
		skip := d.runs[name] != nil || !strings.EqualFold(rec.Target, t.ID())
		src := t.source
		d.mu.Unlock()
		if skip {
			continue
		}
		if err := src.RemoveRunner(ctx, rec.ID); err != nil {
			d.log.Warn("could not remove a leftover registration", "runner", name, "error", err)
			continue
		}
		if err := d.store.RemoveRunner(name); err != nil {
			d.log.Error("cannot save state", "error", err)
		}
	}
}

func (d *Dispatcher) setState(t *target, s string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	t.state = s
	if s != "connecting" { // keep the reason visible while retrying
		t.problem = ""
	}
}

// own leaves out what a report says about runners of other targets: a target
// must not be able to end their jobs. Unknown runners stay in: they can be gone
// already.
func (d *Dispatcher) own(t *target, r Report) Report {
	d.mu.Lock()
	defer d.mu.Unlock()
	foreign := func(name string) bool {
		x := d.runs[name]
		return x != nil && !strings.EqualFold(x.target, t.ID())
	}
	r.Started = slices.DeleteFunc(slices.Clone(r.Started), foreign)
	r.Completed = slices.DeleteFunc(slices.Clone(r.Completed), foreign)
	r.Jobs = maps.Clone(r.Jobs)
	maps.DeleteFunc(r.Jobs, func(name string, _ runner.Job) bool { return foreign(name) })
	r.Results = maps.Clone(r.Results)
	maps.DeleteFunc(r.Results, func(name string, _ runner.Job) bool { return foreign(name) })
	return r
}

func (d *Dispatcher) report(t *target, r Report) {
	for name, job := range r.Jobs {
		d.backend.JobStarted(name, job)
	}
	for name, job := range r.Results {
		d.backend.JobEnded(name, job)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for name, job := range r.Jobs {
		if x := d.runs[name]; x != nil {
			x.job = job
		}
	}
	for name, job := range r.Results {
		if x := d.runs[name]; x != nil {
			x.outcome = job
			if x.job == (runner.Job{}) {
				x.job = job
			}
		}
	}
	d.learn(t, r)
	for name, job := range r.Results {
		d.record(name, t.ID(), job, "", Reason{})
		d.dateJob(name, t, job)
	}
	ending := t.removed || t.draining // then it only hears how its jobs end
	if !t.open && !ending {
		d.log.Info("listening", "target", t.ID())
		t.open = true
	}
	if r.Wanted >= 0 && r.Wanted != t.wanted {
		d.log.Info("jobs", "target", t.ID(), "waiting_or_running", r.Wanted)
		t.wanted = r.Wanted
	}
	if t.refusals > 0 && slices.ContainsFunc(slices.Concat(r.Started, r.Completed), func(name string) bool {
		return t.refused[name] || d.runs[name] != nil
	}) {
		t.refusals, t.refused, t.notBefore = 0, nil, time.Time{}
	}
	// While runners fail to start, keep showing why, unless nobody needs one.
	if !ending && (t.notBefore.IsZero() || t.wanted == 0 || t.refusals == 0 && d.served(t)) {
		t.notBefore, t.failures, t.state, t.problem = time.Time{}, 0, "listening", ""
	}
	for _, name := range r.Started {
		if x := d.runs[name]; x != nil && !x.busy {
			x.busy = true
			d.log.Info("job started", "target", t.ID(), "runner", name)
		}
	}
	for _, name := range r.Completed {
		delete(t.settling, name)
		if x := d.runs[name]; x != nil {
			x.busy, x.done = true, true
		}
	}
	for name, ended := range t.settling {
		if ended.Before(r.Counted) {
			delete(t.settling, name)
		}
	}
	d.schedule()
}

// live counts the target's runs. Callers hold mu.
func (d *Dispatcher) live(t *target) int {
	n := 0
	for _, r := range d.runs {
		if strings.EqualFold(r.target, t.ID()) {
			n++
		}
	}
	return n
}

// unfinished counts the target's runs whose job GitHub has not reported as
// ended. The others only wait for their clean-up: wanted no longer includes
// their jobs, so they must not hide a new one. Callers hold mu.
func (d *Dispatcher) unfinished(t *target) int {
	n := 0
	for _, r := range d.runs {
		if strings.EqualFold(r.target, t.ID()) && !r.done {
			n++
		}
	}
	return n
}

// served reports whether each job of the target has a runner that is up. One that is
// still starting does not count: it can fail like the one before. Callers hold mu.
func (d *Dispatcher) served(t *target) bool {
	up := 0
	for _, r := range d.runs {
		if strings.EqualFold(r.target, t.ID()) && r.started && !r.done && !r.ending {
			up++
		}
	}
	return up >= t.wanted
}

// missing is how many more runners the target needs. Callers hold mu.
func (d *Dispatcher) missing(t *target) int {
	for name, at := range t.settling {
		if time.Since(at) >= d.timing.Settle {
			delete(t.settling, name)
		}
	}
	return t.wanted - d.unfinished(t) - len(t.settling)
}

// schedule gives free slots to the jobs this machine already has to run, the
// longest-waiting target first, and offers what remains. Callers hold mu.
func (d *Dispatcher) schedule() {
	if d.ctx.Err() != nil {
		return
	}
	for _, t := range d.targets {
		// A start failed, and its job was cancelled meanwhile. Without this, the problem
		// would stay until GitHub has news, which can take as long as another job.
		if t.open && !t.removed && !t.draining && !t.notBefore.IsZero() && !time.Now().Before(t.notBefore) && t.refusals == 0 && d.served(t) {
			t.notBefore, t.failures, t.state, t.problem = time.Time{}, 0, "listening", ""
		}
	}
	for len(d.runs) < d.limit() {
		var picked *target
		used := d.used()
		for _, id := range d.order {
			t := d.targets[id]
			if d.missing(t) <= 0 {
				t.since = time.Time{}
				continue
			}
			if t.since.IsZero() {
				t.since = time.Now()
			}
			if _, full := d.fits(used, t.Pool); full || d.barred(used, t) {
				continue // others need not wait for this kind
			}
			if t.open && !t.removed && !time.Now().Before(t.notBefore) && (picked == nil || t.since.Before(picked.since)) {
				picked = t
			}
		}
		if picked == nil {
			break
		}
		if ok, _ := d.fits(used, picked.Pool); !ok {
			break // smaller jobs must not keep taking the room it waits for
		}
		r := &run{name: d.plan.options(picked.Pool).Name + "-" + strings.ToLower(rand.Text()[:8]), target: picked.ID(), size: d.plan.size(picked.Pool), public: d.plan.allowsPublic(picked.Target), since: time.Now(), born: time.Now()}
		d.runs[r.name] = r
		picked.since = r.since
		if !picked.kept.IsZero() {
			d.log.Info("a job gets the room that was kept for it", "target", picked.ID(), "after", time.Since(picked.kept).Round(time.Second))
		}
		picked.took()
		d.toBack(picked)
		picked.quiet = time.Time{}
		src, plan := picked.source, d.plan
		d.wg.Go(func() { d.run(r, picked, src, plan) })
	}
	d.share()
}

// used is what the present runs take up, and what is held. Callers hold mu.
func (d *Dispatcher) used() load {
	l := load{pools: maps.Clone(d.held)}
	for _, r := range d.runs {
		size := r.size
		if size == (runner.Size{}) { // from before a restart, and it does not know
			size = d.plan.size(poolOf(r.target))
		}
		l.addFor(poolOf(r.target), size, r.public)
	}
	return l
}

func (d *Dispatcher) toBack(t *target) {
	d.turns++
	t.turn, t.turnFrom = d.turns, time.Time{}
}

// share decides how many jobs each target may be given. GitHub cancels a job
// that it assigned and no runner takes within minutes, and may then strand it,
// while a job it did not assign waits safely in its queue. So each free slot is
// offered to one target at a time. When slots do not divide evenly, targets take
// turns, which are short because a target without an offer looks idle: GitHub
// does not say that it has jobs. Callers hold mu.
func (d *Dispatcher) share() {
	var open []*target
	for _, id := range d.order {
		if t := d.targets[id]; t.open && !t.removed {
			open = append(open, t)
		} else {
			d.setOffer(t, 0)
		}
	}
	if len(open) == 0 {
		return
	}
	if len(d.targets) == 1 && len(d.plan.Pools) == 0 { // nobody to share with: GitHub may refill slots by itself
		d.setOffer(open[0], d.limit())
		return
	}
	now := time.Now()
	// With one repo and no sizes, nobody else waits for a place.
	alone := !d.plan.KeepRoom && !slices.ContainsFunc(open, func(t *target) bool { return t.String() != open[0].String() })
	for _, t := range open {
		if !t.turnFrom.IsZero() && now.Sub(t.turnFrom) >= d.timing.Turn {
			d.toBack(t)
			if !alone {
				// A place stands empty during such a turn. The more take turns, the
				// longer until the next one, so that this costs about as much with many.
				t.quiet = now.Add(min(d.timing.Quiet, time.Duration(len(open))*d.timing.Quiet/5))
			}
		}
	}
	quiet := func(t *target) int {
		if now.Before(t.quiet) {
			return 1
		}
		return 0
	}
	slices.SortStableFunc(open, func(a, b *target) int { return cmp.Or(quiet(a)-quiet(b), a.turn-b.turn) })
	more, inTurn, first := d.deal(open)
	here := d.used()
	if first >= 0 && open[first].kept.IsZero() {
		open[first].kept = time.Now()
		d.log.Info("the next room is kept for a waiting job", "target", open[first].ID())
	}
	want := make([]int, len(open))
	for i, t := range open {
		n := more[i]
		d.keepRoom(t, n > 0, here.jobs > here.pools[t.Pool])
		if inTurn[i] {
			if t.turnFrom.IsZero() {
				t.turnFrom = now
				d.again(d.timing.Turn + time.Millisecond)
			}
		} else {
			t.turnFrom = time.Time{}
		}
		if n > 0 {
			n += d.unfinished(t)
		} else if alone && d.expecting(t) {
			// GitHub then fills the place of a job that ends at once, which saves
			// seconds. But a place that is always filled is never free for another
			// repo or size: with short jobs, some runner is always on its way. GitHub
			// also assigns a job for each one that has just started. Such jobs would
			// find no room, and it takes them back after 5 minutes. What is assigned
			// stays so with an offer of 0.
			n = d.unfinished(t)
		}
		// Otherwise 0, even with jobs running: else GitHub would refill the slot
		// from this target the moment its job ends, and the others would starve.
		want[i] = n
	}
	for i, t := range open {
		if want[i] < t.offer {
			d.setOffer(t, want[i])
			d.lowered = now
		}
	}
	// A job may have been assigned just before an offer was taken back. Hearing
	// of it takes a moment; only then is the slot really free for another target.
	hold := d.timing.Gap - now.Sub(d.lowered)
	for i, t := range open {
		if want[i] > t.offer {
			if hold > 0 {
				d.again(hold + time.Millisecond)
				return
			}
			d.setOffer(t, want[i])
		}
	}
}

// deal gives out the free room, one job at a time in the order of open. inTurn
// marks those who got a job that another one lacks, and first is who gets the next
// room, or -1. Callers hold mu.
func (d *Dispatcher) deal(open []*target) (more []int, inTurn []bool, first int) {
	more, inTurn = make([]int, len(open)), make([]bool, len(open))
	l := d.used()
	if len(d.plan.Pools) > 0 || l.mixed {
		// Jobs that GitHub assigned and that wait for room come first.
		for _, t := range open {
			for range d.missing(t) {
				l.addFor(t.Pool, d.plan.size(t.Pool), d.plan.allowsPublic(t.Target))
			}
		}
	}
	// Then who has a claim to the next room: until its job fits, nobody else gets it.
	if first = d.claimant(open); first >= 0 {
		if ok, _ := d.fits(l, open[first].Pool); ok {
			more[first]++
		}
		l.add(open[first].Pool, d.plan.size(open[first].Pool))
	}
	for {
		var got []int
		short, shortPool := false, map[string]bool{}
		for i, t := range open {
			if d.barred(l, t) {
				continue
			}
			ok, full := d.fits(l, t.Pool)
			switch {
			case ok:
				l.addFor(t.Pool, d.plan.size(t.Pool), d.plan.allowsPublic(t.Target))
				more[i]++
				got = append(got, i)
			case full:
				shortPool[t.Pool] = true
			default:
				short = true
			}
		}
		for _, i := range got {
			inTurn[i] = inTurn[i] || short || shortPool[open[i].Pool]
		}
		if len(got) == 0 {
			return more, inTurn, first
		}
	}
}

// expecting reports whether a new runner of the target has not got its job yet.
// One that takes too long does not count: GitHub will cancel its job, and must
// not refill the slot from the same target.
func (d *Dispatcher) expecting(t *target) bool {
	for _, r := range d.runs {
		if strings.EqualFold(r.target, t.ID()) && !r.busy && !r.ending && time.Since(r.since) < d.timing.Connect {
			return true
		}
	}
	return false
}

// unannounced reports whether the news that a job started may come at any moment.
// Unlike expecting, it counts from the runner's start, which a busy disk can
// delay for minutes: a long poll then would keep the news back, and the job would
// go on without its cache.
func (d *Dispatcher) unannounced(t *target) bool {
	for _, r := range d.runs {
		if strings.EqualFold(r.target, t.ID()) && !r.busy && !r.ending && min(time.Since(r.ready()), time.Since(r.asked)) < d.timing.Connect {
			return true
		}
	}
	return false
}

func (d *Dispatcher) setOffer(t *target, n int) {
	if t.offer != n {
		t.offer = n
		close(t.changed)
		t.changed = make(chan struct{})
	}
}

func (d *Dispatcher) offerTo(t *target) Offer {
	d.mu.Lock()
	defer d.mu.Unlock()
	return Offer{t.offer, t.changed, d.plan.Prompt && d.unannounced(t)}
}

// again schedules after a wait.
func (d *Dispatcher) again(after time.Duration) {
	time.AfterFunc(after, func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.schedule()
	})
}

// run starts one runner and sees it through.
func (d *Dispatcher) run(r *run, t *target, src Source, plan Plan) {
	inst, err := d.start(r, t, src, plan)
	if err != nil {
		if d.ctx.Err() == nil {
			wait := d.fail(t, fmt.Errorf("starting a runner: %w", err))
			d.log.Error("could not start a runner", "target", r.target, "runner", r.name, "error", err, "retry_in", wait.Round(time.Second))
			d.mu.Lock()
			t.notBefore = time.Now().Add(wait)
			if public := new(githubapi.PublicError); errors.As(err, &public) && t.open {
				t.restart() // the new session refuses the target, and its idle runners go
			}
			d.mu.Unlock()
			d.again(wait + time.Millisecond)
		}
		d.release(r, false)
		return
	}
	d.mu.Lock()
	r.started, r.up = true, time.Now()
	since := r.since
	if d.plan.Prompt { // ask again: the job's start is the next thing to hear
		close(t.changed)
		t.changed = make(chan struct{})
	}
	if !t.notBefore.IsZero() && t.refusals == 0 { // else GitHub must accept one first
		t.notBefore, t.failures, t.state, t.problem = time.Time{}, 0, "listening", ""
	}
	d.mu.Unlock()
	d.again(d.timing.Connect - time.Since(since) + time.Millisecond)
	d.log.Info("runner started", "target", r.target, "runner", r.name)
	d.watch(r, inst)
}

func (d *Dispatcher) start(r *run, t *target, src Source, plan Plan) (runner.Instance, error) {
	// Checked for every job: a repo can be made public at any time.
	if err := d.allowed(d.ctx, plan, t.Target); err != nil {
		return nil, err
	}
	reg, err := src.NewRunner(d.ctx, r.name)
	if err != nil {
		return nil, fmt.Errorf("registering it with GitHub: %w", err)
	}
	d.mu.Lock()
	r.id, r.checked = reg.ID, reg.Announced
	d.mu.Unlock()
	if err := d.store.AddRunner(r.name, RunnerRecord{Target: r.target, ID: reg.ID, Public: r.public, Since: r.born}); err != nil {
		return nil, err
	}
	return d.backend.Start(d.ctx, runner.Spec{
		Name: r.name, Target: t.String(), Pool: t.Pool, Size: r.size, JITConfig: reg.JITConfig, Announced: reg.Announced, Public: r.public,
	})
}

// watch waits for the runner's end, and removes one that has nothing to do.
func (d *Dispatcher) watch(r *run, inst runner.Instance) {
	ended := make(chan error, 1)
	go func() { ended <- inst.Wait(d.ctx) }()
	tick := time.NewTicker(d.timing.Tick)
	defer tick.Stop()
	var asks <-chan struct{}
	if a, ok := inst.(runner.Asker); ok {
		asks = a.Asks()
	}
	for {
		select {
		case <-asks:
			asks = nil // once per runner, so that no job can make this machine flood GitHub
			d.ask(r)
		case err := <-ended:
			if d.ctx.Err() != nil {
				return // the runner outlives the service
			}
			if errors.Is(err, runner.ErrRefused) {
				d.turnedAway(r, err)
			} else if err != nil {
				d.log.Error("runner failed", "target", r.target, "runner", r.name, "error", err)
				d.mu.Lock()
				d.ended(r, err)
				d.mu.Unlock()
			}
			d.finish(r, inst, true)
			return
		case <-d.ctx.Done():
			return
		case <-tick.C:
			if d.unneeded(r) {
				d.finish(r, inst, false)
				return
			}
		}
	}
}

// turnedAway shows that GitHub refused a runner as too old, and waits longer each
// time before the target's next one. Only this target waits.
func (d *Dispatcher) turnedAway(r *run, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	t := d.targets[strings.ToLower(r.target)]
	if r.busy || r.done || t == nil { // it had a job, so the job made this up
		return
	}
	if !r.checked { // polling misses short jobs, so it can be the job's own claim
		t.doubted = time.Now()
		d.log.Warn("a runner ended as if GitHub refused it as too old, or its job said so", "target", r.target, "runner", r.name)
		return
	}
	if now := time.Now(); t.refusals == 0 || !now.Before(t.notBefore) { // else another of the same try
		t.refusals++
		t.refused = map[string]bool{}
		// The first wait outlasts Settle, during which no other runner starts anyway.
		t.notBefore = now.Add(min(d.timing.Settle<<min(t.refusals, 10), d.timing.RetryMax))
	}
	t.refused[r.name] = true
	wait := time.Until(t.notBefore)
	t.state, t.problem = "error", err.Error()
	d.log.Error("GitHub refused a runner", "target", r.target, "runner", r.name, "error", err, "retry_in", wait.Round(time.Second))
	d.again(wait + time.Millisecond)
}

// Hints says what may be wrong, but is not certain enough to count as a problem.
func (d *Dispatcher) Hints() (hints []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, id := range d.order {
		if t := d.targets[id]; !t.doubted.IsZero() && time.Since(t.doubted) < 2*d.timing.RetryMax {
			hints = append(hints, t.ID()+": a runner ended as if GitHub refused it as too old, though a job can also cause that. If jobs keep waiting, look at Runner in the status of this machine: it says which one is in use and whether a newer one is there")
		}
	}
	return hints
}

// ask polls GitHub at once, because a runner claims that its job began. Which job
// that is, and whether it is true, only GitHub's answer says.
func (d *Dispatcher) ask(r *run) {
	d.mu.Lock()
	defer d.mu.Unlock()
	t := d.targets[strings.ToLower(r.target)]
	if t == nil || r.busy || !d.plan.Prompt {
		return
	}
	r.asked = time.Now()
	close(t.changed)
	t.changed = make(chan struct{})
}

// unneeded reports whether the runner should be destroyed now. For one without a
// job, GitHub has the last word: it refuses to remove a runner that just got one.
func (d *Dispatcher) unneeded(r *run) bool {
	d.mu.Lock()
	age := time.Since(r.since)
	t := d.targets[strings.ToLower(r.target)]
	most, where := d.timing.MaxJob, ""
	if r.public {
		most, where = d.timing.Public, ", the limit for public repos"
		if !r.born.IsZero() {
			age = max(age, time.Since(r.born))
		}
	}
	if age > most {
		r.ending = true
		d.ended(r, &runner.Ended{Why: fmt.Sprintf("it ran for more than %.0f hours%s", most.Hours(), where)})
		d.mu.Unlock()
		d.log.Error("runner ran too long and is stopped", "target", r.target, "runner", r.name)
		return true
	}
	if r.busy || t == nil || t.source == nil {
		d.mu.Unlock()
		return false
	}
	needed := t.wanted
	switch {
	case t.removed || t.draining || t.public:
		needed = 0
	case !t.open: // reconnecting: nobody knows how many jobs there are
		needed = len(d.runs)
	}
	staying := 0
	for _, x := range d.runs {
		if x.target == r.target && !x.ending && !x.done {
			staying++
		}
	}
	age = time.Since(r.ready())
	if !t.public && age <= d.timing.Idle && (staying <= needed || age <= d.timing.Surplus) {
		d.mu.Unlock()
		return false
	}
	r.ending = true
	src := t.source
	d.mu.Unlock()

	err := src.RemoveRunner(d.ctx, r.id)
	if err == nil {
		r.removed = true
		d.log.Info("runner got no job and is removed", "target", r.target, "runner", r.name, "age", age.Round(time.Second))
		return true
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	r.ending = false
	if errors.Is(err, ErrBusy) {
		r.busy = true
	} else if d.ctx.Err() == nil {
		d.log.Warn("could not remove an idle runner", "runner", r.name, "error", err)
	}
	return false
}

// finish destroys the environment and frees the slot, in this order: a slot is
// free only when nothing is left of its runner.
func (d *Dispatcher) finish(r *run, inst runner.Instance, hadJob bool) {
	d.mu.Lock()
	r.ending = true
	if r.busy || r.job != (runner.Job{}) {
		use := ""
		if x, ok := inst.(runner.CacheUser); ok {
			use = x.CacheUse()
		}
		d.record(r.name, r.target, r.job, use, Reason{})
	}
	d.mu.Unlock()
	for wait := d.timing.RetryMin; ; wait = min(2*wait, d.timing.RetryMax) {
		err := inst.Destroy(d.ctx)
		if err == nil {
			break
		}
		if d.ctx.Err() != nil {
			return
		}
		d.log.Error("could not clean up a runner; its slot stays taken", "runner", r.name, "error", err)
		select {
		case <-d.ctx.Done():
			return
		case <-time.After(wait):
		}
	}
	d.release(r, hadJob)
}

// release frees the slot at once, and then tidies up at GitHub, which can take
// many seconds for a runner that is already gone.
func (d *Dispatcher) release(r *run, hadJob bool) {
	d.mu.Lock()
	delete(d.runs, r.name)
	d.log.Info("slot free", "runner", r.name, "in_use", len(d.runs), "limit", d.plan.Limit)
	t := d.targets[strings.ToLower(r.target)]
	var src Source
	if t != nil {
		src = t.source
		if hadJob && !r.done {
			t.settling[r.name] = time.Now()
			d.again(d.timing.Settle + time.Millisecond)
		}
		if t.drained != nil && d.live(t) == 0 {
			close(t.drained)
			t.drained = nil
		}
	}
	d.schedule()
	d.mu.Unlock()

	if r.id == 0 || src == nil {
		return // never registered, or the next sweep does it
	}
	if !r.removed { // usually gone already: GitHub drops a single-use runner after its job
		ctx, cancel := context.WithTimeout(context.WithoutCancel(d.ctx), 30*time.Second)
		defer cancel()
		if err := src.RemoveRunner(ctx, r.id); err != nil {
			d.log.Warn("registration not removed yet", "runner", r.name, "error", err)
			return
		}
	}
	if err := d.store.RemoveRunner(r.name); err != nil {
		d.log.Error("cannot save state", "error", err)
	}
}

// TargetStatus and RunnerStatus are what the status command shows.
type TargetStatus struct {
	Name    string `json:"name"`
	State   string `json:"state"`
	Problem string `json:"problem,omitempty"`
	Public  bool   `json:"public,omitempty"` // a person allowed it to be
	Waiting int    `json:"waiting"`
	Running int    `json:"running"`
}

type RunnerStatus struct {
	Name   string    `json:"name"`
	Target string    `json:"target"`
	State  string    `json:"state"`
	Since  time.Time `json:"since"`
}

// Status describes the dispatcher at this moment.
func (d *Dispatcher) Status() ([]TargetStatus, []RunnerStatus) {
	d.mu.Lock()
	defer d.mu.Unlock()
	targets := make([]TargetStatus, 0, len(d.order))
	for _, id := range d.order {
		t := d.targets[id]
		busy := 0
		for _, r := range d.runs {
			if strings.EqualFold(r.target, t.ID()) && r.busy && !r.done {
				busy++
			}
		}
		targets = append(targets, TargetStatus{t.ID(), t.state, t.problem, d.plan.allowsPublic(t.Target), max(0, t.wanted-busy-len(t.settling)), busy})
	}
	runners := make([]RunnerStatus, 0, len(d.runs))
	for _, r := range d.runs {
		state := "starting"
		switch {
		case r.ending || r.done:
			state = "cleaning up"
		case r.busy:
			state = "running a job"
		case r.started:
			state = "waiting for its job"
		}
		runners = append(runners, RunnerStatus{r.name, r.target, state, r.since})
	}
	slices.SortFunc(runners, func(a, b RunnerStatus) int { return a.Since.Compare(b.Since) })
	return targets, runners
}
