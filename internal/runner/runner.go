// Package runner is the seam between dispatching jobs and isolating them: start
// one isolated runner, wait for it, destroy it.
//
// The Linux implementation (Firecracker, docs/vm-contract.md) and the Mac one
// (Tart) plug in here. Everything about GitHub stays on the other side.
package runner

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/RamonEspinosa/homerun/internal/secret"
)

// Spec describes one runner. It holds everything an implementation needs and
// nothing it should not have: the machine's GitHub credential is never in it.
type Spec struct {
	// Name is unique per runner and safe to use in file names.
	Name string
	// Target is the "owner/repo" or "org" the runner is registered with. It
	// comes from this machine's settings, never from the job, so it may choose
	// the cache. For an organization the repo is not known at this point.
	Target string
	// Pool is the kind of environment, on a machine with more than one: "" for
	// Linux, config.PoolMacOS, or the name of a size.
	Pool string
	// Size is what the service has set aside for the job, so it gets exactly that, also
	// if the settings have changed since. Without one, it is that of Setup.
	Size Size
	// JITConfig is GitHub's encoded single-use runner configuration, passed on
	// unchanged. Its work folder is "_work".
	JITConfig secret.Value
	// Public means that a stranger may have sent the job.
	Public bool
	// Announced means that JobStarted will follow. Without it, nothing is worth
	// waiting for: the job gets no cache.
	Announced bool
}

// Setup is what a backend needs to know before the first job, so that it can
// have an environment waiting for it.
type Setup struct {
	// Limit is the number of jobs at once.
	Limit    int
	CPUs     int // per job
	MemoryMB int // per job
	// Pools gives the size of other kinds of environment.
	Pools map[string]Size
	// Prestart asks to keep one environment waiting when memory allows.
	Prestart bool
	// Cache allows jobs to start with what earlier ones left. A change only
	// concerns jobs that start later.
	Cache bool
	// KeepRunner allows the backend to get newer versions of GitHub's runner by itself.
	KeepRunner bool
	// Targets lists every "owner/repo" or "org" that jobs may come from.
	Targets []string
}

// Size is what one environment gets.
type Size struct{ CPUs, MemoryMB int }

// Job is what GitHub reports about a job that started or ended. The runner cannot
// influence it, unlike anything that comes out of the job's environment.
type Job struct {
	// Result is GitHub's word for the outcome, such as "succeeded" or "failed".
	Result string
	Repo   string // "owner/repo"
	// Workflow is "owner/repo/path@ref". For pull requests, ref is not a branch.
	Workflow string
	Name     string // as shown on GitHub; the workflow's author chooses it
	Event    string // such as "push" or "pull_request"
	Run      int64
	// When it was queued, got its runner and ended. Zero means not known (yet).
	Queued time.Time `json:"queued,omitzero"`
	Began  time.Time `json:"began,omitzero"`
	Ended  time.Time `json:"ended,omitzero"`
}

// Backend starts isolated runners on this machine.
//
// One that keeps something of ended jobs also has the methods of Keeper.
type Backend interface {
	// Name says what isolates the jobs, for people.
	Name() string
	// Ready reports why runners cannot be started, or nil.
	Ready(ctx context.Context) error
	// ProveBlocked starts a throwaway runner environment without any GitHub
	// registration and tries to reach the host and its networks from inside.
	ProveBlocked(ctx context.Context) (Proof, error)
	// Configure is called after the gate opened, before the first Start, and
	// whenever the settings change. It returns quickly. After an error, such as
	// for a target the backend may not serve, the previous setup stays in force.
	Configure(s Setup) error
	// Start returns once the runner is running. It must refuse, by itself, when
	// its network block is not in place. After an error nothing is left behind.
	Start(ctx context.Context, s Spec) (Instance, error)
	// Recover returns the runners still present from before a restart of the
	// service, finished or not. Environments that were only waiting are not
	// among them.
	Recover(ctx context.Context) ([]Instance, error)
	// JobStarted passes on which job GitHub gave to the named runner. It comes
	// soon after the start, or never: with polling, or after a restart of the
	// service. Its Result is empty. It returns quickly.
	JobStarted(name string, j Job)
	// JobEnded passes on GitHub's result for the job of the named runner. It may
	// come before or after the runner's end, even after Destroy, or never: when
	// the service was down. With polling, Event and Workflow are empty. It returns
	// quickly.
	JobEnded(name string, j Job)
	// DestroyAll ends every environment of this installation, running jobs included.
	DestroyAll(ctx context.Context) error
	// Close is called when the service stops. It ends what only waits for jobs;
	// running jobs go on.
	Close()
}

// PoolChecker is a Backend with several kinds of environment, of which some may
// be missing. The others must run nevertheless.
type PoolChecker interface {
	// PoolReady reports why no job of a pool can run, or nil. It is called
	// often, so it must be quick.
	PoolReady(pool string) error
	// Held is how many places of a pool are taken without a job, such as by a test
	// in another process. It must be quick, too.
	Held(pool string) int
}

// Preparer is a Backend that can lack something which it gets by itself, once the
// network block is proven, and without which no job may start.
type Preparer interface {
	// Prepare gets it, which can take minutes, or says why that failed. It returns at
	// once if nothing is missing. A backend of the service never waits: Prepare then only
	// says that something is missing, and Preparing whether it is still at it.
	Prepare(ctx context.Context) error
	Preparing() bool
}

// ImagePreparer is a Backend that can get what an image lacks before that replaces the
// present one, so that no job has to wait for it.
type ImagePreparer interface {
	// PrepareImage does it for the image in a folder, which can take minutes. While
	// patient, jobs come first. The error is ErrNotNow or ErrUnfit, or neither if it is
	// worth another try later.
	PrepareImage(ctx context.Context, dir string, patient bool) error
}

// ErrPreparing is the answer of Prepare while a backend of the service is still at it.
var ErrPreparing = errors.New("it is being downloaded and tried in a VM")

// ErrNotNow means that nothing was tried, or that a job came. ErrUnfit means that the
// same would fail again, whenever it is tried.
var (
	ErrNotNow = errors.New("this has to wait")
	ErrUnfit  = errors.New("GitHub's runner for it cannot be used")
)

// StorageChecker is a Backend whose environments may be on a drive that can go
// missing.
type StorageChecker interface {
	// Storage reports why that drive cannot be used now, or nil. It is called
	// often, so it must be quick.
	Storage() error
}

// BlockChecker is a Backend whose network block can be lost, and come back, after it
// was proven. It starts nothing meanwhile.
type BlockChecker interface {
	// Blocked reports why the block is not in place now, or nil. It is called
	// often, so it must be quick.
	Blocked(ctx context.Context) error
}

// Instance is one started runner. It must survive the end of the service's own
// process, so that restarts and updates do not interrupt jobs.
type Instance interface {
	Name() string // Spec.Name
	// Wait blocks until the runner's environment has ended (for a VM: its
	// process exited) or ctx ends. The error says why the environment failed,
	// not whether the job passed: the job controls the guest, so only GitHub
	// knows that.
	Wait(ctx context.Context) error
	// Destroy stops the environment if needed and deletes everything it leaves
	// behind. It may be called at any time, and more than once.
	Destroy(ctx context.Context) error
}

// Ended is an error of Instance.Wait for an environment that this machine ended,
// or that ended before its job did. Why is in this program's own words and may be
// kept; Err, if set, may repeat what the job's environment said, so it may not.
type Ended struct {
	Why string
	Err error
	// At is set if the job may have been over by then: when the environment ended.
	At time.Time
}

func (e *Ended) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return e.Why
}

func (e *Ended) Unwrap() error { return e.Err }

// What a job had of a cache. Anything else means not known.
const (
	CacheUsed  = "used"
	CacheEmpty = "empty" // it got one without anything from earlier jobs
	CacheNone  = "none"
)

// CacheUser is an Instance that can say what its job had of a cache. That may be
// the environment's own word, so it is for people only.
type CacheUser interface {
	CacheUse() string
}

// AllEnded is why jobs end with DestroyAll.
const AllEnded = "all jobs were ended, because the network block did not work"

// Sized is an Instance that knows what it takes up, also after a restart of the
// service, when the settings may say something else.
type Sized interface {
	Size() Size
}

// Lister is a Backend that can name the jobs that run in environments of this
// installation, by runner, also before Recover. Those it is not sure of are left out.
// It is for just before DestroyAll: it can cost a job that is ending its cache.
type Lister interface {
	RunningJobs() (map[string]Job, error)
}

// Described is an Instance that still knows, after a restart of the service, what
// GitHub said about its job, unless that had ended.
type Described interface {
	Described() (j Job, known bool)
}

// Asker is an Instance that can say that its job seems to have begun and now waits
// for JobStarted. The job controls that claim, so it may only make the service
// ask GitHub sooner; it decides nothing.
type Asker interface {
	Asks() <-chan struct{}
}

// Probe is one attempt to reach something from inside a job's environment.
type Probe struct {
	Address string `json:"address"`
	Reached bool   `json:"reached"`
}

// Proof is the outcome of ProveBlocked. Its zero value proves nothing.
type Proof struct {
	Internet  []Probe `json:"internet"`  // must be reached, or the rest means nothing
	Host      []Probe `json:"host"`      // this machine, on each of its addresses
	Home      []Probe `json:"home"`      // the home network, such as the router
	Tailscale []Probe `json:"tailscale"` // 100.64.0.0/10
	IPv6      []Probe `json:"ipv6"`      // any address
}

// ErrRefused is wrapped by Instance.Wait when the environment says that GitHub
// turned its runner away as too old. A job can forge that, so it may only explain
// and delay, and only while GitHub has not reported a job for the runner.
var ErrRefused = errors.New("GitHub refuses the runner as too old, so jobs cannot start")

// ErrUnprepared is wrapped when the reason not to run jobs is that Preparer failed. The
// network block works then.
var ErrUnprepared = errors.New("GitHub's runner is not here yet")

// ErrGateClosed is wrapped by every reason not to run jobs.
var ErrGateClosed = errors.New("jobs are off")

// ErrExposed is also wrapped when the reason is that a job can reach what it
// must not. Jobs that are still running are then exposed, too.
var ErrExposed = errors.New("the network block does not work")

// Gate is the hard condition for running real jobs. It returns nil only when a
// real environment was started and every forbidden address was tried from inside
// and not reached, and the backend has all that a job needs. Anything missing or
// uncertain keeps it closed.
func Gate(ctx context.Context, b Backend) error {
	if b == nil {
		return fmt.Errorf("%w: there is nothing to isolate them with", ErrGateClosed)
	}
	if err := b.Ready(ctx); err != nil {
		return fmt.Errorf("%w: %w", ErrGateClosed, err)
	}
	p, err := b.ProveBlocked(ctx)
	if err != nil {
		return fmt.Errorf("%w: the network block could not be checked: %w", ErrGateClosed, err)
	}
	if err := p.Check(); err != nil {
		return fmt.Errorf("%w: %w", ErrGateClosed, err)
	}
	if b, ok := b.(Preparer); ok {
		if err := b.Prepare(ctx); err != nil {
			return fmt.Errorf("%w: %w: %w", ErrGateClosed, ErrUnprepared, err)
		}
	}
	return nil
}

// Check returns nil only for a complete proof that the block works.
func (p Proof) Check() error {
	groups := []struct {
		name   string
		probes []Probe
	}{{"this machine", p.Host}, {"the home network", p.Home}, {"Tailscale", p.Tailscale}, {"IPv6", p.IPv6}}
	// First what was reached: no gap elsewhere makes that harmless.
	var open []string
	for _, group := range groups {
		for _, probe := range group.probes {
			if probe.Reached { // one example of each is enough
				open = append(open, fmt.Sprintf("%s (%s)", group.name, probe.Address))
				break
			}
		}
	}
	if len(open) > 0 {
		return fmt.Errorf("%w: a job can reach %s", ErrExposed, strings.Join(open, ", "))
	}
	if len(p.Internet) == 0 {
		return fmt.Errorf("the network check did not try the internet")
	}
	for _, i := range p.Internet {
		if !i.Reached {
			return fmt.Errorf("a job could not reach the internet (%s), so the network check proves nothing", i.Address)
		}
	}
	for _, group := range groups {
		if len(group.probes) == 0 {
			return fmt.Errorf("the network check did not try %s", group.name)
		}
	}
	return nil
}

// Keeper is a Backend that keeps caches for later jobs.
type Keeper interface {
	// Saving reports whether a cache is still being saved after its job. Closing
	// the backend waits for what is being written, but drops what is undecided.
	Saving() bool
	// Refused says, for people, whose caches are not kept because they are too large.
	Refused() []string
	// MakeRoom deletes caches if that is needed to have so much disk space.
	MakeRoom(needMB int)
}
