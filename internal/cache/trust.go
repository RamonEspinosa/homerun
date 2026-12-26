//go:build linux

package cache

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/RamonEspinosa/homerun/internal/githubapi"
	"github.com/RamonEspinosa/homerun/internal/runner"
)

// events start only code that is already on the branch they name.
var events = []string{"push", "schedule", "workflow_dispatch"}

// mayUpdate is the part of the decision that needs no further question: could a
// job like this ever change a cache? Its result is not looked at.
func mayUpdate(j runner.Job) error {
	if !slices.Contains(events, j.Event) {
		return fmt.Errorf("its event is %q", j.Event)
	}
	path, ref, _ := strings.Cut(j.Workflow, "@")
	if repo := j.Repo + "/"; len(path) <= len(repo) || !strings.EqualFold(path[:len(repo)], repo) {
		return errors.New("its workflow comes from another repo")
	}
	if !strings.HasPrefix(ref, "refs/heads/") {
		return errors.New("it did not run for a branch")
	}
	return nil
}

// GitHub is where the decision's facts come from.
type GitHub interface {
	DefaultBranch(ctx context.Context, repo string) (string, error)
	Run(ctx context.Context, repo string, id int64) (githubapi.Run, error)
}

// Repos says which repo a name means, and whether it is public.
type Repos interface {
	RepoID(ctx context.Context, repo string) (id int64, public bool, err error)
}

// Readable returns GitHub's number for a job's repo if the job may read caches at
// all. In a private repo that is every job. In a public one, a pull request holds a
// stranger's code, which could publish what a cache keeps, such as packages or images
// that need a login. So only jobs get one that could also fill it: those for code that
// is in the repo already. allowed is the number of the public repo that a person let in
// under this name, or 0.
func Readable(ctx context.Context, g Repos, j runner.Job, allowed int64) (int64, error) {
	if allowed != 0 { // without a question: strangers can send many jobs
		if err := mayUpdate(j); err != nil {
			return 0, fmt.Errorf("jobs that strangers can send get no cache in a public repo: %w", err)
		}
	}
	id, public, err := g.RepoID(ctx, j.Repo)
	if err != nil {
		return 0, err
	}
	if public && id != allowed {
		return 0, &githubapi.PublicError{Target: j.Repo, ID: id}
	}
	return id, nil
}

// Trusted returns nil only if GitHub says that the job succeeded and ran what is
// on the repo's default branch. Nothing here comes from the job's VM.
//
// The job message alone is not enough: for a reusable workflow, its ref names
// the called workflow, which may be on the default branch while the run itself
// is not. So the job must belong to the run's own workflow file, and the run must
// not call that file as well: a run for a tag named like the default branch
// would look the same. So jobs inside reusable workflows only read caches.
func Trusted(ctx context.Context, g GitHub, j runner.Job) error {
	if !strings.EqualFold(j.Result, "succeeded") {
		return fmt.Errorf("%w: its result is %q", errUntrusted, j.Result)
	}
	if err := mayUpdate(j); err != nil {
		return fmt.Errorf("%w: %w", errUntrusted, err)
	}
	branch, err := g.DefaultBranch(ctx, j.Repo)
	if err != nil {
		return err
	}
	run, err := g.Run(ctx, j.Repo, j.Run)
	if err != nil {
		return err
	}
	file, _, _ := strings.Cut(run.Path, "@")
	switch path, ref, _ := strings.Cut(j.Workflow, "@"); {
	case branch == "" || ref != "refs/heads/"+branch || run.HeadBranch != branch:
		return fmt.Errorf("%w: it did not run on the default branch", errUntrusted)
	case run.ID != j.Run || run.Event != j.Event:
		return fmt.Errorf("%w: GitHub's answers about its run differ", errUntrusted)
	case !strings.EqualFold(run.HeadRepository.FullName, j.Repo):
		return fmt.Errorf("%w: its code comes from another repo", errUntrusted)
	case file == "" || path[len(j.Repo)+1:] != file:
		return fmt.Errorf("%w: it belongs to a reusable workflow", errUntrusted)
	}
	for _, c := range run.Called {
		if called, _, _ := strings.Cut(c.Path, "@"); strings.EqualFold(called, j.Repo+"/"+file) {
			return fmt.Errorf("%w: its workflow is also used as a reusable one", errUntrusted)
		}
	}
	return nil
}

// errUntrusted is a final no, unlike a question GitHub did not answer.
var errUntrusted = errors.New("the job may not change the cache")
