package service

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/release"
	"github.com/RamonEspinosa/homerun/internal/runner"
	"github.com/RamonEspinosa/homerun/internal/update"
)

// UpdateTiming holds the waits for updates; DefaultUpdateTiming is right outside
// tests. All of it is measured with the clock that never jumps.
type UpdateTiming struct {
	First   time.Duration // from the start to the first look
	Every   time.Duration // between looks
	Retry   time.Duration // after a failure
	Patient time.Duration // how long to wait for a moment without jobs before holding back new ones
	Quiet   time.Duration // how long no job must have come before a switch
	Prove   time.Duration // how long a new version may take until jobs can run, not counting time without internet
	Hang    time.Duration // a new version whose main loop does nothing for this long is ended
	Alive   time.Duration // enough of a proof if jobs were off before, too
}

var DefaultUpdateTiming = UpdateTiming{
	First: 5 * time.Minute, Every: 6 * time.Hour, Retry: time.Hour, Patient: 24 * time.Hour, Quiet: 5 * time.Second,
	Prove: 15 * time.Minute, Hang: time.Hour, Alive: time.Minute,
}

// updates is the service's part in updating itself: it looks and downloads in
// the background, and switches when no job runs.
type updates struct {
	*update.Updater
	t   UpdateTiming
	log *slog.Logger
	wg  sync.WaitGroup

	trial   bool // this process is a new version that has to prove itself
	started time.Time
	offline time.Duration // time without internet since then
	last    time.Time     // of the last step
	beat    atomic.Int64  // the same, as time since started, for another goroutine
	proven  chan struct{}

	mu      sync.Mutex
	working bool // in the background
	next    time.Time
	// prepareAt is the next try to get the runner for a newer image.
	prepareAt time.Time

	paused time.Time // no switch before this, after one failed

	since time.Time // when something began to wait for a quiet moment
	held  bool      // new jobs are held back
	quiet time.Time // since when there is no job and new ones are held back
}

func newUpdates(u *update.Updater, t UpdateTiming, log *slog.Logger) *updates {
	now := time.Now()
	return &updates{Updater: u, t: t, log: log, started: now, last: now, next: now.Add(t.First), proven: make(chan struct{})}
}

// begin returns true if the service must restart, with the version before.
func (x *updates) begin(end func()) (bool, error) {
	restart, err := x.Begin()
	if restart {
		if err == nil {
			x.log.Warn("the last update was taken back; restarting with the version before")
		}
		return true, err
	}
	s, err2 := x.State()
	if err := errors.Join(err, err2); err != nil {
		// Such as a full disk. Jobs matter more than counting the starts.
		x.log.Error("cannot follow the last update", "error", err)
	}
	if s.Trial == nil {
		if err := x.Tidy(); err != nil && !errors.Is(err, update.ErrBusy) {
			x.log.Error("cannot tidy up after updates", "error", err)
		}
		return false, nil
	}
	x.trial = true
	x.log.Info("trying an update", "versions", s.Trial.What(), "start", s.Trial.Starts)
	go func() {
		tick := time.NewTicker(x.t.Hang / 4)
		defer tick.Stop()
		for {
			select {
			case <-x.proven:
				return
			case <-tick.C:
			}
			if time.Since(x.started)-time.Duration(x.beat.Load()) > x.t.Hang && x.Back("it hung", true) == nil {
				end()
				return
			}
		}
	}()
	return false, nil
}

// State is what the state file says now.
func (x *updates) State() (update.State, error) { return update.Read(x.Paths) }

// step returns true if files were replaced and the service must restart.
func (x *updates) step(ctx context.Context, s *service, gate error) (restart bool) {
	now := time.Now()
	passed := now.Sub(x.last)
	x.last = now
	x.beat.Store(int64(now.Sub(x.started)))
	st, err := x.State()
	if err != nil {
		return false
	}
	if x.trial {
		return x.judge(st, s, gate, passed)
	}
	if st.Trial != nil { // a command did it, and has not replaced the program
		return true
	}
	if release.Closed() != nil {
		return false
	}
	auto := s.set.Updates == config.UpdatesAuto
	x.background(ctx, st, s, auto)

	program, img := x.Ready(st, false)
	download := x.wantsRoom(st)
	prepare := x.WantsRunner(st)
	if !program && !img && !download && !prepare || !auto && !st.Now || x.isPaused() {
		x.since = time.Time{}
		x.hold(s, false)
		return false
	}
	if x.since.IsZero() {
		x.since = now
	}
	hurry := now.Sub(x.since) > x.t.Patient
	if x.busy() { // new jobs may start during a download
		x.hold(s, false)
		return false
	}
	if download { // only a machine that is never free needs more than to wait
		x.hold(s, hurry)
		return false
	}
	if !program && !img { // jobs never wait for the runner of an image that is not in use
		x.hold(s, false)
		return false
	}
	if !x.isQuiet(s, st.Now || hurry) {
		return false
	}
	err = x.Switch(ctx, s.d == nil || s.problem != "", false)
	if err != nil {
		if !errors.Is(err, update.ErrBusy) {
			x.log.Error("could not switch to the new version", "error", err)
			x.mu.Lock()
			x.paused = now.Add(x.t.Retry)
			x.mu.Unlock()
		}
		x.hold(s, false)
		return false
	}
	if st, err := x.State(); err != nil || st.Trial == nil {
		return false // it needs root after all
	}
	x.log.Info("switched to a new version; restarting")
	return true
}

// judge decides whether this process, a new version, works.
func (x *updates) judge(st update.State, s *service, gate error, passed time.Duration) (restart bool) {
	if s.unreachable {
		x.offline += passed
	}
	t := time.Since(x.started) - x.offline
	why := ""
	switch {
	case st.Trial == nil: // a command confirmed it
	case s.d != nil && s.revision != "" && s.problem == "" && !s.recheck,
		// Without a runner, the only image that works may be the one before.
		st.Trial.Off && t > x.t.Alive && !errors.Is(gate, runner.ErrUnprepared):
		if err := x.Confirm(); err != nil {
			return false // again in the next step
		}
		x.log.Info("the update works", "versions", st.Trial.What())
	case errors.Is(gate, runner.ErrExposed):
		why = gate.Error()
	case t > x.t.Prove:
		if why = s.jobsOff; why == "" {
			why = "it was not ready for jobs in time: " + s.problem
		}
	default:
		return false
	}
	if why != "" {
		if err := x.Back(why, true); err != nil {
			x.log.Error("cannot take the update back yet", "error", err)
			return false
		}
		x.log.Error("the update was taken back; restarting with the version before", "reason", why)
		restart = true
	}
	x.trial = false
	close(x.proven)
	return restart
}

// wantsRoom reports whether an image waits to be downloaded.
func (x *updates) wantsRoom(st update.State) bool {
	return st.Image != nil && !st.Image.Ready && st.Usable()
}

func (x *updates) busy() bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.working
}

func (x *updates) isPaused() bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return time.Now().Before(x.paused)
}

// background looks for updates and downloads them, one thing at a time.
func (x *updates) background(ctx context.Context, st update.State, s *service, auto bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.working || !auto && !st.Now || s.unreachable {
		return
	}
	var do func() error
	looks := false
	switch {
	case auto && !time.Now().Before(x.next):
		looks = true
		x.next = time.Now().Add(x.t.Every + rand.N(x.t.Every/4+1)) // not all machines at once
		do = func() error {
			if _, err := x.Look(ctx, false); err != nil {
				return err
			}
			return x.GetProgram(ctx)
		}
	case x.wantsRoom(st) && !time.Now().Before(x.paused) && x.room(s):
		do = func() error {
			if k, ok := s.backend.(runner.Keeper); ok { // caches must not keep a machine from updating
				k.MakeRoom(x.Missing(st))
			}
			return x.GetImage(ctx, nil)
		}
	case x.WantsRunner(st) && !time.Now().Before(x.prepareAt):
		b, ok := s.backend.(runner.ImagePreparer)
		if !ok {
			return
		}
		patient := x.since.IsZero() || time.Since(x.since) <= x.t.Patient
		x.prepareAt = time.Now().Add(x.t.Retry)
		do = func() error {
			var wait error
			err := x.GetRunner(func(dir string) (bool, error) {
				err := b.PrepareImage(ctx, dir, patient)
				if errors.Is(err, runner.ErrNotNow) && patient {
					wait = err // for a job's end, so status need not name it
					return false, nil
				}
				return errors.Is(err, runner.ErrUnfit), err
			})
			// Its failures concern nothing else, so other updates do not wait for them.
			if wait != nil || errors.Is(err, update.ErrBusy) {
				x.mu.Lock()
				x.prepareAt = time.Now().Add(x.t.Quiet)
				x.mu.Unlock()
			} else if err != nil && ctx.Err() == nil {
				x.log.Warn("no newer VM image yet", "reason", err)
			}
			return nil
		}
	default:
		return
	}
	x.working = true
	x.wg.Go(func() {
		err := do()
		x.mu.Lock()
		defer x.mu.Unlock()
		x.working = false
		if errors.Is(err, update.ErrBusy) { // `homerun update` does the same just now
			x.paused = time.Now().Add(x.t.Quiet)
			if looks {
				x.next = time.Now().Add(12 * x.t.Quiet)
			}
			return
		}
		if err != nil && ctx.Err() == nil {
			x.log.Warn("no update", "reason", err)
			x.next = time.Now().Add(x.t.Retry)
			x.paused = x.next
		}
	})
}

func (x *updates) room(s *service) bool {
	if s.saving() { // it has counted on the space, too
		return false
	}
	jobs := 0
	if s.d != nil {
		_, runners := s.d.Status()
		jobs = len(runners)
	}
	return update.Room(x.Paths, jobs)
}

// isQuiet reports that no job runs and none can start, and that the cache of the
// last one is saved: a restart would drop it. While it waits, new jobs are held
// back only if hurry is set or nothing goes on anyway.
func (x *updates) isQuiet(s *service, hurry bool) bool {
	saving := s.saving()
	if s.d == nil {
		return !saving
	}
	_, runners := s.d.Status()
	x.hold(s, hurry || len(runners) == 0 && !saving)
	if len(runners) > 0 || saving {
		x.quiet = time.Time{}
		return false
	}
	if x.quiet.IsZero() {
		x.quiet = time.Now()
	}
	return time.Since(x.quiet) >= x.t.Quiet
}

func (x *updates) hold(s *service, on bool) {
	if !on {
		x.quiet = time.Time{}
	}
	if x.held != on {
		x.held = on
		s.pause()
	}
}
