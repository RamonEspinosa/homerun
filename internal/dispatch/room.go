package dispatch

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/RamonEspinosa/homerun/internal/githubapi"
)

// keeping is how jobs of one size get room on a machine that another size keeps full.
// Small ones each take the room that the one before leaves, which is never enough for
// a large one; and the next large one is as fast as the small ones. GitHub must not
// assign a job before it fits, or it cancels it, and does not say that it waits
// either. So once a target had no room for a while, this machine looks which jobs
// wait, and keeps the next room for one of them.
//
// The rule is the same for every size and repo: the next room is for whoever has jobs
// waiting and uses the least of the machine, as long as another one uses more or it uses
// nothing. What is left goes by turns.
type keeping struct {
	short   time.Time // since when it lacks room, though it may get some now and then
	offered time.Time // since when it has an offer
	waiting []int64   // its jobs that waited at GitHub at the last look, and may still
	since   time.Time // when there were first some
	kept    time.Time // since when the next room is kept for one of them
}

// look is what is known of the waiting jobs of a repo. One look is for all its sizes.
type look struct {
	asking bool
	next   time.Time // when GitHub may be asked again
	// passed has the jobs that GitHub did not assign although there was room. It lists
	// some for hours. They count again later, each time after a longer while.
	passed map[int64]passed
}

type passed struct {
	times int
	until time.Time
}

// share of the machine that the jobs of a target use, by what they use more of. Callers
// hold mu.
func (d *Dispatcher) uses(t *target) float64 {
	l := load{}
	for _, r := range d.runs {
		if !r.done && strings.EqualFold(r.target, t.ID()) {
			l.add(t.Pool, r.size)
		}
	}
	return max(float64(l.cpus)/float64(max(1, d.plan.CPUs)), float64(l.memoryMB)/float64(max(1, d.plan.MemoryMB)))
}

// claimant is who gets the next room, or -1. Callers hold mu.
func (d *Dispatcher) claimant(open []*target) int {
	first, least, most := -1, 0.0, 0.0
	for i, t := range open {
		uses := d.uses(t)
		most = max(most, uses)
		if len(t.waiting) == 0 || d.missing(t) > 0 {
			continue
		}
		if first < 0 || uses < least || uses == least && t.since.Before(open[first].since) {
			first, least = i, uses
		}
	}
	if first >= 0 && (least < most || least == 0) { // 0 also when the last job has just ended
		return first
	}
	return -1
}

// took notes that a target got a job. Callers hold mu.
func (t *target) took() {
	t.offered, t.kept = time.Time{}, time.Time{}
	if len(t.waiting) > 0 { // which one it was does not matter: the next look tells
		t.waiting, t.since = t.waiting[1:], time.Now()
	}
}

// keepRoom follows whether a target could be offered a job just now. rivals says that
// jobs of other sizes are here; among equals, turns are enough. Callers hold mu.
func (d *Dispatcher) keepRoom(t *target, room, rivals bool) {
	now := time.Now()
	switch {
	case !d.plan.KeepRoom:
		t.keeping = keeping{}
	case d.paused:
		t.short, t.offered = time.Time{}, time.Time{}
	case d.missing(t) > 0:
		t.offered = time.Time{}
	case room && t.offered.IsZero():
		t.offered = now
		if !t.short.IsZero() || len(t.waiting) > 0 {
			d.again(d.timing.Settle + time.Millisecond)
		}
	case room:
		if now.Sub(t.offered) < d.timing.Settle {
			break
		}
		t.short = time.Time{} // nobody took it, so nobody waits
		if len(t.waiting) > 0 {
			d.passOver(t)
			d.again(time.Millisecond)
		}
	case t.short.IsZero():
		t.short, t.offered = now, time.Time{}
		d.again(d.timing.Patience + time.Millisecond)
	case !t.offered.IsZero():
		t.offered = time.Time{}
		d.again(time.Millisecond)
	case rivals && now.Sub(t.short) >= d.timing.Patience && !d.plan.allowsPublic(t.Target): // strangers could make it a long look
		d.lookAt(t)
	}
}

// passOver is for jobs that were canceled, went elsewhere, or that GitHub lists but
// does not assign. Callers hold mu.
func (d *Dispatcher) passOver(t *target) {
	k := d.looks[t.String()]
	for _, id := range t.waiting {
		times := k.passed[id].times + 1
		k.passed[id] = passed{times, time.Now().Add(d.timing.Patience << min(times, 6))}
	}
	t.waiting, t.since, t.offered, t.kept = nil, time.Time{}, time.Time{}, time.Time{}
}

// lookAt asks GitHub which jobs of a repo wait, unless it was asked just before.
// Callers hold mu.
func (d *Dispatcher) lookAt(t *target) {
	k := d.looks[t.String()]
	if k == nil {
		k = &look{passed: map[int64]passed{}}
		if d.looks == nil {
			d.looks = map[string]*look{}
		}
		d.looks[t.String()] = k
	}
	w, ok := t.source.(waiter)
	if now := time.Now(); !ok || k.asking || now.Before(k.next) || now.Before(d.quiet) {
		return
	}
	k.asking = true
	d.wg.Go(func() {
		ctx, cancel := context.WithTimeout(d.ctx, time.Minute)
		defer cancel()
		jobs, err := w.Waiting(ctx)
		d.mu.Lock()
		defer d.mu.Unlock()
		if err != nil {
			d.log.Debug("could not look for waiting jobs", "repo", t.String(), "error", err)
		}
		d.looked(t.String(), k, jobs, err)
		d.again(time.Until(k.next) + time.Millisecond)
		d.schedule()
	})
}

// looked takes in what waits, or nothing after an error: else others could wait for a
// job that is long gone. Callers hold mu.
func (d *Dispatcher) looked(repo string, k *look, jobs map[int64]string, err error) {
	now := time.Now()
	var all []int64
	for id := range jobs {
		all = append(all, id)
	}
	slices.Sort(all)
	k.asking, k.next = false, now.Add(d.timing.Look)
	if refused := new(githubapi.Error); errors.As(err, &refused) && refused.Wait > 0 {
		d.quiet = now.Add(refused.Wait) // the limit is one for all repos
	}
	for id := range k.passed {
		if _, ok := jobs[id]; !ok && err == nil {
			delete(k.passed, id)
		}
	}
	for _, t := range d.targets {
		if t.String() != repo {
			continue
		}
		t.waiting = nil
		for _, id := range all {
			if strings.EqualFold(jobs[id], d.plan.options(t.Pool).Label) && !now.Before(k.passed[id].until) {
				t.waiting = append(t.waiting, id)
			}
		}
		if len(t.waiting) == 0 {
			t.since, t.kept = time.Time{}, time.Time{}
		} else if t.since.IsZero() {
			t.since = now
		}
	}
}

// Tight reports whether a job of some size would find no room now, although not all
// slots are in use.
func (d *Dispatcher) Tight() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	l := d.used()
	for pool := range d.plan.Pools {
		if ok, _ := d.fits(l, pool); d.plan.KeepRoom && !ok {
			return true
		}
	}
	return false
}
