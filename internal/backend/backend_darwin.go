package backend

import (
	"context"
	"log/slog"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/disk"
	"github.com/RamonEspinosa/homerun/internal/runner"
	"github.com/RamonEspinosa/homerun/internal/tart"
)

// New returns the backend for this system. There is no network for testing on a
// Mac: the real one needs nothing that a test could do without.
func New(o Options) runner.Backend {
	if len(o.TestRepos) > 0 {
		return none{"a Mac has no test network; leave --unsafe-test-network out"}
	}
	return tart.New(tart.Options{Dir: TartDir(o.Paths), Log: o.Log, Notice: o.Notice})
}

func quiet(p config.Paths) *tart.Backend {
	return tart.New(tart.Options{Dir: TartDir(p), Log: slog.New(slog.DiscardHandler)})
}

func room(p config.Paths) error {
	_, err := disk.Room(p.StateDir, "a job", tart.JobDiskMB, disk.KeepMB)
	return err
}

func leftovers(p config.Paths) ([]string, error) { return quiet(p).Jobs(), nil }

func running(p config.Paths) ([]string, error) { return quiet(p).Jobs(), nil }

func remove(ctx context.Context, p config.Paths) error {
	b := quiet(p)
	if err := b.DestroyAll(ctx); err != nil {
		return err
	}
	return b.Forget()
}

// Mac VMs keep nothing between jobs yet.
func clearCaches(config.Paths, string) (bool, error) { return true, nil }
func hasCaches(config.Paths, string) bool            { return false }

func storage() error { return nil }
