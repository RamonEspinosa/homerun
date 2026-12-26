package backend

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/cache"
	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/disk"
	"github.com/RamonEspinosa/homerun/internal/firecracker"
	"github.com/RamonEspinosa/homerun/internal/ghrunner"
	"github.com/RamonEspinosa/homerun/internal/image"
	"github.com/RamonEspinosa/homerun/internal/network"
	"github.com/RamonEspinosa/homerun/internal/network/block"
	"github.com/RamonEspinosa/homerun/internal/network/jailed"
	"github.com/RamonEspinosa/homerun/internal/network/rootless"
	"github.com/RamonEspinosa/homerun/internal/runner"
)

// New returns the backend for this system.
func New(o Options) runner.Backend {
	if len(o.TestRepos) > 0 {
		return build(o.Paths, "test-vms", "", testNetwork(o.Paths, o.TestRepos), o.Log, caches(o, "test-vms"), o.Service)
	}
	return real{build(o.Paths, "job-vms", block.State, production(), o.Log, caches(o, "job-vms"), o.Service), o}
}

// real is the production backend. VMs of an earlier test must not go on beside
// it: nothing watches them, and their network is weaker.
type real struct {
	*firecracker.Backend
	o Options
}

func (b real) Recover(ctx context.Context) ([]runner.Instance, error) {
	test := all(b.o.Paths)[1]
	if left, _ := test.Jobs(); len(left) > 0 {
		b.o.Log.Warn("ending what is left of a run with the test network", "runners", left)
	}
	if err := test.DestroyAll(ctx); err != nil {
		return nil, fmt.Errorf("ending the VMs of the test network: %w", err)
	}
	return b.Backend.Recover(ctx)
}

// production is the network that jobs normally use.
func production() network.Network { return jailed.New() }

func testNetwork(p config.Paths, repos []string) network.Network {
	slirp := func() (string, error) { return image.Tool(filesDir("TOOLS_DIR", p, "tools"), "slirp4netns") }
	return rootless.New(filepath.Join(p.StateDir, "test-vms", "net"), slirp, repos)
}

// caches opens the jobs' cache disks. Without them, jobs are only slower.
func caches(o Options, dir string) *cache.Store {
	if o.GitHub == nil {
		return nil
	}
	path := filepath.Join(o.Paths.StateDir, dir, firecracker.CacheDir)
	if len(o.TestRepos) == 0 {
		if err := jailed.Storage(); err != nil {
			o.Log.Error("no caches without the drive for job VMs", "error", err)
			return nil // the service starts anew when it is back
		}
		if unused := path; cacheDir(o.Paths) != unused {
			path = cacheDir(o.Paths)
			if err := os.RemoveAll(unused); err != nil { // nothing would ever make room there
				o.Log.Warn("could not delete the caches of before", "error", err)
			}
		}
	}
	err := os.MkdirAll(path, 0o700)
	var limit, most, size int
	if err == nil {
		limit, most, size, err = cache.Sizes(path, firecracker.MaxScratchMB)
	}
	var s *cache.Store
	if err == nil {
		s, err = cache.Open(cache.Options{Dir: path, LimitMB: limit, MaxMB: most, DiskMB: size, KeepDiskMB: disk.KeepMB, Log: o.Log,
			Trusted: func(ctx context.Context, j runner.Job) error {
				api, err := o.GitHub()
				if err != nil {
					return err
				}
				return cache.Trusted(ctx, api, j)
			},
			RepoID: func(ctx context.Context, j runner.Job) (int64, error) {
				api, err := o.GitHub()
				if err != nil {
					return 0, err
				}
				set, err := config.Load(o.Paths)
				if err != nil {
					return 0, err
				}
				return cache.Readable(ctx, api, j, set.PublicID(j.Repo))
			}})
	}
	if err != nil {
		o.Log.Error("jobs run without caches", "error", err)
		return nil
	}
	return s
}

// cacheDir is where the caches of jobs are. They are linked into the VMs' folders,
// so they must be in the same mount: if those are elsewhere, as on a drive of
// their own, next to them.
func cacheDir(p config.Paths) string {
	if apart(p.StateDir, vmFiles) {
		return filepath.Join(vmFiles, firecracker.CacheDir)
	}
	return filepath.Join(p.StateDir, "job-vms", firecracker.CacheDir)
}

// vmFiles is the user's own folder next to the VMs' folders; replaced in tests.
var vmFiles = filepath.Join(block.State, "images")

// apart reports that no file can be linked from one folder into the other. Only
// trying shows it: two mounts of one file system look the same, but allow no
// links between them.
func apart(from, to string) bool {
	f, err := os.CreateTemp(from, ".link-*")
	if err != nil {
		return false
	}
	defer os.Remove(f.Name())
	defer f.Close()
	link := filepath.Join(to, filepath.Base(f.Name()))
	defer os.Remove(link)
	return errors.Is(os.Link(f.Name(), link), syscall.EXDEV)
}

func clearCaches(p config.Paths, repo string) (bool, error) {
	if err := jailed.Storage(); err != nil {
		return false, fmt.Errorf("the caches cannot be cleared: %w", err)
	}
	all := true
	for _, dir := range cacheDirs(p) {
		done, err := cache.Clear(dir, repo)
		if err != nil {
			return false, err
		}
		all = all && done
	}
	return all, nil
}

func cacheDirs(p config.Paths) []string {
	return []string{cacheDir(p), filepath.Join(p.StateDir, "test-vms", firecracker.CacheDir)}
}

func hasCaches(p config.Paths, repo string) bool {
	return slices.ContainsFunc(cacheDirs(p), func(dir string) bool { return cache.Found(dir, repo) })
}

// build keeps the two networks' VMs in folders of their own, so that neither
// ever picks up a VM of the other. on is a folder on the disk that the VMs write
// to, if that may be another one than for the rest.
func build(p config.Paths, dir, on string, n network.Network, log *slog.Logger, c *cache.Store, service bool) *firecracker.Backend {
	files := func(dir string) (f firecracker.Files, err error) {
		if f.Image, err = image.Open(dir); err != nil {
			return f, err
		}
		f.Firecracker, err = image.Tool(filesDir("TOOLS_DIR", p, "tools"), "firecracker")
		return f, err
	}
	return firecracker.New(firecracker.Options{
		Net: n, Dir: filepath.Join(p.StateDir, dir), Disk: on, Log: log, KeepDiskMB: disk.KeepMB, Cache: c,
		Runners: ghrunner.Open(ghrunner.Dir(p)),
		Files:   func() (firecracker.Files, error) { return files(imageDir(p)) },
		FilesIn: files,
		Service: service,
	})
}

// filesDir is where files that VMs start from are found: a folder named in the
// environment, or the one that a download will fill.
func filesDir(env string, p config.Paths, name string) string {
	if v := os.Getenv(app.Env(env)); v != "" {
		if abs, err := filepath.Abs(v); err == nil {
			return abs
		}
	}
	return filepath.Join(p.StateDir, name)
}

func imageDir(p config.Paths) string { return filesDir("IMAGE_DIR", p, filepath.Base(image.Dir(p))) }

func storage() error { return jailed.Storage() }

func room(p config.Paths) error {
	on := block.State
	if _, err := os.Stat(on); err != nil { // not installed, as with the test network
		on = p.StateDir
	}
	_, err := disk.Room(on, "a job", firecracker.JobDiskMB, disk.KeepMB)
	return err
}

// all returns a backend for each network, to clean up after both: first the
// production one, then the test one.
func all(p config.Paths) []*firecracker.Backend {
	log := slog.New(slog.DiscardHandler)
	return []*firecracker.Backend{
		build(p, "job-vms", block.State, production(), log, nil, false),
		build(p, "test-vms", "", testNetwork(p, nil), log, nil, false),
	}
}

func leftovers(p config.Paths) ([]string, error) {
	var out []string
	var errs []error
	for _, b := range all(p) {
		jobs, err := b.Jobs()
		out, errs = append(out, jobs...), append(errs, err)
	}
	return out, errors.Join(errs...)
}

func running(p config.Paths) ([]string, error) {
	var out []string
	var errs []error
	for _, b := range all(p) {
		jobs, err := b.Running()
		out, errs = append(out, jobs...), append(errs, err)
	}
	return out, errors.Join(errs...)
}

func remove(ctx context.Context, p config.Paths) error {
	var errs []error
	for _, b := range all(p) {
		err := b.DestroyAll(ctx)
		if err == nil {
			err = b.Forget()
		}
		errs = append(errs, err)
	}
	errs = append(errs, image.Uninstall(image.Dir(p)), ghrunner.Uninstall(ghrunner.Dir(p)))
	for _, dir := range []string{"test-vms/net", "test-vms", "job-vms"} {
		_ = os.Remove(filepath.Join(p.StateDir, dir)) // only if nothing is left in it
	}
	return errors.Join(errs...)
}
