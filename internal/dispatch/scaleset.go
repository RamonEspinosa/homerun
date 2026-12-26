package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/actions/scaleset"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/credential"
	"github.com/RamonEspinosa/homerun/internal/githubapi"
	"github.com/RamonEspinosa/homerun/internal/runner"
	"github.com/RamonEspinosa/homerun/internal/secret"
)

// ScaleSets dispatches through GitHub's runner scale sets: one set per target,
// and one outbound long poll that GitHub answers when something changes.
type ScaleSets struct {
	Cred credential.Credential
	API  *githubapi.Client
	Log  *slog.Logger
}

// Single repos have only this group; organizations have it as "Default".
const defaultGroup = 1

func (p *ScaleSets) Allowed(ctx context.Context, t config.Target) error {
	return p.API.CheckPrivate(ctx, t)
}

func (p *ScaleSets) client(t config.Target) (*scaleset.Client, error) {
	info := scaleset.SystemInfo{System: app.Name, Version: app.Version, Subsystem: "service"}
	// The library reports each request at info level, which is noise here.
	log := scaleset.WithLogger(slog.New(quiet{p.Log.Handler()}))
	if p.Cred.IsApp() {
		return scaleset.NewClientWithGitHubApp(scaleset.ClientWithGitHubAppConfig{
			GitHubConfigURL: t.URL(),
			GitHubAppAuth: scaleset.GitHubAppAuth{
				ClientID: p.Cred.ClientID, InstallationID: p.Cred.InstallationID, PrivateKey: p.Cred.PrivateKey.Reveal(),
			},
			SystemInfo: info,
		}, log)
	}
	return scaleset.NewClientWithPersonalAccessToken(scaleset.NewClientWithPersonalAccessTokenConfig{
		GitHubConfigURL: t.URL(), PersonalAccessToken: p.Cred.Token.Reveal(), SystemInfo: info,
	}, log)
}

// quiet passes on warnings and errors only.
type quiet struct{ slog.Handler }

func (q quiet) Enabled(ctx context.Context, l slog.Level) bool {
	return l >= slog.LevelWarn && q.Handler.Enabled(ctx, l)
}
func (q quiet) WithAttrs(a []slog.Attr) slog.Handler { return quiet{q.Handler.WithAttrs(a)} }
func (q quiet) WithGroup(n string) slog.Handler      { return quiet{q.Handler.WithGroup(n)} }

func (p *ScaleSets) Open(ctx context.Context, t config.Target, o Options, replace bool) (Source, error) {
	c, err := p.client(t)
	if err != nil {
		return nil, err
	}
	set, err := c.GetRunnerScaleSet(ctx, defaultGroup, o.Name)
	if err != nil {
		return nil, orGone(ctx, p.API, t, fmt.Errorf("looking up the scale set: %w", err))
	}
	if set != nil && !fits(set, o.Label) {
		if !replace {
			return nil, ErrReplace
		}
		if err := c.DeleteRunnerScaleSet(ctx, set.ID); err != nil {
			return nil, fmt.Errorf("deleting the old scale set: %w", err)
		}
		set = nil
	}
	if set == nil {
		set, err = c.CreateRunnerScaleSet(ctx, &scaleset.RunnerScaleSet{
			Name: o.Name, RunnerGroupID: defaultGroup,
			Labels: []scaleset.Label{{Name: o.Label}},
			// Runners live for one job; the image brings the version.
			RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
		})
		if err != nil {
			return nil, fmt.Errorf("creating the scale set: %w", err)
		}
		if !fits(set, o.Label) {
			return nil, fmt.Errorf("GitHub created the scale set without the label %q", o.Label)
		}
	}
	return &scaleSetSource{client: c, setID: set.ID, owner: o.Name, log: p.Log, api: p.API, target: t}, nil
}

func fits(set *scaleset.RunnerScaleSet, label string) bool {
	return len(set.Labels) == 1 && strings.EqualFold(set.Labels[0].Name, label)
}

func (p *ScaleSets) exists(ctx context.Context, t config.Target, o Options) (bool, error) {
	c, err := p.client(t)
	if err != nil {
		return false, err
	}
	set, err := c.GetRunnerScaleSet(ctx, defaultGroup, o.Name)
	return set != nil, orGone(ctx, p.API, t, err)
}

func (p *ScaleSets) Unregister(ctx context.Context, t config.Target, o Options) error {
	c, err := p.client(t)
	if err != nil {
		return err
	}
	set, err := c.GetRunnerScaleSet(ctx, defaultGroup, o.Name)
	if err != nil || set == nil {
		return orGone(ctx, p.API, t, err)
	}
	return orGone(ctx, p.API, t, c.DeleteRunnerScaleSet(ctx, set.ID))
}

type scaleSetSource struct {
	client *scaleset.Client
	setID  int
	owner  string
	log    *slog.Logger
	api    *githubapi.Client
	target config.Target
}

// Queued implements dater. GitHub creates a job when it queues it.
func (s *scaleSetSource) Queued(ctx context.Context, runner string, j runner.Job) (time.Time, error) {
	job, err := s.api.JobOn(ctx, j.Repo, j.Run, runner)
	return job.Created, err
}

// Waiting implements waiter. It needs "Actions: read", and works for repos only.
func (s *scaleSetSource) Waiting(ctx context.Context) (map[int64]string, error) {
	if s.target.IsOrg() {
		return nil, errors.New("GitHub does not list the waiting jobs of an organization")
	}
	jobs, err := s.api.ActiveJobs(ctx, s.target)
	waiting := map[int64]string{}
	for _, j := range jobs {
		if j.Status == "queued" && len(j.Labels) == 1 {
			waiting[j.ID] = j.Labels[0]
		}
	}
	return waiting, err
}

func (s *scaleSetSource) Runners(ctx context.Context) (map[string]int64, error) {
	return ownRunners(ctx, s.api, s.target, s.owner)
}

func (s *scaleSetSource) Listen(ctx context.Context, offer func() Offer, report func(Report)) error {
	session, err := s.client.MessageSessionClient(ctx, s.setID, s.owner)
	if err != nil {
		return fmt.Errorf("starting to listen: %w", err)
	}
	defer func() {
		// The session must end even though ctx has: GitHub allows only one.
		end, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := session.Close(end); err != nil {
			s.log.Warn("could not close the listening session; GitHub will time it out", "error", err)
		}
	}()
	first := &scaleset.RunnerScaleSetMessage{Statistics: session.Session().Statistics}
	return listen(ctx, session, first, offer, report, s.log)
}

// messages is the part of a session that listen needs.
type messages interface {
	GetMessage(ctx context.Context, lastMessageID, maxCapacity int) (*scaleset.RunnerScaleSetMessage, error)
	DeleteMessage(ctx context.Context, messageID int) error
	AcquireJobs(ctx context.Context, requestIDs []int64) ([]int64, error)
}

// While a job's start is expected, polls are cut after expectPoll. GitHub is
// sometimes slower than that to answer at all, and cutting every poll would then
// never let the news through, so every third one gets longer.
const (
	expectPoll     = 3 * time.Second
	expectPollSlow = 8 * time.Second
)

// listen polls until ctx ends. GitHub learns the offer only from a poll, and one
// lasts up to 50 seconds, so a poll is cut short when the offer changes. That
// loses nothing: a message is delivered again until it is deleted.
//
// GitHub does not end an open poll when a runner starts its job, but the job's
// cache waits for that message. So polls are short while it is expected.
func listen(ctx context.Context, session messages, first *scaleset.RunnerScaleSetMessage, offer func() Offer, report func(Report), log *slog.Logger) error {
	if err := handle(ctx, session, first, report, log); err != nil {
		return err
	}
	last, short := 0, 0
	for {
		o := offer()
		log.Debug("polling", "offer", o.Jobs)
		limit := time.Hour // GitHub ends a poll long before
		if o.Expecting {
			limit = expectPoll
			if short++; short%3 == 0 {
				limit = expectPollSlow
			}
		} else {
			short = 0
		}
		// Not WithTimeout: with a deadline in sight, the client gives up on an error
		// that it would else retry, and a short outage would end the session.
		poll, cancel := context.WithCancel(ctx)
		if o.Expecting { // a cut would forget how long GitHub asked to wait
			poll = scaleset.WithRequestRetry(poll, func(c *scaleset.RetryConfig) {
				c.OnRateLimit = func(context.Context, *scaleset.RateLimitError) (time.Duration, bool) { return 0, false }
			})
		}
		stop := make(chan struct{})
		go func() {
			select {
			case <-o.Changed:
			case <-time.After(limit):
			case <-stop:
				return
			}
			cancel()
		}()
		m, err := session.GetMessage(poll, last, o.Jobs)
		close(stop)
		cut := poll.Err() != nil
		cancel()
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case err != nil && cut:
			continue
		case err != nil:
			return fmt.Errorf("waiting for jobs: %w", err)
		case m == nil:
			continue
		}
		if err := handle(ctx, session, m, report, log); err != nil {
			return err
		}
		last = m.MessageID
		if err := session.DeleteMessage(context.WithoutCancel(ctx), m.MessageID); err != nil {
			return fmt.Errorf("confirming a message: %w", err)
		}
	}
}

// handle translates a message to a report. It never waits for a runner.
func handle(ctx context.Context, session messages, m *scaleset.RunnerScaleSetMessage, report func(Report), log *slog.Logger) error {
	if len(m.JobAvailableMessages) > 0 {
		ids := make([]int64, len(m.JobAvailableMessages))
		for i, j := range m.JobAvailableMessages {
			ids[i] = j.RunnerRequestID
		}
		if _, err := session.AcquireJobs(ctx, ids); err != nil {
			return fmt.Errorf("accepting jobs: %w", err)
		}
	}
	for _, j := range m.JobAssignedMessages {
		log.Debug("job assigned", "run", j.WorkflowRunID, "job", j.JobDisplayName, "queued", j.QueueTime.Local().Format(time.TimeOnly))
	}
	log.Debug("message", "id", m.MessageID, "statistics", fmt.Sprintf("%+v", m.Statistics), "available", len(m.JobAvailableMessages),
		"started", len(m.JobStartedMessages), "completed", results(m.JobCompletedMessages))
	// The statistics describe the present; messages may repeat or lag behind.
	r := Report{Wanted: -1, Jobs: map[string]runner.Job{}, Results: map[string]runner.Job{}}
	if m.Statistics != nil {
		r.Wanted = m.Statistics.TotalAssignedJobs
	}
	for _, j := range m.JobStartedMessages {
		r.Started = append(r.Started, j.RunnerName)
		r.Jobs[j.RunnerName] = describe(j.JobMessageBase, "")
	}
	for _, j := range m.JobCompletedMessages {
		if j.RunnerName != "" { // empty when the job never had a runner
			r.Completed = append(r.Completed, j.RunnerName)
			r.Results[j.RunnerName] = describe(j.JobMessageBase, j.Result)
		}
	}
	report(r)
	return nil
}

func describe(j scaleset.JobMessageBase, result string) runner.Job {
	return runner.Job{
		Result: result, Repo: j.OwnerName + "/" + j.RepositoryName, Workflow: j.JobWorkflowRef,
		Name: j.JobDisplayName, Event: j.EventName, Run: j.WorkflowRunID,
		Queued: j.QueueTime, Began: j.RunnerAssignTime, Ended: j.FinishTime,
	}
}

func results(jobs []*scaleset.JobCompleted) []string {
	out := make([]string, len(jobs))
	for i, j := range jobs {
		out[i] = j.JobDisplayName + "=" + j.Result
	}
	return out
}

func (s *scaleSetSource) NewRunner(ctx context.Context, name string) (Registration, error) {
	jit, err := s.client.GenerateJitRunnerConfig(ctx, &scaleset.RunnerScaleSetJitRunnerSetting{Name: name, WorkFolder: "_work"}, s.setID)
	if err != nil {
		return Registration{}, err
	}
	if jit.Runner == nil || jit.EncodedJITConfig == "" {
		return Registration{}, errors.New("GitHub returned an incomplete runner configuration")
	}
	return Registration{ID: int64(jit.Runner.ID), JITConfig: secret.New(jit.EncodedJITConfig), Announced: true}, nil
}

func (s *scaleSetSource) RemoveRunner(ctx context.Context, id int64) error {
	err := s.client.RemoveRunner(ctx, id)
	switch {
	case errors.Is(err, scaleset.RunnerNotFoundError), errors.Is(err, scaleset.NotFoundError):
		return nil
	case errors.Is(err, scaleset.JobStillRunningError):
		return ErrBusy
	}
	return err
}
