package dispatch

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/githubapi"
	"github.com/RamonEspinosa/homerun/internal/runner"
)

// Ending is a job that this machine ended, or whose environment ended too soon.
// GitHub then only says that it lost the runner. It holds nothing that came out of
// the job's environment.
type Ending struct {
	At     time.Time `json:"at"`
	Runner string    `json:"runner"`
	Target string    `json:"target"` // whose runner it was
	Repo   string    `json:"repo"`
	Job    string    `json:"job,omitempty"` // empty if GitHub has not named it
	Run    int64     `json:"run,omitempty"` // 0 if not known
	Reason
}

// Reason is why this machine ended a job. It is empty if it did not, as far as is
// known.
type Reason struct {
	Why string `json:"why,omitempty"`
	// Killed is set while the reason is not certain, because nobody listened to the
	// environment: when it was killed. The job may have been over by then.
	Killed time.Time `json:"killed,omitzero"`
}

func (r Reason) String() string {
	if r.Killed.IsZero() {
		return r.Why
	}
	return "probably: " + r.Why
}

// judged is what remains of the reason once GitHub has reported the job's end. A job
// that passed was over, and in doubt the reason goes.
func (r Reason) judged(j runner.Job) Reason {
	if j.Result == "succeeded" || !r.Killed.IsZero() && !r.Killed.Add(githubapi.ClockSlack).Before(j.Ended) {
		return Reason{}
	}
	r.Killed = time.Time{}
	return r
}

const (
	keptEndings = 5
	endingAge   = 7 * 24 * time.Hour
	// GitHub's news that a job started can come after the end of its runner.
	unclearFor = 10 * time.Minute
)

// unclear is a runner that ended before GitHub said whether it had a job.
type unclear struct {
	Ending
	since time.Time // which can be long after the end
}

func newEnding(name, target, why string) Ending {
	e := Ending{At: time.Now(), Runner: name, Target: target, Repo: target, Reason: Reason{Why: printable(why, 300)}}
	if t, err := config.ParseID(target); err == nil {
		e.Repo = t.String()
	}
	return e
}

// NoteEnded notes jobs that ended while no Dispatcher ran, by runner.
func (s *Store) NoteEnded(jobs map[string]runner.Job, why string) error {
	return s.change(func(d *storeData) {
		for _, name := range slices.Sorted(maps.Keys(jobs)) {
			e := newEnding(name, d.Runners[name].Target, why)
			e.describe(jobs[name])
			d.Endings = append(d.Endings, e)
		}
		d.Endings = d.Endings[max(0, len(d.Endings)-keptEndings):]
	})
}

// ended notes why a runner ended before its job did. Callers hold mu.
func (d *Dispatcher) ended(r *run, err error) {
	var why *runner.Ended
	if !errors.As(err, &why) {
		return
	}
	e := newEnding(r.name, r.target, why.Why)
	if !why.At.IsZero() {
		e.At, e.Killed = why.At, why.At
	}
	if r.done {
		// Usually only the environment was left. After a restart, though, GitHub's
		// result can come before anybody looked at a VM that was killed meanwhile.
		if e.Killed.IsZero() {
			return
		}
		if e.Reason = e.judged(r.outcome); e.Why == "" {
			return
		}
	}
	if r.busy || r.job != (runner.Job{}) {
		e.describe(r.job)
		d.record(r.name, r.target, r.job, "", e.Reason)
		d.keep(append(d.endings, e))
		return
	}
	d.unclear = slices.DeleteFunc(d.unclear, func(u unclear) bool { return time.Since(u.since) > unclearFor })
	d.unclear = append(d.unclear, unclear{e, time.Now()})
}

// learn completes the notes about ended runners with what GitHub says about a
// target's jobs. Callers hold mu.
func (d *Dispatcher) learn(t *target, r Report) {
	d.unclear = slices.DeleteFunc(d.unclear, func(u unclear) bool {
		_, started := r.Jobs[u.Runner]
		_, ended := r.Results[u.Runner]
		if !strings.EqualFold(u.Target, t.ID()) || !started && !ended && !slices.Contains(r.Started, u.Runner) {
			return false
		}
		if time.Since(u.since) <= unclearFor {
			d.record(u.Runner, u.Target, r.Jobs[u.Runner], "", u.Reason)
			d.keep(append(d.endings, u.Ending))
		}
		return true
	})
	var next []Ending
	for _, e := range d.endings {
		if strings.EqualFold(e.Target, t.ID()) {
			for _, news := range []map[string]runner.Job{r.Jobs, r.Results} {
				if j, ok := news[e.Runner]; ok && e.Run == 0 {
					e.describe(j)
				}
			}
			if j, ok := r.Results[e.Runner]; ok {
				e.Reason = e.judged(j)
			}
		}
		if e.Why != "" {
			next = append(next, e)
		}
	}
	if !slices.Equal(next, d.endings) {
		d.keep(next)
	}
}

func (e *Ending) describe(j runner.Job) {
	if j.Repo != "" {
		e.Repo = printable(j.Repo, 200)
	}
	e.Job, e.Run = printable(j.Name, 100), j.Run
}

// keep replaces the list, and saves it without making GitHub's next message wait
// for the disk. Callers hold mu.
func (d *Dispatcher) keep(all []Ending) {
	d.endings = slices.Clone(all[max(0, len(all)-keptEndings):])
	d.save(&d.saves, 0, func() error { return d.store.SetEndings(d.Endings) })
}

// Endings returns the latest jobs that this machine ended, oldest first.
func (d *Dispatcher) Endings() []Ending {
	d.mu.Lock()
	defer d.mu.Unlock()
	return RecentEndings(d.endings)
}

// RecentEndings leaves out what is too old to matter.
func RecentEndings(all []Ending) []Ending {
	return slices.DeleteFunc(slices.Clone(all), func(e Ending) bool { return time.Since(e.At) > endingAge })
}

// printable makes a text that others chose safe for a terminal, and short.
func printable(s string, most int) string {
	out := []rune(strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, s))
	if len(out) > most {
		out = append(out[:most-1], '…')
	}
	return strings.TrimSpace(string(out))
}
