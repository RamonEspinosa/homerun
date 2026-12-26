// Package backend chooses what isolates the jobs on this machine.
package backend

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/githubapi"
	"github.com/RamonEspinosa/homerun/internal/runner"
)

// Options choose between the production backend and a test.
type Options struct {
	Paths config.Paths
	Log   *slog.Logger
	// Notice, if set, tells the person at the terminal what a test waits for.
	Notice func(string)
	// TestRepos, if not empty, asks for the rootless test network, which serves
	// only these repos. The network block is checked in the same way.
	TestRepos []string
	// Service is set by the service, which must not wait for downloads.
	Service bool
	// GitHub returns a client with the current credential, to ask whether a job
	// may change its repo's cache. Without it, jobs get no cache. Only the
	// service may set it: caches have one owner.
	GitHub func() (*githubapi.Client, error)
}

// Room reports why there is no disk space for a job, or nil.
func Room(p config.Paths) error { return room(p) }

// Storage reports why the drive that jobs write to cannot be used, or nil. It
// never waits for that drive.
func Storage() error { return storage() }

// Leftovers lists the runners whose environments still run while the service
// is stopped.
func Leftovers(p config.Paths) ([]string, error) { return leftovers(p) }

// Running lists the runners whose environments are alive now, whether the service
// runs or not. Unlike the service's status, it needs no open network block.
func Running(p config.Paths) ([]string, error) { return running(p) }

// Remove ends every environment of this installation and deletes the backend's own
// files. The service must be stopped.
func Remove(ctx context.Context, p config.Paths) error { return remove(ctx, p) }

// ClearCaches deletes what jobs of a repo kept for later ones, or all of it for
// "". It returns false if that has to wait until the service uses the caches
// next; no job gets one before that.
func ClearCaches(p config.Paths, repo string) (bool, error) { return clearCaches(p, repo) }

// HasCaches reports whether ClearCaches would have anything to delete.
func HasCaches(p config.Paths, repo string) bool { return hasCaches(p, repo) }

// TartDir holds everything of the job VMs on a Mac, images included.
func TartDir(p config.Paths) string { return filepath.Join(p.StateDir, "mac") }

// none is the backend of a system without one.
type none struct{ why string }

func (n none) err() error                                         { return errors.New(n.why) }
func (n none) Name() string                                       { return "nothing" }
func (n none) Ready(context.Context) error                        { return n.err() }
func (n none) ProveBlocked(context.Context) (runner.Proof, error) { return runner.Proof{}, n.err() }
func (n none) Configure(runner.Setup) error                       { return n.err() }
func (n none) Start(context.Context, runner.Spec) (runner.Instance, error) {
	return nil, n.err()
}
func (none) Recover(context.Context) ([]runner.Instance, error) { return nil, nil }
func (none) JobStarted(string, runner.Job)                      {}
func (none) JobEnded(string, runner.Job)                        {}
func (none) DestroyAll(context.Context) error                   { return nil }
func (none) Close()                                             {}
