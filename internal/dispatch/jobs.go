package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/runner"
)

// JobRecord is what is remembered of a job that ended here. Zero values mean that
// it is not known. Like Ending, it holds nothing that a job printed.
type JobRecord struct {
	Runner string    `json:"runner"`
	Target string    `json:"target"` // whose runner it was
	Noted  time.Time `json:"noted"`  // when this machine first heard of its end
	Repo   string    `json:"repo"`
	Job    string    `json:"job,omitempty"`
	Run    int64     `json:"run,omitempty"`
	Queued time.Time `json:"queued,omitzero"`
	Began  time.Time `json:"began,omitzero"`
	Ended  time.Time `json:"ended,omitzero"`
	dated  bool      // GitHub was asked for Queued
	Result string    `json:"result,omitempty"` // GitHub's word
	Cache  string    `json:"cache,omitempty"`  // see runner.CacheUser
	Reason           // why this machine ended it
	// Private means that its repo was private, as far as this machine had noticed.
	// False also when that is not known.
	Private bool `json:"private,omitempty"`
}

// Waited is the time from being queued until it had a runner, if known.
func (j JobRecord) Waited() (time.Duration, bool) { return between(j.Queued, j.Began) }

// Ran is the time from getting its runner until its end, if known.
func (j JobRecord) Ran() (time.Duration, bool) { return between(j.Began, j.Ended) }

func between(a, b time.Time) (time.Duration, bool) {
	return b.Sub(a), !a.IsZero() && !b.IsZero() && !b.Before(a)
}

// keptJobs keeps the file below about 100 KB.
const keptJobs = 100

// JobsFile is beside the Store's file. It is a file of its own because losing it
// does not matter, and because it is written at other times.
func JobsFile(storeFile string) string {
	return filepath.Join(filepath.Dir(storeFile), "jobs.json")
}

// ReadJobs returns the latest jobs, oldest first.
func ReadJobs(storeFile string) (jobs []JobRecord, err error) {
	raw, err := os.ReadFile(JobsFile(storeFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err == nil {
		err = json.Unmarshal(raw, &jobs)
	}
	if err != nil {
		return nil, fmt.Errorf("cannot read the list of recent jobs: %w", err)
	}
	return jobs, nil
}

// record adds what is known about a job that ended; empty values change nothing.
// GitHub's result and the end of the runner come in any order, and GitHub may repeat
// itself. Callers hold mu.
func (d *Dispatcher) record(name, target string, j runner.Job, cache string, why Reason) {
	at := slices.IndexFunc(d.jobs, func(x JobRecord) bool { return x.Runner == name })
	var old JobRecord
	x := JobRecord{Runner: name, Target: target, Noted: time.Now(), Repo: target}
	if at >= 0 {
		if old = d.jobs[at]; !strings.EqualFold(old.Target, target) {
			return // no business of this target
		}
		x = old
	} else if t, err := config.ParseID(target); err == nil {
		x.Repo = t.String()
	}
	if r := d.runs[name]; r != nil && r.target != "" { // without a target, nothing is known of it
		t := d.targets[strings.ToLower(r.target)] // its repo may have become public since the runner began
		x.Private = !r.public && (t == nil || !t.public && !d.plan.allowsPublic(t.Target))
	}
	put := func(to *string, s string) {
		if s != "" {
			*to = printable(s, 100)
		}
	}
	if j.Repo != "" {
		x.Repo = printable(j.Repo, 200) // GitHub allows 140
	}
	put(&x.Job, j.Name)
	put(&x.Result, j.Result)
	put(&x.Cache, cache)
	if j.Run != 0 {
		x.Run = j.Run
	}
	for _, p := range []struct{ to, from *time.Time }{{&x.Queued, &j.Queued}, {&x.Began, &j.Began}, {&x.Ended, &j.Ended}} {
		if !p.from.IsZero() {
			*p.to = *p.from
		}
	}
	if why.Why != "" && x.Result != "succeeded" {
		x.Reason = why
	}
	if j.Result != "" {
		x.Reason = x.judged(j)
	}
	if x == old {
		return
	}
	if at >= 0 {
		d.jobs[at] = x
	} else {
		d.jobs = append(slices.Clone(d.jobs[max(0, len(d.jobs)-keptJobs+1):]), x)
	}
	d.saveJobs()
}

// dateJob asks GitHub once when a job was queued, if its messages did not say. The
// answer usually comes before the list is saved, so it costs no write of its own.
// Callers hold mu.
func (d *Dispatcher) dateJob(name string, t *target, j runner.Job) {
	at := slices.IndexFunc(d.jobs, func(x JobRecord) bool { return x.Runner == name })
	src, ok := t.source.(dater)
	if at < 0 || !ok || !d.jobs[at].Queued.IsZero() || d.jobs[at].dated || j.Run == 0 {
		return
	}
	d.jobs[at].dated = true
	d.wg.Go(func() {
		ctx, cancel := context.WithTimeout(d.ctx, 30*time.Second)
		defer cancel()
		queued, err := src.Queued(ctx, name, j)
		if err != nil { // only a number is missing, and status tells of a missing permission
			d.log.Debug("cannot find out when a job was queued", "runner", name, "error", err)
			return
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		if slices.ContainsFunc(d.jobs, func(x JobRecord) bool { return x.Runner == name }) {
			d.record(name, t.ID(), runner.Job{Queued: queued}, "", Reason{})
		}
	})
}

// addEndings lists jobs that ended while no Dispatcher ran.
func (d *Dispatcher) addEndings() {
	for _, e := range d.endings {
		if !slices.ContainsFunc(d.jobs, func(x JobRecord) bool { return x.Runner == e.Runner }) {
			d.jobs = append(d.jobs, JobRecord{Runner: e.Runner, Target: e.Target, Noted: e.At, Repo: e.Repo, Job: e.Job, Run: e.Run, Reason: e.Reason})
		}
	}
	slices.SortStableFunc(d.jobs, func(a, b JobRecord) int { return a.Noted.Compare(b.Noted) })
}

// saveJobs writes the list once the news about a job have come together, or at
// once when the service stops. Callers hold mu.
func (d *Dispatcher) saveJobs() {
	d.save(&d.jobSaves, d.timing.Gather, func() error {
		d.mu.Lock()
		all := slices.Clone(d.jobs)
		d.mu.Unlock()
		return d.store.write(JobsFile(d.store.path), all)
	})
}
