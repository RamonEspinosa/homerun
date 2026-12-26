//go:build linux

package firecracker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/cache"
	"github.com/RamonEspinosa/homerun/internal/disk"
	"github.com/RamonEspinosa/homerun/internal/ghrunner"
	"github.com/RamonEspinosa/homerun/internal/image"
	"github.com/RamonEspinosa/homerun/internal/runner"
)

// runnerFeature is the guest's name for being able to take a runner from a disk.
const runnerFeature = "runner_disk"

// runnerFile is the disk's name in a VM's folder. The jail links only the names it
// knows, but shows the whole folder as "box".
const runnerFile = "box/runner.img"

// runnerTimes are the waits for keeping GitHub's runner current.
type runnerTimes struct {
	Step    time.Duration // between looks at what there is to do
	Every   time.Duration // between questions to GitHub
	Retry   time.Duration // after one failed
	Hurry   time.Duration // the same, while GitHub refuses the present runner
	Settle  time.Duration // how old a release must be: a bad one is withdrawn by then
	Patient time.Duration // how long to wait for a moment without jobs
	Leave   time.Duration // how long a version that did not work is left alone
	Report  time.Duration // from a runner's end until it counts as having had no job
	Make    time.Duration // for making a disk on a slow machine
	First   time.Duration // the longest for the first runner: the service waits for it
	Again   time.Duration // between tries to get the first one, unless what came was wrong
}

var defaultRunnerTimes = runnerTimes{Step: 10 * time.Second, Every: 12 * time.Hour, Retry: time.Hour, Hurry: 10 * time.Minute,
	Settle: 3 * 24 * time.Hour, Patient: 24 * time.Hour, Leave: ghrunner.Rest, Report: time.Minute, Make: time.Hour,
	First: 30 * time.Minute, Again: 5 * time.Minute}

// trial is a runner that GitHub was asked for, until it is gone.
type trial struct {
	version string
	passed  bool // GitHub said that its job passed
	heard   bool // GitHub reported a job for it, or may not have said so, as with polling
	refused bool // it said that GitHub turned it away as too old
}

// ownRunner is the version of the runner in the image, or "" for an image without one.
func ownRunner(f Files) string { return f.Image.RunnerVersion }

// pick chooses the runner for a new job VM, or for a waiting one that is looked at
// again. Until a job has passed with a new one, it only gets jobs while it has the turn,
// see ghrunner.Turns, and only one at a time. Callers hold mu.
func (b *Backend) pick(img image.Image, but *vm) (string, *ghrunner.Runner) {
	if b.o.Runners == nil || b.unable[img.ImageVersion] {
		return img.RunnerVersion, nil
	}
	st := b.runners
	version, r := st.Best(img.RunnerVersion)
	stopped := b.setup != nil && !b.setup.KeepRunner
	if n := st.Next; n != nil && !stopped && ghrunner.Newer(n.Version, version) && n.New(time.Now(), b.runnerTimes.Leave) {
		h := b.holder
		// A VM that only waits must not keep the place from a job: all of them may ask for
		// another size than it has.
		gives := h != nil && h.idle && (but == nil || !but.idle)
		if h == nil || h == but || gives || h.RunnerVersion != n.Version {
			return n.Version, n
		}
	}
	return version, r
}

// jobRunner is pick for a VM that is about to boot. A disk that is damaged is forgotten,
// and found again later.
func (b *Backend) jobRunner(img image.Image, v *vm) *ghrunner.Runner {
	for range 3 {
		b.mu.Lock()
		version, r := b.pick(img, v)
		v.RunnerVersion = version
		if n := b.runners.Next; n != nil && r == n {
			b.holder = v // before anything else can pick
		} else if b.holder == v {
			b.holder = nil
		}
		b.mu.Unlock()
		if r == nil {
			return nil
		}
		err := b.o.Runners.Usable(r)
		if err == nil {
			return r
		}
		b.o.Log.Error("a newer runner cannot be used, so it is fetched again", "version", r.Version, "error", err)
		b.changeRunners(func(s *ghrunner.State) {
			if s.Good != nil && s.Good.Version == r.Version {
				s.Good = nil
			}
			if s.Next != nil && s.Next.Version == r.Version {
				s.Next = nil
			}
		})
	}
	return nil
}

// changeRunners edits what is known about runners. A full disk must not stop jobs.
func (b *Backend) changeRunners(f func(*ghrunner.State)) {
	b.runnersMu.Lock()
	defer b.runnersMu.Unlock()
	if err := b.o.Runners.Change(f); err != nil {
		b.o.Log.Error("cannot note what is known about GitHub's runner", "error", err)
	}
	st := b.o.Runners.Read()
	b.mu.Lock()
	b.runners = st
	b.mu.Unlock()
}

// canTake notes whether the guest of an image takes a runner from a disk.
func (b *Backend) canTake(img image.Image, features []string) bool {
	ok := slices.Contains(features, runnerFeature)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.unable == nil {
		b.unable = map[string]bool{}
	}
	b.unable[img.ImageVersion] = !ok
	return ok
}

// watchRunner begins to follow a runner of a version that this backend chose.
func (b *Backend) watchRunner(name string, t *trial) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.o.Runners != nil && t.version != "" {
		b.trials[name] = t
	}
}

// runnerHeard notes GitHub's word that a runner has a job.
func (b *Backend) runnerHeard(name string) { // callers hold mu
	if t := b.trials[name]; t != nil {
		t.heard = true
	}
}

// runnerDid notes GitHub's result of a runner's job. One that passed counts at once.
func (b *Backend) runnerDid(name, result string) {
	b.mu.Lock()
	t := b.trials[name]
	if t != nil {
		t.heard = true
	}
	if t == nil || t.passed || result != "succeeded" {
		b.mu.Unlock()
		return
	}
	t.passed = true
	b.mu.Unlock()
	b.wg.Go(func() { b.turn(t.version, true) })
}

// runnerGone judges a runner whose VM is gone, once GitHub had time to say what came of
// it. Without a job that passed it is a miss for its version, whatever the reason: it
// did not start, was refused, took no job until it was removed, or its job failed.
func (b *Backend) runnerGone(name string) { // callers hold mu
	t := b.trials[name]
	if t == nil || b.ctx.Err() != nil {
		return
	}
	b.wg.Go(func() {
		select {
		case <-b.ctx.Done():
			return
		case <-time.After(b.runnerTimes.Report):
		}
		b.mu.Lock()
		delete(b.trials, name)
		passed, refused := t.passed, t.refused && !t.heard // a job can claim that, too
		b.mu.Unlock()
		if refused {
			b.changeRunners(func(s *ghrunner.State) { s.Refused = t.version })
			select {
			case b.pokeRunners <- struct{}{}:
			default:
			}
		}
		if !passed {
			b.turn(t.version, false)
		}
	})
}

// turn tells the rule about a runner. It changes nothing without a new version.
func (b *Backend) turn(version string, passed bool) {
	b.mu.Lock()
	next := b.runners.Next
	b.mu.Unlock()
	if next == nil {
		return
	}
	won, before, after := false, false, false
	b.changeRunners(func(s *ghrunner.State) {
		n := s.Next
		if n == nil || n.Version != next.Version {
			return
		}
		now := time.Now()
		before = n.New(now, b.runnerTimes.Leave)
		won = n.Gone(version == n.Version, passed, now, b.runnerTimes.Leave)
		if after = n.New(now, b.runnerTimes.Leave); won {
			n.Turns = ghrunner.Turns{}
			s.Good, s.Next, s.Refused, s.Withdrawn = n, nil, "", ""
		}
	})
	switch {
	case won:
		b.o.Log.Info("a job passed with GitHub's newer runner, so all jobs get it now", "version", next.Version)
	case before && !after:
		b.o.Log.Warn("no job passed with GitHub's newer runner, so the one before is used for now", "version", next.Version)
	case !before && after:
		b.o.Log.Warn("no job passed with the runner before either, so the newer one has another turn", "version", next.Version)
	default:
		return
	}
	b.wake()
}

// dismiss puts a version aside that does not start in a VM of ours.
func (b *Backend) dismiss(version, why string) {
	b.o.Log.Error("GitHub's newer runner does not work here, so the one before stays", "version", version, "reason", why)
	b.changeRunners(func(s *ghrunner.State) {
		if s.Bad == nil {
			s.Bad = map[string]time.Time{}
		}
		s.Bad[version] = time.Now().Add(b.runnerTimes.Leave)
		s.Problem = fmt.Sprintf("version %s did not work here, so the one before stays: %s", version, why)
	})
	b.wake()
}

// refusedRunner is what a person reads when GitHub turned a runner away as too old.
func (b *Backend) refusedRunner(v *vm) error { // callers hold v.mu
	b.mu.Lock()
	if t := b.trials[v.Runner]; t != nil {
		t.refused = true
	}
	keep := b.setup != nil && b.setup.KeepRunner && b.o.Runners != nil && !b.unable[v.imageVersion]
	b.mu.Unlock()
	if !keep {
		return fmt.Errorf("%w. In the folder you cloned, run `git pull`, image/build.sh and then `%s setup`. With an image from that, and the setting runner_updates on auto, this does not happen again", runner.ErrRefused, app.Name)
	}
	return fmt.Errorf("%w. %s is fetching the newest one, and tries again by itself", runner.ErrRefused, app.Name)
}

// keepRunners looks for newer runners as long as the backend is open. It starts nothing
// while a job is about to, and never holds one back.
func (b *Backend) keepRunners() {
	if b.o.Runners == nil {
		return
	}
	b.keeping.Do(func() {
		b.wg.Go(func() {
			var since time.Time // when a newer one began to wait for a quiet moment
			for {
				select {
				case <-b.ctx.Done():
					return
				case <-b.pokeRunners:
				case <-time.After(b.runnerTimes.Step):
				}
				b.stepRunners(&since)
			}
		})
	})
}

// noJobYet is for people.
const noJobYet = "no job has passed with it yet. It gets jobs in turns with the one before"

func (b *Backend) stepRunners(since *time.Time) {
	b.mu.Lock()
	on := b.setup != nil && b.proven
	keep := on && b.setup.KeepRunner
	st := b.runners
	b.mu.Unlock()
	if !on {
		return
	}
	files, err := b.o.Files()
	if err != nil {
		return // no job can start either, and status says why
	}
	if files.Image.Runner != nil && st.Good == nil {
		// It was damaged or withdrawn, or setup has just installed such an image. This is
		// no update, so it does not matter whether those are on.
		if err := b.Prepare(b.ctx); err != nil && b.ctx.Err() == nil && err.Error() != b.lacking {
			b.o.Log.Error("no job can start without GitHub's runner", "reason", err)
			b.lacking = err.Error()
		} else if err == nil {
			b.lacking = ""
			b.wake()
		}
		return
	}
	if !keep {
		return
	}
	b.mu.Lock()
	unable, known := b.unable[files.Image.ImageVersion]
	b.mu.Unlock()
	if !known {
		return // the first VM will show it
	}
	if name := map[bool]string{true: files.Image.ImageVersion}[unable]; name != st.Unable {
		b.changeRunners(func(s *ghrunner.State) { s.Unable = name })
	}
	if unable {
		return
	}
	own := ownRunner(files)
	if g := st.Good; g != nil && !ghrunner.Newer(g.Version, own) { // a newer image came
		b.changeRunners(func(s *ghrunner.State) { s.Good = nil })
	}
	version, _ := st.Best(own)
	hurry := st.Withdrawn != "" || st.Refused != "" && !ghrunner.Newer(version, st.Refused)
	if b.askDue(st, hurry) {
		st = b.askNewest()
		version, _ = st.Best(own)
	}
	n := st.Newest
	if n == nil || !ghrunner.Newer(n.Version, version) {
		*since = time.Time{}
		if n != nil && st.Withdrawn != "" { // the image's own is as new
			b.changeRunners(func(s *ghrunner.State) { s.Withdrawn = "" })
		}
		b.behind(st, "")
		return
	}
	until, bad := st.Bad[n.Version]
	bad = bad && time.Until(until) <= b.runnerTimes.Leave // else the clock was wrong then
	settled := time.Since(n.Published) >= b.runnerTimes.Settle
	if st.Next != nil && !ghrunner.Newer(n.Version, st.Next.Version) {
		*since = time.Time{}
		b.behind(st, noJobYet)
		return
	}
	if !hurry && !settled {
		return
	}
	if bad && (!hurry || time.Until(until) > b.runnerTimes.Leave-b.runnerTimes.Retry) { // or it failed a moment ago
		b.behind(st, "it did not work here, and is tried again later")
		return
	}
	if since.IsZero() {
		*since = time.Now()
	}
	patient := !hurry && time.Since(*since) <= b.runnerTimes.Patient
	ctx, done, why := b.makeTime(patient, false)
	b.behind(st, why)
	if why != "" {
		return
	}
	defer done()
	if b.ctx.Err() == nil && !time.Now().Before(b.makeAfter) {
		b.getRunner(ctx, *n)
	}
}

// behind notes since when a newer runner is not in use, and why: status tells if that
// goes on. "" with nothing newer ends it.
func (b *Backend) behind(st ghrunner.State, why string) {
	newer := st.Newest != nil && *st.Newest != (ghrunner.Release{})
	if f, err := b.o.Files(); err == nil && newer {
		version, _ := st.Best(ownRunner(f))
		newer = ghrunner.Newer(st.Newest.Version, version)
	}
	if newer == !st.Behind.IsZero() && st.Waits == why {
		return
	}
	b.changeRunners(func(s *ghrunner.State) {
		s.Waits = why
		if !newer {
			s.Behind, s.Waits = time.Time{}, ""
		} else if s.Behind.IsZero() {
			s.Behind = time.Now()
		}
	})
}

// askDue reports whether GitHub should be asked now. A clock that was set back must not
// put that off for ever.
func (b *Backend) askDue(st ghrunner.State, hurry bool) bool {
	wait := b.runnerTimes.Retry
	switch {
	case hurry:
		wait = b.runnerTimes.Hurry
	case !st.Checked.Before(st.Tried): // the last one was answered
		wait = b.runnerTimes.Every + b.jitter // not all machines at once
	}
	since := time.Since(st.Tried)
	return since < 0 || since >= wait
}

func (b *Backend) askNewest() ghrunner.State {
	n, err := b.latest(b.ctx)
	gone := ""
	if err == nil {
		gone = b.goneRunner(n)
	}
	if b.ctx.Err() != nil {
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.runners
	}
	b.jitter = rand.N(b.runnerTimes.Every/4 + 1)
	if err != nil {
		b.o.Log.Warn("could not ask for GitHub's newest runner", "error", err)
	}
	b.changeRunners(func(s *ghrunner.State) {
		s.Tried = time.Now()
		if err != nil {
			s.Problem = err.Error()
			return
		}
		s.Checked, s.Newest = s.Tried, &n
		if gone != "" && s.Next != nil && s.Next.Version == gone {
			s.Next = nil
		} else if gone != "" {
			s.Good, s.Withdrawn = nil, gone
		}
		if !ghrunner.Newer(n.Version, s.Refused) { // so that was not the reason
			s.Refused = ""
		}
		if len(s.Bad) == 0 {
			s.Problem = ""
		}
	})
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.runners
}

// goneRunner names a runner in use that GitHub withdrew: what it calls newest is older,
// and the version itself is gone.
func (b *Backend) goneRunner(n ghrunner.Release) string {
	b.mu.Lock()
	st := b.runners
	b.mu.Unlock()
	first := ""
	if f, err := b.o.Files(); err == nil && f.Image.Runner != nil {
		first = f.Image.Runner.Version // nothing else is there to take its place
	}
	for _, r := range []*ghrunner.Runner{st.Next, st.Good} {
		if r == nil || r.Version == first || r.Version == st.Withdrawn || !ghrunner.Newer(r.Version, n.Version) {
			continue
		}
		gone, err := b.withdrawn(b.ctx, r.Version)
		if err != nil {
			b.o.Log.Warn("could not ask whether GitHub's runner was withdrawn", "version", r.Version, "error", err)
		} else if gone {
			b.o.Log.Warn("GitHub withdrew a version of its runner, so no job gets it any more", "version", r.Version)
			return r.Version
		}
	}
	return ""
}

// makeTime says why a runner cannot be made now, or "" and a context for it. Jobs come
// first: while patient, it waits until none runs, and one that then needs the memory
// ends the context. A waiting VM gives way, or its memory could be missing for ever. No
// new one is started before done. first is for a runner without which no job can start.
func (b *Backend) makeTime(patient, first bool) (ctx context.Context, done func(), why string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, v := range b.vms {
		if v.Runner != "" && patient {
			return nil, nil, "jobs run all the time"
		}
	}
	if b.booting != nil {
		return nil, nil, "a VM starts"
	}
	if b.making {
		return nil, nil, "another runner is being made"
	}
	if !first && time.Now().Before(b.makeAfter) {
		return nil, nil, "the last try failed" // Problem says why
	}
	if v := b.waiting; v != nil && b.memoryFor(checkMemoryMB) != "" {
		b.waiting = nil
		b.mu.Unlock()
		b.drop(v)
		b.mu.Lock()
	}
	if why := b.memoryFor(checkMemoryMB); why != "" {
		b.notUntil = time.Time{}
		return nil, nil, why
	}
	ctx, cancel := context.WithCancel(b.ctx)
	b.making = true
	if !first { // turning updates off does not end that one
		b.abort = cancel
	}
	if patient {
		b.stopMaking = cancel
	}
	return ctx, func() {
		cancel()
		b.mu.Lock()
		b.making, b.stopMaking, b.abort = false, nil, nil
		b.mu.Unlock()
		b.wake()
	}, ""
}

// errNoRunner keeps a job from a VM that has no runner for it.
var errNoRunner = fmt.Errorf("%w, so no job can start", runner.ErrUnprepared)

// Prepare implements runner.Preparer: an image without a runner needs one that was
// tried in a VM of ours. The image says which, and what its checksum is. If one is here
// that is older than that, it stays until the other works, and no failure closes the gate.
func (b *Backend) Prepare(ctx context.Context) error {
	files, err := b.o.Files()
	if err != nil || files.Image.Runner == nil {
		return err
	}
	if b.o.Runners == nil {
		return errors.New("there is no place to keep it")
	}
	// The service waits for all of it, also for another process that is at it.
	ctx, cancel := context.WithTimeout(ctx, b.runnerTimes.First)
	defer cancel()
	unlock, err := b.o.Runners.Lock(ctx)
	if err != nil {
		return fmt.Errorf("waiting for another process that makes a runner: %w", err)
	}
	defer unlock()
	st := b.o.Runners.Read() // another process may have got it
	b.mu.Lock()
	b.runners = st
	b.mu.Unlock()
	have := st.Good != nil && b.o.Runners.Usable(st.Good) == nil
	if have && !ghrunner.Newer(files.Image.Runner.Version, st.Good.Version) {
		return nil
	}
	err = b.firstRunner(ctx, *files.Image.Runner, have)
	if err == nil {
		return nil
	}
	if text := err.Error(); text != st.Problem && b.ctx.Err() == nil {
		b.changeRunners(func(s *ghrunner.State) {
			if s.Problem = text; !have {
				s.Good = nil // it is damaged
			}
		})
	}
	if have {
		b.o.Log.Warn("could not get the runner that the VM image names, so the one before stays", "version", st.Good.Version, "reason", err)
		return nil
	}
	return err
}

// firstRunner gets the runner that an image names. have means that there is another one.
func (b *Backend) firstRunner(ctx context.Context, first image.Runner, have bool) error {
	n, err := ghrunner.First(first)
	if err != nil {
		return err
	}
	if time.Now().Before(b.firstAfter) {
		return b.firstErr
	}
	b.mu.Lock()
	proven := b.proven
	b.mu.Unlock()
	if !proven {
		return errors.New("the network block was not checked, so it is not tried")
	}
	work, done, why := b.makeTime(false, true)
	if why != "" {
		return errors.New("it cannot be tried in a VM now: " + why)
	}
	defer done()
	work, cancel := context.WithCancel(work) // it ends with the backend, and with ctx
	defer cancel()
	defer context.AfterFunc(ctx, cancel)()
	b.o.Log.Info("getting GitHub's runner, which the VM image does not contain", "version", n.Version)
	r, err := b.makeRunner(work, n)
	if errors.Is(err, ghrunner.ErrGone) && !have {
		r, err = b.newestInstead(work, n.Version)
	}
	if err != nil {
		if ctx.Err() != nil { // else the reason would only be that something was canceled
			err = fmt.Errorf("getting GitHub's runner %s took too long, or was stopped: %w", n.Version, ctx.Err())
		}
		wait := b.runnerTimes.Again
		if late := new(madeError); errors.Is(err, ghrunner.ErrWrong) || errors.As(err, &late) {
			wait = b.runnerTimes.Retry // the whole download would come again
		}
		b.firstAfter, b.firstErr = time.Now().Add(wait), err
		return err
	}
	b.changeRunners(func(s *ghrunner.State) {
		s.Good, s.Problem = &r, ""
		if s.Next != nil && !ghrunner.Newer(s.Next.Version, r.Version) {
			s.Next = nil
		}
		delete(s.Bad, r.Version)
	})
	b.o.Log.Info("GitHub's runner is here and starts in a VM", "version", r.Version)
	return nil
}

// newestInstead gets GitHub's newest runner if the one that the image names is gone. The
// rules are those for each newer one: GitHub names the checksum, and a release must have
// been out for some days.
func (b *Backend) newestInstead(ctx context.Context, gone string) (ghrunner.Runner, error) {
	b.o.Log.Warn("GitHub does not have the runner that the VM image names, so the newest is used", "version", gone)
	n, err := b.latest(ctx)
	if err == nil && time.Since(n.Published) < b.runnerTimes.Settle {
		err = fmt.Errorf("version %s is too new to be trusted yet", n.Version)
	}
	if err != nil {
		return ghrunner.Runner{}, fmt.Errorf("GitHub does not have its runner %s any more, and the newest cannot be used: %w", gone, err)
	}
	return b.makeRunner(ctx, n)
}

// getRunner downloads a runner, makes its disk and tries it, each in a VM of its own.
func (b *Backend) getRunner(ctx context.Context, n ghrunner.Release) {
	unlock, err := b.o.Runners.Lock(ctx)
	if err != nil {
		return // it was stopped
	}
	defer unlock()
	b.o.Log.Info("getting GitHub's newer runner", "version", n.Version)
	r, err := b.makeRunner(ctx, n)
	if b.ctx.Err() != nil {
		return
	}
	if ctx.Err() != nil {
		b.o.Log.Info("GitHub's newer runner has to wait: a job needs the memory, or runner_updates was turned off", "version", n.Version)
		return
	}
	var unfit *unfitError
	switch {
	case errors.As(err, &unfit):
		b.dismiss(n.Version, err.Error())
	case err != nil:
		b.mu.Lock()
		b.makeAfter = time.Now().Add(b.runnerTimes.Retry)
		b.mu.Unlock()
		b.o.Log.Warn("could not get GitHub's newer runner", "version", n.Version, "error", err)
		b.changeRunners(func(s *ghrunner.State) { s.Problem = err.Error() })
	default:
		b.changeRunners(func(s *ghrunner.State) {
			s.Next, s.Problem, s.Waits = &r, "", noJobYet
			delete(s.Bad, r.Version)
		})
		b.o.Log.Info("GitHub's newer runner starts, so the next job gets it", "version", r.Version)
		b.wake()
	}
}

// madeError is one from after the download.
type madeError struct{ error }

func (e *madeError) Unwrap() error { return e.error }

// makeDiskMB is what must be free for the VM that makes a runner's disk.
const makeDiskMB = 2 * JobDiskMB

// unfitError is a fault of the runner itself, not of this machine or the network.
type unfitError struct{ error }

func (b *Backend) makeRunner(ctx context.Context, n ghrunner.Release) (r ghrunner.Runner, err error) {
	ctx, cancel := context.WithTimeout(ctx, b.runnerTimes.Make)
	defer cancel()
	archive, err := b.o.Runners.Temp(ghrunner.ArchiveFile)
	if err != nil {
		return r, err
	}
	defer os.Remove(archive)
	// The archive, and the finished disk.
	if _, err := disk.Room(filepath.Dir(archive), "GitHub's runner", int(n.Size>>20)*3, b.o.KeepDiskMB); err != nil {
		return r, err
	}
	b.trimCaches(makeDiskMB) // before the download, which would be in vain
	if _, err := disk.Room(b.o.Disk, "making a disk of GitHub's runner", makeDiskMB, b.o.KeepDiskMB); err != nil {
		return r, err
	}
	if err := b.fetch(ctx, n, archive); err != nil {
		return r, err
	}
	defer func() {
		if err != nil {
			err = &madeError{err}
		}
	}()
	r.Version = n.Version
	path := b.o.Runners.Path(n.Version)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return r, err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(filepath.Dir(path))
		}
	}()
	var size int64
	out, err := b.runScriptWith(ctx, script{text: n.Build(), cpus: 1, memoryMB: checkMemoryMB, source: archive, taken: func(out, made string) error {
		// What the script prints last. Nothing of the archive ran there.
		last := out[strings.LastIndex(out, "\n")+1:]
		if _, err := fmt.Sscanf(last, "disk %d", &size); err != nil || size <= 0 || size > ghrunner.DiskMB<<20 || size%512 != 0 {
			return fmt.Errorf("making the disk failed; the output ended with %.300q", tail(out))
		}
		return takeFile(made, path, size)
	}})
	if err != nil {
		return r, fmt.Errorf("making a disk of GitHub's runner %s: %w", n.Version, orOutput(err, out))
	}
	if r.Disk, err = image.Sum(path); err != nil {
		return r, err
	}
	out, err = b.runScriptWith(ctx, script{text: ghrunner.Try(n.Version), cpus: 1, memoryMB: checkMemoryMB, runner: &r})
	if err != nil {
		return r, fmt.Errorf("trying GitHub's runner %s: %w", n.Version, orOutput(err, out))
	}
	if out = strings.TrimSpace(out); !strings.HasSuffix(out, ghrunner.Works(n.Version)) {
		return r, &unfitError{fmt.Errorf("it does not start in a VM; its output ended with %.300q", tail(out))}
	}
	return r, nil
}

func tail(s string) string { return s[max(0, len(s)-300):] }

func orOutput(err error, out string) error {
	if out == "" {
		return err
	}
	return fmt.Errorf("%w; the output ended with %.300q", err, tail(out))
}

// takeFile moves a disk that a VM wrote to its place, or copies it from another drive.
func takeFile(from, to string, size int64) error {
	if err := os.Truncate(from, size); err != nil {
		return err
	}
	if os.Rename(from, to) != nil {
		in, err := os.Open(from)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.Create(to)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			return errors.Join(err, out.Close())
		}
		if err := errors.Join(out.Sync(), out.Close()); err != nil {
			return err
		}
	}
	return os.Chmod(to, 0o644) // VMs only read it
}

// The names are those that the jail knows for a cache and its base.
const (
	madeFile   = cache.DiskFile
	sourceFile = cache.BaseFile
)
