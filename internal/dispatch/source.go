// Package dispatch turns GitHub's queued jobs into single-use runners under one
// limit for the whole machine.
package dispatch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/actions/scaleset"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/githubapi"
	"github.com/RamonEspinosa/homerun/internal/runner"
	"github.com/RamonEspinosa/homerun/internal/secret"
)

// Provider is the GitHub side of dispatching. There are two: scale sets, and
// REST polling as the fallback. Neither knows about slots or VMs.
type Provider interface {
	// Allowed returns an error when a target may not send jobs here, above all
	// because it is public.
	Allowed(ctx context.Context, t config.Target) error
	// Open registers this machine with a target, or picks up its earlier
	// registration. replace permits deleting one that does not fit any more;
	// without it, that case returns ErrReplace.
	Open(ctx context.Context, t config.Target, o Options, replace bool) (Source, error)
	// Unregister removes what Open left at GitHub. Nothing there is fine. A
	// *GoneError means that there is nothing more to try.
	Unregister(ctx context.Context, t config.Target, o Options) error
}

// Options is what a registration depends on.
type Options struct {
	Name  string // of the scale set, and the prefix of runner names
	Label string
}

// ErrReplace means the registration must be recreated, which has to wait until
// the target's running jobs are done.
var ErrReplace = errors.New("the registration must be replaced")

// GoneError means that GitHub does not know the target, at least not for this
// credential, which else works. GitHub does not say which of the two it is.
type GoneError struct{ Target string }

func (e *GoneError) Error() string {
	return fmt.Sprintf("%s was deleted or renamed, or the credential no longer includes it. If it still exists, delete this machine's entry there under Settings > Actions > Runners", e.Target)
}

// orGone turns a failure into a GoneError if that is the reason.
func orGone(ctx context.Context, api *githubapi.Client, t config.Target, err error) error {
	if (githubapi.StatusOf(err) == http.StatusNotFound || errors.Is(err, scaleset.NotFoundError)) && api.Missing(ctx, t) {
		return &GoneError{t.ID()}
	}
	return err
}

// ErrBusy means a runner has a job and was not removed.
var ErrBusy = githubapi.ErrBusy

// Source is one target's open registration.
type Source interface {
	// Listen calls report with the target's needs until ctx ends or listening
	// fails. It must not let GitHub commit more jobs to this machine than offer
	// allows.
	Listen(ctx context.Context, offer func() Offer, report func(Report)) error
	NewRunner(ctx context.Context, name string) (Registration, error)
	// RemoveRunner removes a runner's registration, or returns ErrBusy. One
	// that is gone is fine.
	RemoveRunner(ctx context.Context, id int64) error
}

// lister is a Source that can also say which of this machine's runners are
// registered, by name.
type lister interface {
	Runners(ctx context.Context) (map[string]int64, error)
}

// dater is a Source that can look up when a job was queued. The messages about a
// job do not always say.
type dater interface {
	Queued(ctx context.Context, runner string, j runner.Job) (time.Time, error)
}

// waiter is a Source that can look which jobs of its repo wait at GitHub, for this
// source or another one: by ID, the one label that each asks for. Without an offer,
// GitHub does not say that jobs wait.
type waiter interface {
	Waiting(ctx context.Context) (map[int64]string, error)
}

// Offer is how many jobs a target may have here at the moment, counting those
// it already has. Changed is closed when the number is no longer current.
type Offer struct {
	Jobs    int
	Changed <-chan struct{}
	// Expecting is true while a runner has started and GitHub has not said yet
	// which job it runs, if Plan.Prompt asks for that.
	Expecting bool
}

// Registration is a runner GitHub is ready to give one job to.
type Registration struct {
	ID        int64
	JITConfig secret.Value
	// Announced means that Report.Jobs will say which job the runner got.
	Announced bool
}

// Report is what a source knows about its target.
type Report struct {
	// Wanted counts the target's jobs that need a runner or have one; -1 means
	// unchanged.
	Wanted int
	// Started and Completed name runners that got a job, or whose job ended.
	Started, Completed []string
	// Jobs describes the jobs that Started names, by runner name. Empty with
	// polling.
	Jobs map[string]runner.Job
	// Results holds what GitHub says about jobs that ended, by runner name. With
	// polling, it lacks the event and the workflow, and jobs that ended while the
	// service was down.
	Results map[string]runner.Job
	// Counted, if set, is when counting Wanted began: it leaves out every job
	// that ended before.
	Counted time.Time
}
