package dispatch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/githubapi"
	"github.com/RamonEspinosa/homerun/internal/runner"
)

// Polling dispatches by listing each repo's active jobs. It is the fallback:
// slower to notice jobs, and it needs the extra permission "Actions: read". Its
// strength is that jobs stay in GitHub's queue until a runner exists for them.
//
// How a job ended takes one more request, once it is not listed any more. A job
// that no poll saw running, because it was short or the service was down, has no
// result. If its VM hangs, the dispatcher ends that as a runner without a job.
type Polling struct {
	API   *githubapi.Client
	Every time.Duration
	// Sets removes the scale set left from before a switch to polling; without
	// it, GitHub would keep handing jobs to that set. It may be nil.
	Sets *ScaleSets

	mu   sync.Mutex
	seen *seenJobs
}

// seenJobs holds the jobs seen on this machine's runners, by runner name, until
// GitHub says how they ended. It outlives a lost connection.
type seenJobs struct {
	sync.Mutex
	byRunner map[string]seenJob
}

func (p *Polling) jobs() *seenJobs {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.seen == nil {
		p.seen = &seenJobs{byRunner: map[string]seenJob{}}
	}
	return p.seen
}

// follow takes over what an earlier provider has seen: changed settings bring a
// new one while jobs run.
func (p *Polling) follow(earlier Provider) {
	if old, ok := earlier.(*Polling); ok && old != p {
		seen := old.jobs()
		p.mu.Lock()
		defer p.mu.Unlock()
		p.seen = seen
	}
}

func (p *Polling) Allowed(ctx context.Context, t config.Target) error {
	err := p.API.CheckPrivate(ctx, t)
	// Every poll lists all jobs of the repo, and strangers can send thousands.
	if public := new(githubapi.PublicError); errors.As(err, &public) && !public.Group {
		return &githubapi.PublicError{Target: public.Target, ID: public.ID, Polling: true}
	}
	return err
}

func (p *Polling) Open(ctx context.Context, t config.Target, o Options, replace bool) (Source, error) {
	if t.IsOrg() {
		return nil, errors.New("polling works for single repos only; list the organization's repos, or set dispatch to scaleset")
	}
	if p.Sets != nil {
		exists, err := p.Sets.exists(ctx, t, o)
		if err != nil {
			return nil, err
		}
		if exists {
			if !replace {
				return nil, ErrReplace
			}
			if err := p.Sets.Unregister(ctx, t, o); err != nil {
				return nil, err
			}
		}
	}
	return &pollingSource{p, t, o}, nil
}

// Unregister removes this machine's runners, which are registered one by one,
// and an earlier scale set.
func (p *Polling) Unregister(ctx context.Context, t config.Target, o Options) error {
	runners, err := p.API.Runners(ctx, t)
	if err != nil {
		return orGone(ctx, p.API, t, err)
	}
	for _, r := range runners {
		if strings.HasPrefix(r.Name, o.Name+"-") {
			if err := p.API.RemoveRunner(ctx, t, r.ID); err != nil {
				return fmt.Errorf("removing runner %s: %w", r.Name, err)
			}
		}
	}
	if p.Sets == nil {
		return nil
	}
	return p.Sets.Unregister(ctx, t, o)
}

type pollingSource struct {
	*Polling
	target config.Target
	opts   Options
}

func (s *pollingSource) Listen(ctx context.Context, _ func() Offer, report func(Report)) error {
	for {
		began := time.Now()
		jobs, err := s.API.ActiveJobs(ctx, s.target)
		var refused *githubapi.Error
		wait := s.Every
		switch {
		case err == nil:
			r := s.count(jobs, began)
			s.ended(ctx, &r)
			report(r)
		case errors.As(err, &refused) && refused.Wait > 0:
			wait = max(wait, refused.Wait)
		default:
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

func (s *pollingSource) count(jobs []githubapi.Job, began time.Time) Report {
	r := Report{Counted: began}
	for _, j := range jobs {
		switch {
		case j.Status == "queued" && len(j.Labels) == 1 && strings.EqualFold(j.Labels[0], s.opts.Label):
			r.Wanted++
		case j.Status == "in_progress" && strings.HasPrefix(j.Runner, s.opts.Name+"-"):
			r.Wanted++
			r.Started = append(r.Started, j.Runner)
			s.remember(j)
		}
	}
	return r
}

func (s *pollingSource) remember(j githubapi.Job) {
	seen := s.jobs()
	seen.Lock()
	defer seen.Unlock()
	seen.byRunner[j.Runner] = seenJob{j.ID, s.target}
}

type seenJob struct {
	ID     int64
	Target config.Target
}

// ended asks how the jobs ended that are not listed any more. A list alone would
// not do: it is made of several answers, and can miss a job in between.
func (s *pollingSource) ended(ctx context.Context, r *Report) {
	seen := s.jobs()
	seen.Lock()
	defer seen.Unlock()
	r.Results = map[string]runner.Job{}
	for name, j := range seen.byRunner {
		if j.Target != s.target || slices.Contains(r.Started, name) {
			continue
		}
		now, err := s.API.Job(ctx, s.target, j.ID)
		switch {
		case githubapi.StatusOf(err) == http.StatusNotFound: // its run was deleted
			r.Completed = append(r.Completed, name)
		case err != nil || now.Status != "completed":
			continue // the next poll asks again
		default:
			r.Completed = append(r.Completed, name)
			// Workflow and Event stay empty: this answer does not have them, and
			// nothing may be trusted because of a guess.
			r.Results[name] = runner.Job{Result: result(now.Conclusion), Repo: s.target.String(), Name: now.Name, Run: now.Run,
				Queued: now.Created, Began: now.Started, Ended: now.Completed}
		}
		delete(seen.byRunner, name)
	}
}

// result translates the REST API's words into those of scale sets.
func result(conclusion string) string {
	switch conclusion {
	case "success":
		return "succeeded"
	case "failure":
		return "failed"
	case "cancelled":
		return "canceled"
	}
	return conclusion
}

func (s *pollingSource) Runners(ctx context.Context) (map[string]int64, error) {
	return ownRunners(ctx, s.API, s.target, s.opts.Name)
}

// ownRunners lists what GitHub knows of this machine's runners.
func ownRunners(ctx context.Context, api *githubapi.Client, t config.Target, name string) (map[string]int64, error) {
	all, err := api.Runners(ctx, t)
	out := map[string]int64{}
	for _, r := range all {
		if strings.HasPrefix(r.Name, name+"-") {
			out[r.Name] = r.ID
		}
	}
	return out, err
}

func (s *pollingSource) NewRunner(ctx context.Context, name string) (Registration, error) {
	id, jit, err := s.API.CreateRunner(ctx, s.target, name, s.opts.Label)
	return Registration{ID: id, JITConfig: jit}, err
}

func (s *pollingSource) RemoveRunner(ctx context.Context, id int64) error {
	return s.API.RemoveRunner(ctx, s.target, id)
}
