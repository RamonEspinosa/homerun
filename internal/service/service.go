// Package service is the long-running part: it keeps the dispatcher in line
// with the settings and credential files and writes a status file. The other
// commands only read and write files, so they work with or without it.
package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/credential"
	"github.com/RamonEspinosa/homerun/internal/dispatch"
	"github.com/RamonEspinosa/homerun/internal/githubapi"
	"github.com/RamonEspinosa/homerun/internal/runner"
	"github.com/RamonEspinosa/homerun/internal/update"
)

// Status is what the service last wrote about itself.
type Status struct {
	Version      string                  `json:"version"`
	Updated      time.Time               `json:"updated"`
	Started      time.Time               `json:"started,omitzero"`   // the service
	Starting     bool                    `json:"starting,omitempty"` // its first check is not done
	Isolation    string                  `json:"isolation"`
	JobsOff      string                  `json:"jobs_off,omitempty"` // why no job may run
	Problem      string                  `json:"problem,omitempty"`  // with settings or credential
	Hints        []string                `json:"hints,omitempty"`
	Saving       bool                    `json:"saving,omitempty"`         // a cache, after its job ended
	Refused      []string                `json:"refused_caches,omitempty"` // too large to be kept
	Limit        int                     `json:"limit"`
	Targets      []dispatch.TargetStatus `json:"targets"`
	Runners      []dispatch.RunnerStatus `json:"runners"`
	TokenExpires time.Time               `json:"token_expires,omitzero"`
	TokenRefused bool                    `json:"token_refused,omitempty"` // GitHub no longer accepts it
	Endings      []dispatch.Ending       `json:"endings,omitempty"`       // of jobs, by this machine
	Ping         *Ping                   `json:"ping,omitempty"`          // nil if pings are off
}

func statusFile(p config.Paths) string { return filepath.Join(p.StateDir, "status.json") }

// ReadStatus returns the last status, and whether the service is running now.
func ReadStatus(p config.Paths) (s Status, running bool, err error) {
	l, err := lock(p)
	if err == nil {
		l.Close()
	} else if !errors.Is(err, ErrRunning) {
		return s, false, err
	}
	running = errors.Is(err, ErrRunning)
	s, err = readFile(p)
	return s, running, err
}

func readFile(p config.Paths) (s Status, err error) {
	raw, err := os.ReadFile(statusFile(p))
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err == nil {
		err = json.Unmarshal(raw, &s)
	}
	return s, err
}

// ErrRunning means the service already runs for these settings.
var ErrRunning = errors.New("the service is already running")

// lock is held for the life of the service; the kernel drops it on any exit.
func lock(p config.Paths) (*os.File, error) {
	if err := os.MkdirAll(p.StateDir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(p.LockFile(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrRunning
		}
		return nil, err
	}
	return f, nil
}

// Stopped runs f while the service cannot start, or returns true if it runs.
func Stopped(p config.Paths, f func() error) (running bool, err error) {
	l, err := lock(p)
	if errors.Is(err, ErrRunning) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	defer l.Close()
	return false, f()
}

// Provider picks the GitHub side that the settings ask for.
func Provider(s config.Settings, c credential.Credential, log *slog.Logger) (dispatch.Provider, *githubapi.Client) {
	api := githubapi.New(c)
	sets := &dispatch.ScaleSets{Cred: c, API: api, Log: log}
	if s.Dispatch == config.DispatchPolling {
		return &dispatch.Polling{API: api, Every: 15 * time.Second, Sets: sets}, api
	}
	return sets, api
}

// Unregister removes what this machine registered with one target, or with all
// for "". It returns ErrRunning while the service runs, which does this itself.
// One target is left to the next start of the service if it has runners, because
// their jobs may go on while the service is down.
//
// notes say which targets were only forgotten here, because GitHub does not know
// them any more.
func Unregister(ctx context.Context, p config.Paths, s config.Settings, c credential.Credential, only string) (notes []string, err error) {
	l, err := lock(p)
	if err != nil {
		return nil, err
	}
	defer l.Close()
	store, err := dispatch.OpenStore(p.StateFile())
	if err != nil {
		return nil, err
	}
	provider, _ := Provider(s, c, slog.New(slog.DiscardHandler))
	var errs []error
	for _, name := range store.Targets() {
		t, err := config.ParseID(name)
		if only != "" && (err != nil || !strings.EqualFold(t.String(), only)) {
			continue
		}
		if only != "" && store.HasRunners(name) {
			errs = append(errs, fmt.Errorf("%s may still have running jobs", name))
			continue
		}
		if err == nil {
			err = provider.Unregister(ctx, t, options(s, t.Pool))
		}
		if gone := new(dispatch.GoneError); errors.As(err, &gone) {
			notes, err = append(notes, gone.Error()), nil
		}
		if err == nil {
			err = store.RemoveTarget(name)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
	}
	return notes, errors.Join(errs...)
}

func options(s config.Settings, pool string) dispatch.Options {
	return dispatch.Options{Name: s.PoolName(pool), Label: s.PoolLabel(pool)}
}

// Forget deletes the service's own files and then their folder, if nothing else
// is in it: the folder can be any that the user named.
func Forget(p config.Paths) error {
	for _, f := range []string{p.StateFile(), p.StateFile() + ".damaged", dispatch.JobsFile(p.StateFile()), statusFile(p), p.LogFile(), p.LockFile()} {
		if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	_ = os.Remove(p.StateDir)
	return nil
}

// Registered lists the targets with something of this machine at GitHub.
func Registered(p config.Paths) ([]string, error) {
	store, err := dispatch.OpenStore(p.StateFile())
	if err != nil {
		return nil, err
	}
	return store.Targets(), nil
}

// Options tune Run; the zero value is right outside tests.
type Options struct {
	Every    time.Duration // how often files are checked for changes
	GateWait time.Duration // how long to wait after a closed gate
	Settle   time.Duration // how long the network must be unchanged before it is checked again
	Network  func() string // describes the networks this machine is in
	// Online says why GitHub cannot be reached now, or that the clock is wrong. If
	// set, no VM is started before it returns nil. See the function Online.
	Online     func(context.Context) error
	OnlineWait time.Duration
	// Updates, if set, installs newer versions.
	Updates      *update.Updater
	UpdateTiming UpdateTiming
	PingTiming   PingTiming
}

type service struct {
	paths   config.Paths
	backend runner.Backend
	log     *slog.Logger
	opts    Options

	d         *dispatch.Dispatcher
	gateNext  time.Time
	started   time.Time
	jobsOff   string
	problem   string
	revision  string   // of the settings and credential in use
	epoch     int      // counts credential changes
	print     [32]byte // of the credential in use
	limit     int
	api       *githubapi.Client
	written   string
	at        time.Time
	unwritten string // why the last status was not written
	strays    strays
	token     *tokenCheck // of the credential in use, or nil
	network   string      // that the last check was for
	recheck   bool        // the gate was open, but must be passed again
	leftOut   string      // why the plan in use lacks some kind of job
	gate      error       // why it did not open the last time

	set         config.Settings // as last read
	unreachable bool            // no internet, or a wrong clock
	noStorage   bool            // the drive for jobs was missing since the start
	endings     []dispatch.Ending
	updates     *updates // nil without updates
	ping        pinger
}

// Run serves until ctx ends or the program file is replaced by an update. It
// opens the backend once no other service can be using it, and once a new version
// that fails to do so would be noticed and taken back.
func Run(ctx context.Context, p config.Paths, open func() runner.Backend, log *slog.Logger, o Options) error {
	if o.Every == 0 {
		o.Every, o.GateWait, o.Settle = 2*time.Second, 5*time.Minute, 5*time.Second
		o.OnlineWait, o.UpdateTiming, o.PingTiming = onlineWait, DefaultUpdateTiming, DefaultPingTiming
	}
	if o.Network == nil {
		o.Network = networks
	}
	l, err := lock(p)
	for i := 0; errors.Is(err, ErrRunning) && i < 10; i++ { // `status` holds it for a moment
		time.Sleep(20 * time.Millisecond)
		l, err = lock(p)
	}
	if err != nil {
		return err
	}
	defer l.Close()
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	original, err := os.Stat(exe)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	s := &service{paths: p, log: log, opts: o, network: o.Network(), ping: pinger{t: o.PingTiming, log: log}}
	defer func() {
		cancel()
		s.ping.wg.Wait()
		if s.updates != nil {
			s.updates.wg.Wait()
		}
		if s.d != nil {
			s.d.Wait()
		}
		if s.backend != nil {
			s.backend.Close()
		}
	}()
	log.Info("service started", "version", app.Version)
	s.starting()
	if o.Updates != nil {
		s.updates = newUpdates(o.Updates, o.UpdateTiming, log)
		if restart, err := s.updates.begin(func() { os.Exit(1) }); restart || err != nil {
			return err
		}
	}
	s.backend = open()
	go tidy(ctx, halfWritten(p, exe), time.Minute, log)
	tick := time.NewTicker(o.Every)
	defer tick.Stop()
	for {
		if s.storageBack() {
			log.Info("the drive for jobs is back; restarting to use it")
			return nil
		}
		if err := s.step(ctx); err != nil {
			return err
		}
		if s.updates != nil && s.updates.step(ctx, s, s.gate) {
			return nil
		}
		if now, err := os.Stat(exe); err == nil && !os.SameFile(original, now) {
			log.Info("the program was updated; restarting. Running jobs continue")
			return nil
		}
		select {
		case <-ctx.Done():
			log.Info("service stopping. Running jobs continue")
			return nil
		case <-tick.C:
		}
	}
}

func (s *service) step(ctx context.Context) error {
	s.watchNetwork()
	s.watchPreparing()
	if (s.recheck || s.d == nil) && !time.Now().Before(s.gateNext) {
		s.lookOnline(ctx)
	}
	if s.recheck && !time.Now().Before(s.gateNext) {
		if err := runner.Gate(ctx, s.backend); err != nil {
			s.closed(ctx, err)
		} else {
			s.log.Info("the network block works here, too")
			s.recheck, s.jobsOff, s.gate = false, "", nil
			s.pause()
		}
	}
	if s.d == nil && !time.Now().Before(s.gateNext) {
		store, err := dispatch.OpenStore(s.paths.StateFile())
		if err != nil {
			return err
		}
		if store.Damaged != "" {
			s.log.Error("the list of registrations was damaged, so it starts anew", "kept_as", store.Damaged)
		}
		d, err := dispatch.New(ctx, s.backend, store, dispatch.DefaultTiming, s.log)
		if err == nil {
			s.d, s.jobsOff, s.gate = d, "", nil
			s.pause()
		} else {
			s.closed(ctx, err)
		}
	}
	if b, ok := s.backend.(runner.PoolChecker); ok && s.d != nil {
		s.d.Hold(config.PoolMacOS, b.Held(config.PoolMacOS))
	}
	if s.d != nil {
		for repo, id := range s.d.Lapsed() {
			if ended, err := config.EndPublic(s.paths, repo, id); err != nil {
				s.log.Error("could not take back that a repo may be public", "repo", repo, "error", err)
			} else if ended {
				s.log.Info("a repo is private now, so it is refused if it becomes public again", "repo", repo)
			}
		}
	}
	if err := s.reload(); err != nil {
		if err.Error() != s.problem {
			s.log.Error("keeping the previous settings", "error", err)
		}
		s.problem = err.Error()
	} else {
		s.problem = ""
	}
	if s.d != nil && s.api != nil {
		s.strays.look(ctx, s.api, s.d, s.limit)
		s.token.look(ctx, s.api, s.log)
	}
	st := s.status()
	st.Ping = s.ping.step(ctx, s.paths, st.HoldsPings())
	// Running jobs matter more than the status: a full disk must not stop them.
	if err := s.write(st); err != nil {
		if err.Error() != s.unwritten {
			s.log.Error("cannot write the status", "error", err)
		}
		s.unwritten = err.Error()
	} else {
		s.unwritten = ""
	}
	return nil
}

// storageBack keeps jobs off while the drive for their files is missing. It
// returns true when that is over: what was on the drive must then be looked at as
// after a start.
func (s *service) storageBack() bool {
	b, ok := s.backend.(runner.StorageChecker)
	if !ok {
		return false
	}
	err := b.Storage()
	if err == nil {
		return s.noStorage
	}
	s.gate = fmt.Errorf("%w: %w", runner.ErrGateClosed, err)
	if s.gate.Error() != s.jobsOff {
		s.log.Error("no jobs will run", "reason", s.gate)
	}
	s.jobsOff, s.gateNext = s.gate.Error(), time.Now().Add(s.opts.GateWait)
	if s.d != nil && !s.noStorage {
		s.recheck = true
		s.pause()
	}
	s.noStorage = true
	return false
}

// lookOnline puts the check of the network block off while it could only fail.
func (s *service) lookOnline(ctx context.Context) {
	if s.opts.Online == nil {
		return
	}
	err := s.opts.Online(ctx)
	if s.unreachable = err != nil; !s.unreachable {
		return
	}
	why := fmt.Sprintf("%v: %v", runner.ErrGateClosed, err)
	if why != s.jobsOff {
		s.log.Warn("waiting before the network block can be checked", "reason", err)
	}
	s.jobsOff, s.gateNext = why, time.Now().Add(s.opts.OnlineWait)
}

// pause holds back new jobs, or no longer, for every reason there can be.
func (s *service) pause() {
	if s.d != nil {
		// Without anything to hold back, this only looks at the plan again.
		s.d.Pause(s.recheck || s.updates != nil && s.updates.held)
	}
}

// watchPreparing waits with the next check while the backend gets what it lacks, and makes
// it as soon as that has ended, whatever came of it.
func (s *service) watchPreparing() {
	b, ok := s.backend.(runner.Preparer)
	if !ok || !errors.Is(s.gate, runner.ErrPreparing) {
		return
	}
	if s.gateNext = (time.Time{}); b.Preparing() {
		s.gateNext = time.Now().Add(s.opts.GateWait)
	}
}

// closed notes why no job may start, and when to try again.
func (s *service) closed(ctx context.Context, err error) {
	if err.Error() != s.jobsOff {
		s.log.Error("no jobs will run", "reason", err)
	}
	if errors.Is(err, runner.ErrExposed) {
		// Jobs that are still running are behind the same broken block.
		var jobs map[string]runner.Job
		if b, ok := s.backend.(runner.Lister); ok && s.d == nil { // else the dispatcher notes them
			var err error
			if jobs, err = b.RunningJobs(); err != nil {
				s.log.Warn("could not list the running jobs", "error", err)
			}
		}
		if err := s.backend.DestroyAll(ctx); err != nil {
			s.log.Error("could not end the running jobs", "error", err)
		} else if len(jobs) > 0 {
			s.noteEnded(jobs)
		}
	}
	s.jobsOff, s.gate = err.Error(), err
	s.gateNext = time.Now().Add(s.opts.GateWait)
}

// noteEnded remembers why jobs ended while there was no dispatcher.
func (s *service) noteEnded(jobs map[string]runner.Job) {
	store, err := dispatch.OpenStore(s.paths.StateFile())
	if err == nil {
		err = store.NoteEnded(jobs, runner.AllEnded)
		s.endings = store.Endings()
	}
	if err != nil {
		s.log.Error("cannot save why jobs ended", "error", err)
	}
}

// watchNetwork closes the gate when this machine joins another network, gets
// other addresses or another router: what was proven may not hold there.
func (s *service) watchNetwork() {
	now := s.opts.Network()
	if now == s.network {
		return
	}
	s.network = now
	s.gateNext = time.Now().Add(s.opts.Settle)
	if s.d == nil {
		return
	}
	s.log.Info("the network changed; checking the block again before new jobs start")
	s.recheck = true
	s.jobsOff = fmt.Sprintf("%v: the network changed, so the block is checked again", runner.ErrGateClosed)
	s.pause()
}

// reload applies the files if they changed. Until the gate is open there is
// nothing to apply them to, and nothing is registered with GitHub.
func (s *service) reload() error {
	set, err := config.Load(s.paths)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("not set up yet; run `%s setup`", app.Name)
	}
	if err != nil {
		return err
	}
	s.set = set
	hw, err := config.DetectHardware()
	if err != nil {
		return err
	}
	s.limit = set.JobLimit(hw)
	cred, err := credential.Load(s.paths)
	if err != nil {
		return err
	}
	if s.d == nil {
		return nil
	}
	if f := cred.Fingerprint(); f != s.print {
		s.print = f
		s.epoch++
	}
	raw, err := json.Marshal(set)
	if err != nil {
		return err
	}
	revision := fmt.Sprint(s.epoch, s.limit, string(raw), set.Public)
	if revision == s.revision && s.leftOut == "" {
		return nil
	}
	pools, leftOut := s.ready(set.Pools())
	if revision == s.revision && leftOut == s.leftOut {
		return nil
	}
	plan, setup, err := plans(set, hw, s.limit, pools)
	if err != nil {
		return err
	}
	provider, api := Provider(set, cred, s.log)
	plan.Provider = provider
	plan.Revision = fmt.Sprint(s.epoch, set.Label, set.PoolLabel(config.PoolMacOS), set.Dispatch, set.Machine)
	// First the backend: nothing may be registered for a repo it refuses.
	if err := s.backend.Configure(setup); err != nil {
		return err
	}
	s.d.Apply(plan)
	s.revision, s.api = revision, api
	if leftOut != "" && leftOut != s.leftOut {
		s.log.Warn("some jobs will not run", "reason", leftOut)
	}
	s.leftOut = leftOut
	s.strays, s.token = strays{label: set.PoolLabel}, newTokenCheck()
	s.log.Info("settings applied", "repos", len(plan.Targets), "limit", s.limit)
	return nil
}

// plans turns the settings into what the dispatcher and the backend need for
// jobs of the given pools.
func plans(set config.Settings, hw config.Hardware, limit int, pools []string) (dispatch.Plan, runner.Setup, error) {
	usual := runner.Size{CPUs: set.JobCPUs, MemoryMB: set.JobMemoryMB}
	plan := dispatch.Plan{Options: options(set, ""), Limit: limit, Prompt: set.Caches(), Usual: usual, Public: set.Public,
		Named: func(pool string) dispatch.Options { return options(set, pool) }}
	plan.CPUs, plan.MemoryMB = hw.Budget()
	setup := runner.Setup{
		Limit: limit, CPUs: set.JobCPUs, MemoryMB: set.JobMemoryMB,
		Prestart: set.Prestart == config.PrestartAuto, Cache: set.Caches(), KeepRunner: set.KeepsRunner(), Targets: set.Repos,
	}
	for _, name := range set.Repos {
		t, err := config.ParseTarget(name)
		if err != nil {
			return plan, setup, err
		}
		for _, pool := range pools {
			plan.Targets = append(plan.Targets, t.In(pool))
		}
	}
	if len(set.Sizes) > 0 {
		plan.KeepRoom = true
		plan.Pools = map[string]dispatch.Pool{"": {Options: plan.Options, CPUs: usual.CPUs, MemoryMB: usual.MemoryMB}}
		for name, size := range set.Sizes {
			plan.Pools[name] = dispatch.Pool{Options: options(set, name), CPUs: size.CPUs, MemoryMB: size.MemoryMB}
		}
	}
	if m := set.Mac; m != nil {
		// Both, whatever is ready: unregistering a kind needs its name at GitHub.
		plan.Pools = map[string]dispatch.Pool{
			"":               {Options: options(set, ""), CPUs: set.JobCPUs, MemoryMB: set.JobMemoryMB},
			config.PoolMacOS: {Options: options(set, config.PoolMacOS), CPUs: m.CPUs, MemoryMB: m.MemoryMB, Max: config.MacOSLimit},
		}
		if slices.Contains(pools, config.PoolMacOS) {
			setup.Pools = map[string]runner.Size{config.PoolMacOS: {CPUs: m.CPUs, MemoryMB: m.MemoryMB}}
		}
	}
	return plan, setup, nil
}

// ready returns the kinds of jobs that the backend can run, and says why it
// cannot run the others. It is asked again only about settings that are new or
// lacked a kind: an image is gone for a moment while a newer one replaces it.
func (s *service) ready(pools []string) (out []string, why string) {
	b, ok := s.backend.(runner.PoolChecker)
	if !ok {
		return pools, ""
	}
	var reasons []string
	for _, pool := range pools {
		if err := b.PoolReady(pool); err != nil {
			reasons = append(reasons, err.Error())
			continue
		}
		out = append(out, pool)
	}
	return out, strings.Join(reasons, "; ")
}

func (s *service) saving() bool {
	k, ok := s.backend.(runner.Keeper)
	return ok && k.Saving()
}

func (s *service) refused() []string {
	if k, ok := s.backend.(runner.Keeper); ok {
		return k.Refused()
	}
	return nil
}

// starting replaces the status from before this start, which would say that jobs can
// run until the first check of the network block ends. It keeps what may still be
// going on, for commands that must not interrupt that.
func (s *service) starting() {
	s.started = time.Now()
	s.jobsOff = fmt.Sprintf("%v: the service has just started, so the network block is checked first", runner.ErrGateClosed)
	old, err := readFile(s.paths)
	var hints []string
	if err != nil {
		old = Status{}
		hints = []string{"the status from before this start could not be read, so a job that is not shown may still be running"}
	}
	s.endings = dispatch.RecentEndings(old.Endings) // until the dispatcher runs, which has its own list
	st := Status{Hints: hints, Endings: s.endings, Version: app.Version, Updated: time.Now(), Started: s.started, Starting: true, JobsOff: s.jobsOff, Limit: old.Limit, Runners: old.Runners, Saving: old.Saving}
	if u, err := config.PingURL(s.paths); err != nil || !u.Empty() {
		st.Ping = &Ping{} // on, but none sent since this start
	}
	// Not worth a wait for a busy disk: the next one follows after the check.
	if err := config.WriteJSONUnsynced(statusFile(s.paths), st); err != nil {
		s.log.Error("cannot write the status", "error", err)
	}
}

// status describes the present, except for pings.
func (s *service) status() Status {
	st := Status{Version: app.Version, Started: s.started, Isolation: s.backend.Name(), JobsOff: s.jobsOff, Problem: s.problem, Saving: s.saving(), Refused: s.refused(), Limit: s.limit, Hints: s.strays.hints()}
	if s.leftOut != "" {
		st.Hints = append([]string{s.leftOut}, st.Hints...)
	}
	if s.set.PublicProblem != "" {
		st.Hints = append([]string{s.set.PublicProblem}, st.Hints...)
	}
	if s.d != nil {
		st.Targets, st.Runners = s.d.Status()
		s.endings = s.d.Endings()
		st.Hints = append(slices.Clone(st.Hints), s.d.Hints()...)
	}
	if b, ok := s.backend.(runner.BlockChecker); ok && st.JobsOff == "" && s.d != nil {
		if err := b.Blocked(context.Background()); err != nil {
			st.JobsOff = fmt.Sprintf("%v: %v", runner.ErrGateClosed, err)
		}
	}
	st.Endings = dispatch.RecentEndings(s.endings)
	if s.api != nil {
		st.TokenExpires, st.TokenRefused = s.api.TokenExpires(), s.token.refused
	}
	return st
}

func (s *service) write(st Status) error {
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	// Some machines keep this on an SD card: write only news, or a sign of life
	// now and then.
	if string(raw) == s.written && time.Since(s.at) < time.Minute {
		return nil
	}
	s.written, s.at = string(raw), time.Now()
	st.Updated = s.at
	return config.WriteJSON(statusFile(s.paths), st)
}
