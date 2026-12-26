//go:build linux

package firecracker

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/RamonEspinosa/homerun/internal/cache"
	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/disk"
	"github.com/RamonEspinosa/homerun/internal/ghrunner"
	"github.com/RamonEspinosa/homerun/internal/image"
	"github.com/RamonEspinosa/homerun/internal/kvm"
	"github.com/RamonEspinosa/homerun/internal/network"
	"github.com/RamonEspinosa/homerun/internal/network/proof"
	"github.com/RamonEspinosa/homerun/internal/runner"
)

const (
	// JobDiskMB must be free for a job to start. Its scratch disk gets all that is
	// free, up to a limit.
	JobDiskMB    = 1024
	checkDiskMB  = 512
	MaxScratchMB = 16 << 10
	// The guard acts this much early, because disks are fast.
	guardMarginMB = 256
	guardEvery    = time.Second

	// A waiting VM must leave this much memory free for everything else.
	keepMemoryMB = 1024
	// A waiting VM is replaced after this time, so that it is never stale.
	waitingAge = time.Hour
	// clocksApart is how far the wall clock may move against the time awake while
	// a VM waits. More means that the machine slept or its clock was set, so the
	// VM's own clock may be wrong, and GitHub refuses runners for that.
	clocksApart = time.Minute
	// How long to leave waiting VMs alone after one failed to start.
	waitingRetry = time.Minute

	checkMemoryMB = 1024
	checkTime     = 3 * time.Minute
)

// Files are the checked files VMs start from.
type Files struct {
	Image       image.Image
	Firecracker string
}

// Options configure New.
type Options struct {
	Net network.Network
	// Files finds and checks the files. It is called before every VM.
	Files func() (Files, error)
	// FilesIn does the same with the image in another folder.
	FilesIn func(dir string) (Files, error)
	// Service means that Prepare must not wait.
	Service bool
	// Dir holds what must be remembered across restarts, and kept consoles.
	Dir string
	// Disk is a folder on the disk that VMs write to. Empty means Dir.
	Disk string
	Log  *slog.Logger
	// KeepDiskMB is never used up by jobs: at that point they are ended.
	KeepDiskMB int
	// Cache holds the jobs' cache disks. Without it, jobs get none.
	Cache *cache.Store
	// Runners holds newer versions of GitHub's runner than the image's. Without it,
	// jobs get that one.
	Runners *ghrunner.Store
}

// Backend implements runner.Backend.
type Backend struct {
	o         Options
	ctx       context.Context // of the background work
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	poke      chan struct{} // wakes the background work
	started   sync.Once
	slowDisks sync.Once                      // warns that VMs cannot use asyncEngine
	grace     time.Duration                  // graceTime, but for tests
	again     time.Duration                  // endTime, but for tests: between tries to end a VM
	write     func(path string, v any) error // config.WriteJSON, but for tests

	jobKnown, jobKnownCached, attachTime time.Duration // the constants, but for tests

	ages  func(since time.Time) (awake, wall time.Duration) // the function, but for tests
	check func(context.Context) (*proof.Check, error)       // proof.New, but for tests

	mu       sync.Mutex
	setup    *runner.Setup // nil until Configure
	proven   bool          // the network block passed its check in this process
	vms      map[string]*vm
	waiting  *vm
	booting  chan struct{} // closed when the waiting VM being started is up or failed
	notUntil time.Time
	reason   string                // why no VM waits, as last logged
	jobs     map[string]runner.Job // what GitHub said about started jobs, by runner

	runnerTimes runnerTimes                                           // the default, but for tests
	latest      func(context.Context) (ghrunner.Release, error)       // ghrunner.Latest, but for tests
	fetch       func(context.Context, ghrunner.Release, string) error // Release.Fetch, but for tests
	keeping     sync.Once                                             // starts keepRunners
	pokeRunners chan struct{}                                         // wakes it
	lacking     string                                                // why there is no first runner, as last logged; used by it alone
	firstSince  time.Time                                             // when the runner of a newer image began to wait; the same
	jitter      time.Duration                                         // used by it alone, as is the next
	makeAfter   time.Time                                             // no try to get a runner before this
	runnersMu   sync.Mutex                                            // held while what is known about runners changes; taken before mu
	runners     ghrunner.State                                        // what is known
	firstAfter  time.Time                                             // no try to get a first runner before this, because of the next
	firstErr    error
	firstHad    bool                                        // another one was here then
	preparing   bool                                        // in the background
	unable      map[string]bool                             // by image version: it takes no other runner than its own
	trials      map[string]*trial                           // by the runner's name
	holder      *vm                                         // that has runners.Next, or is about to
	making      bool                                        // of a runner, in VMs of its own
	abort       func()                                      // ends the making
	stopMaking  func()                                      // set if that gives way to a job
	withdrawn   func(context.Context, string) (bool, error) // ghrunner.Withdrawn, but for tests
}

var _ runner.Backend = (*Backend)(nil)

// New returns a backend that has not started anything.
func New(o Options) *Backend {
	if o.Disk == "" {
		o.Disk = o.Dir
	}
	b := &Backend{o: o, vms: map[string]*vm{}, jobs: map[string]runner.Job{}, poke: make(chan struct{}, 1), grace: graceTime, again: endTime, write: config.WriteJSON,
		runnerTimes: defaultRunnerTimes, latest: ghrunner.Latest, trials: map[string]*trial{}, unable: map[string]bool{}, pokeRunners: make(chan struct{}, 1),
		withdrawn: ghrunner.Withdrawn,
		fetch:     func(ctx context.Context, r ghrunner.Release, to string) error { return r.Fetch(ctx, to) },
		jobKnown:  jobKnown, jobKnownCached: jobKnownCached, attachTime: attachTime, ages: ages, check: proof.New}
	b.ctx, b.cancel = context.WithCancel(context.Background())
	if o.Runners != nil {
		b.runners = o.Runners.Read()
	}
	return b
}

func (b *Backend) Name() string { return "Firecracker, " + b.o.Net.Name() }

// Storage implements runner.StorageChecker, if the network keeps VMs on a drive.
func (b *Backend) Storage() error {
	if n, ok := b.o.Net.(runner.StorageChecker); ok {
		return n.Storage()
	}
	return nil
}

// Blocked implements runner.BlockChecker.
func (b *Backend) Blocked(ctx context.Context) error { return b.o.Net.Ready(ctx) }

func (b *Backend) Ready(ctx context.Context) error {
	if err := kvm.Check(); err != nil {
		return err
	}
	if err := b.o.Net.Ready(ctx); err != nil {
		return err
	}
	_, err := b.o.Files()
	return err
}

// mark is in the names of this installation's VMs. The production network is one
// for the whole machine, so it also lists those of installations with other folders.
func (b *Backend) mark() string {
	sum := sha256.Sum256([]byte(b.o.Dir))
	return "vm-" + hex.EncodeToString(sum[:3]) + "-"
}

func (b *Backend) newID() string { return b.mark() + strings.ToLower(rand.Text()[:10]) }

// ProveBlocked runs the network check in a VM of its own.
func (b *Backend) ProveBlocked(ctx context.Context) (runner.Proof, error) { return b.prove(ctx, nil) }

// prove is ProveBlocked with other files than those of jobs, if not nil. Then it does not
// let jobs run.
func (b *Backend) prove(ctx context.Context, files *Files) (runner.Proof, error) {
	ctx, cancel := context.WithTimeout(ctx, checkTime)
	defer cancel()
	c, err := b.check(ctx)
	if err != nil {
		return runner.Proof{}, err
	}
	defer c.Close()
	output, err := b.runScriptWith(ctx, script{text: c.Script(), cpus: 1, memoryMB: checkMemoryMB, public: c.Public(), files: files})
	if err != nil {
		return runner.Proof{}, err
	}
	p, err := c.Finish(output)
	if err != nil {
		return runner.Proof{}, err
	}
	// A repeated check that could not be made changes nothing here: whether to
	// go on is the caller's decision. One that finds a hole stops new jobs.
	if err := p.Check(); err == nil || errors.Is(err, runner.ErrExposed) {
		b.mu.Lock()
		b.proven = err == nil && (files == nil || b.proven)
		b.mu.Unlock()
	}
	return p, nil
}

// script is one of our own for a VM.
type script struct {
	text           string
	idle           bool // none, and no job yet either
	cpus, memoryMB int
	public         netip.Addr       // see boot
	runner         *ghrunner.Runner // to put in the place of the image's
	runnerDisk     string           // where it is, if not in its place yet
	files          *Files           // to start from, if not those of jobs
	// source is a file that the VM reads as /dev/vdd, to fill the disk /dev/vdc. taken
	// gets the output and that disk once the VM has ended.
	source string
	taken  func(output, made string) error
}

// presentRunner is the one that jobs get now, if it is not the image's.
func (b *Backend) presentRunner() *ghrunner.Runner {
	f, err := b.o.Files()
	if err != nil || b.o.Runners == nil {
		return nil
	}
	_, r := b.o.Runners.Read().Best(ownRunner(f))
	if r == nil || b.o.Runners.Usable(r) != nil {
		return nil
	}
	return r
}

// runScriptWith runs a script in a fresh VM and returns its output.
func (b *Backend) runScriptWith(ctx context.Context, s script) (string, error) {
	b.guard()
	v, err := b.bootFor(ctx, self(), b.newID(), s.cpus, s.memoryMB, s)
	if err != nil {
		return "", err
	}
	defer func() {
		clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		v.c.Close()
		if err := v.remove(clean); err != nil {
			b.o.Log.Error("could not remove the VM of a check", "vm", v.ID, "error", err)
		}
	}()
	if err := v.run(ctx, request{Script: s.text}); err != nil {
		return "", v.explain(ctx, err)
	}
	var out strings.Builder
	_, err = v.c.expect(ctx, "finished", func(s string) {
		if out.Len() < consoleCap {
			out.WriteString(s)
		}
	})
	if err != nil {
		err = v.explain(ctx, err)
	}
	if err == nil && s.taken != nil {
		v.c.Close() // it powers off once it is heard
		end, cancel := context.WithTimeout(ctx, endTime)
		defer cancel()
		if err = b.o.Net.Wait(end, v.ID); err == nil {
			err = s.taken(strings.TrimSpace(out.String()), filepath.Join(v.Dir, madeFile))
		}
	}
	return out.String(), err
}

func (b *Backend) Configure(s runner.Setup) error {
	for _, t := range s.Targets {
		if err := b.o.Net.Allow(t); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(b.o.Dir, 0o700); err != nil {
		return err
	}
	s.Targets = slices.Clone(s.Targets)
	b.mu.Lock()
	b.setup, b.notUntil = &s, time.Time{}
	if !s.KeepRunner && b.abort != nil {
		b.abort()
	}
	b.mu.Unlock()
	b.guard()
	b.keepRunners()
	b.wake()
	return nil
}

// Start gives the job to the waiting VM, or boots one.
func (b *Backend) Start(ctx context.Context, s runner.Spec) (runner.Instance, error) {
	if err := b.o.Net.Allow(s.Target); err != nil {
		return nil, err
	}
	if err := b.o.Net.Ready(ctx); err != nil {
		return nil, err
	}
	v, err := b.take(ctx, s.Size)
	if err != nil {
		return nil, err
	}
	began := time.Now()
	fail := func(err error) (runner.Instance, error) {
		v.keepConsole()
		clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		v.c.Close()
		return nil, errors.Join(err, v.remove(clean))
	}
	// First the note, then the job: a restart must never take it for an idle VM.
	b.mu.Lock() // JobEnded looks for it
	v.Runner, v.Target, v.Public = s.Name, s.Target, s.Public
	b.mu.Unlock()
	if err := v.save(); err != nil {
		return fail(err)
	}
	if !v.late || !s.Announced {
		v.setUse(runner.CacheNone)
	}
	b.watchRunner(s.Name, &trial{version: v.RunnerVersion, heard: !s.Announced})
	if err := v.run(ctx, request{JITConfig: s.JITConfig.Reveal(), LateCache: v.late && s.Announced}); err != nil {
		return fail(v.explain(ctx, err))
	}
	b.o.Log.Info("VM took a job", "vm", v.ID, "runner", s.Name, "vm_age", began.Sub(v.Created).Round(100*time.Millisecond),
		"handover", time.Since(began).Round(100*time.Millisecond))
	b.wake()
	return v, nil
}

// take returns a VM of that size (none means the usual one) that is ready for a job and
// belongs to the caller. The waiting VM has the usual size; others are booted first.
func (b *Backend) take(ctx context.Context, size runner.Size) (*vm, error) {
	for {
		b.mu.Lock()
		if b.setup == nil || !b.proven {
			b.mu.Unlock()
			return nil, errors.New("the network block was not checked, so no job may start")
		}
		setup := *b.setup
		if size == (runner.Size{}) {
			size = runner.Size{CPUs: setup.CPUs, MemoryMB: setup.MemoryMB}
		}
		if up := b.booting; up != nil { // sooner ready than a new one
			b.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-up:
			}
			continue
		}
		v := b.waiting
		if v == nil || v.Size() != size {
			if b.stopMaking != nil && b.memoryFor(size.MemoryMB) != "" {
				b.stopMaking()
			}
			if v == nil || b.memoryFor(size.MemoryMB) == "" {
				b.mu.Unlock()
				return b.boot(ctx, b.newID(), size.CPUs, size.MemoryMB)
			}
			b.waiting = nil // it would take the memory that this job needs
			b.mu.Unlock()
			b.drop(v)
			continue
		}
		b.waiting = nil
		v.idle = false
		// Its new runner may have lost its place or its turn meanwhile.
		version, _ := b.pick(v.img, v)
		n := b.runners.Next
		lost := n != nil && v.RunnerVersion == n.Version && version != n.Version
		b.mu.Unlock()
		// It was given its disk when it booted; the space may be gone since.
		_, err := disk.Room(b.o.Disk, "a job", JobDiskMB, b.o.KeepDiskMB)
		if err == nil && !lost && v.fresh(setup) && v.alive(ctx) {
			return v, nil
		}
		b.drop(v)
	}
}

// fits reports whether a waiting VM is what the setup asks for.
func (v *vm) fits(s runner.Setup) bool {
	return v.CPUs == s.CPUs && v.MemoryMB == s.MemoryMB && v.fresh(s)
}

// current reports whether a waiting VM has the runner that a new one would get. Callers
// hold mu.
func (b *Backend) current(v *vm) bool {
	version, _ := b.pick(v.img, v)
	return b.o.Runners == nil || v.RunnerVersion == version
}

// fresh is fits for a VM of any size.
func (v *vm) fresh(s runner.Setup) bool {
	awake, wall := v.b.ages(v.Created)
	return v.cached == v.b.caches(s) && v.version == v.b.version() && awake < waitingAge && (wall-awake).Abs() < clocksApart
}

// version names the parts that VMs are started with now. After setup replaced them,
// such as for a security fix, no job may get a VM from before.
func (b *Backend) version() string {
	if n, ok := b.o.Net.(network.Versioned); ok {
		return n.Version()
	}
	return ""
}

// ages is the time since then by two clocks: one stands still while the machine
// sleeps, and the other is what people see.
func ages(since time.Time) (awake, wall time.Duration) {
	now := time.Now()
	return now.Sub(since), now.Round(0).Sub(since.Round(0))
}

// alive reports whether a waiting VM is still there: the guest sends nothing
// while it waits, but a VM that ended closes the connection.
func (v *vm) alive(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Millisecond)
	defer cancel()
	_, err := v.c.next(ctx)
	_ = v.c.SetReadDeadline(time.Time{})
	return errors.Is(err, context.DeadlineExceeded)
}

// drop removes a VM that has no job.
func (b *Backend) drop(v *vm) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	v.c.Close()
	if err := v.remove(ctx); err != nil {
		b.o.Log.Error("could not remove a waiting VM", "vm", v.ID, "error", err)
	}
}

func (b *Backend) track(v *vm) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.vms[v.ID] = v
}

// untrack forgets a VM that is gone, so that nothing writes its record again.
func (b *Backend) untrack(v *vm) error {
	b.mu.Lock()
	if b.holder == v {
		b.holder = nil
	}
	b.mu.Unlock()
	v.noting.Lock()
	defer v.noting.Unlock()
	if err := os.Remove(b.recordFile(v.ID)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	v.gone = true
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.vms, v.ID)
	b.runnerGone(v.Runner)
	return nil
}

func (b *Backend) wake() {
	select {
	case b.poke <- struct{}{}:
	default:
	}
}

// guard starts the background work: watching the disk, and keeping a VM waiting.
func (b *Backend) guard() {
	b.started.Do(func() {
		b.wg.Go(func() {
			tick := time.NewTicker(guardEvery)
			defer tick.Stop()
			for {
				select {
				case <-b.ctx.Done():
					return
				case <-tick.C:
					b.watchDisk()
				case <-b.poke:
				}
				b.mu.Lock()
				wanted := b.wantsVM()
				b.mu.Unlock()
				if wanted { // without the lock: deleting can take long
					b.trimCaches(JobDiskMB)
				}
				b.prestart()
			}
		})
	})
}

// watchDisk ends VMs before the disk is full, which would harm everything else
// on this machine: first the waiting one, then the job that wrote the most.
func (b *Backend) watchDisk() {
	b.mu.Lock()
	n := len(b.vms)
	b.mu.Unlock()
	if n == 0 {
		return
	}
	free, err := disk.FreeMB(b.o.Disk)
	if err != nil || free >= b.o.KeepDiskMB+guardMarginMB {
		return
	}
	if b.trimCaches(guardMarginMB) { // caches are worth less than jobs
		return
	}
	b.mu.Lock()
	b.notUntil = time.Now().Add(waitingRetry)
	if v := b.waiting; v != nil {
		b.waiting = nil
		b.mu.Unlock()
		b.drop(v)
		return
	}
	var worst, stranger *vm
	most, theirs := int64(-1), int64(JobDiskMB)<<20
	for _, v := range b.vms {
		// One being ended frees its space in a moment. One that says it finished
		// does not count as such: a job can claim that and go on writing.
		if v.ended() {
			continue
		}
		used := allocated(filepath.Join(v.Dir, "scratch.img")) + allocated(filepath.Join(v.Dir, cache.DiskFile))
		if used > most {
			worst, most = v, used
		}
		if v.Public && used > theirs {
			stranger, theirs = v, used
		}
	}
	b.mu.Unlock()
	if stranger != nil { // it took more than a job can count on, and may be meant to harm
		worst, most = stranger, theirs
	}
	if worst != nil {
		b.o.Log.Error("the disk is nearly full, so the job that wrote the most is ended", "runner", worst.Runner, "free_mb", free, "job_wrote_mb", most>>20)
		worst.stop(&runner.Ended{Why: fmt.Sprintf("this machine's disk was nearly full (%d MB free), so the job that wrote the most was ended", free)})
	}
}

func (v *vm) ended() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.why != nil
}

// prestart keeps one VM waiting if the setup asks for it and there is room.
func (b *Backend) prestart() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if v := b.waiting; v != nil {
		if b.setup.Prestart && len(b.setup.Targets) > 0 && v.fits(*b.setup) && b.current(v) && b.proven {
			return
		}
		b.waiting = nil
		b.wg.Go(func() { b.drop(v); b.wake() })
		return
	}
	if !b.wantsVM() {
		return
	}
	if why := b.noRoom(); why != "" {
		if b.reason == "" { // once; the numbers in it change all the time
			b.o.Log.Info("no VM waits for the next job", "reason", why)
		}
		b.reason = why
		b.notUntil = time.Now().Add(5 * time.Second)
		return
	}
	b.reason = ""
	setup, up := *b.setup, make(chan struct{})
	b.booting = up
	b.wg.Go(func() {
		v, err := b.bootFor(b.ctx, nil, b.newID(), setup.CPUs, setup.MemoryMB, script{idle: true})
		b.mu.Lock()
		defer b.mu.Unlock()
		b.booting = nil
		close(up)
		if err != nil {
			b.notUntil = time.Now().Add(waitingRetry)
			if b.ctx.Err() == nil {
				b.o.Log.Warn("could not start a VM to wait for the next job", "error", err)
			}
			return
		}
		if b.ctx.Err() != nil {
			b.wg.Go(func() { b.drop(v) })
			return
		}
		b.waiting = v
		b.o.Log.Info("a VM waits for the next job", "vm", v.ID, "boot", time.Since(v.Created).Round(100*time.Millisecond))
	})
}

// wantsVM reports whether a VM should be started to wait for a job, if there is
// room. Callers hold mu.
func (b *Backend) wantsVM() bool {
	return b.waiting == nil && b.booting == nil && !b.making && b.setup != nil && b.setup.Prestart && b.proven &&
		len(b.setup.Targets) > 0 && !time.Now().Before(b.notUntil) && b.ctx.Err() == nil
}

// noRoom says why another VM would take too much. A VM takes its memory
// only bit by bit, so what the others may still take counts as used. Callers
// hold mu.
func (b *Backend) noRoom() string {
	if _, err := disk.Room(b.o.Disk, "a job", JobDiskMB, b.o.KeepDiskMB); err != nil {
		return err.Error()
	}
	return b.memoryFor(b.setup.MemoryMB)
}

// memoryFor is noRoom for memory alone. Callers hold mu.
func (b *Backend) memoryFor(needMB int) string {
	free, err := availableMB()
	if err != nil {
		return err.Error()
	}
	meter, _ := b.o.Net.(interface{ MemoryUsed(id string) int })
	promised := 0
	for id, v := range b.vms {
		used := 0
		if meter != nil {
			used = meter.MemoryUsed(id)
		}
		promised += max(0, v.MemoryMB-used)
	}
	if need := needMB + promised + keepMemoryMB; free < need {
		return "not enough free memory"
	}
	return ""
}

func availableMB() (int, error) {
	raw, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, err
	}
	for line := range strings.Lines(string(raw)) {
		if f := strings.Fields(line); len(f) > 1 && f[0] == "MemAvailable:" {
			kb, err := strconv.Atoi(f[1])
			return kb >> 10, err
		}
	}
	return 0, errors.New("no MemAvailable in /proc/meminfo")
}

// records reads what is known of this installation's VMs, including those of an
// earlier run. One without a record is ours only if its name says so.
func (b *Backend) records() ([]record, error) {
	paths, err := filepath.Glob(b.recordFile("*"))
	if err != nil {
		return nil, err
	}
	known := map[string]record{}
	read := func(id string) bool {
		r := record{ID: id}
		raw, err := os.ReadFile(b.recordFile(id))
		if errors.Is(err, fs.ErrNotExist) {
			return false
		}
		if err == nil {
			_ = json.Unmarshal(raw, &r) // a damaged one counts as having no job
		}
		r.ID = id
		known[id] = r
		return true
	}
	for _, p := range paths {
		read(strings.TrimSuffix(filepath.Base(p), ".json"))
	}
	ids, err := b.o.Net.List(b.ctx)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		// Another command may have started it since the records were listed.
		if _, ok := known[id]; !ok && strings.HasPrefix(id, b.mark()) && !read(id) {
			known[id] = record{ID: id}
		}
	}
	var out []record
	for _, r := range known {
		out = append(out, r)
	}
	return out, nil
}

// Recover returns the VMs that have a job and removes the others.
func (b *Backend) Recover(ctx context.Context) ([]runner.Instance, error) {
	all, err := b.records()
	if err != nil {
		return nil, err
	}
	var out []runner.Instance
	for _, r := range all {
		b.mu.Lock()
		mine := b.vms[r.ID] != nil
		b.mu.Unlock()
		// A `test` command may be running beside the service. It removes its VMs.
		if mine || r.Owner != nil && r.Boot == bootID() && r.Owner.alive() {
			continue
		}
		v := b.newVM(r)
		if !r.JobEnded.IsZero() {
			close(v.reported)
		}
		if r.Runner == "" {
			if err := v.remove(ctx); err != nil {
				b.o.Log.Warn("could not remove a VM without a job from before the restart; trying again", "vm", v.ID, "error", err)
				b.track(v) // it still takes memory
				b.removeLater(v)
			}
			continue
		}
		b.track(v)
		b.watchRunner(r.Runner, &trial{version: r.RunnerVersion, heard: true})
		b.mu.Lock()
		if n := b.runners.Next; n != nil && n.Version == r.RunnerVersion {
			b.holder = v
		}
		b.mu.Unlock()
		if r.Job != nil && r.JobEnded.IsZero() {
			b.mu.Lock()
			b.jobs[r.Runner] = *r.Job
			b.mu.Unlock()
		}
		out = append(out, v)
	}
	if len(out) > 0 {
		b.guard()
	}
	if b.o.Cache != nil {
		var names []string
		for _, i := range out {
			names = append(names, i.Name())
		}
		b.o.Cache.Recover(names)
	}
	return out, nil
}

// removeLater tries until the VM is gone. The jobs of others must not wait for it.
func (b *Backend) removeLater(v *vm) {
	b.wg.Go(func() {
		for try := 1; ; try++ {
			select {
			case <-b.ctx.Done():
				return // the next start finds it again
			case <-time.After(b.again):
			}
			ctx, cancel := context.WithTimeout(b.ctx, time.Minute)
			err := v.remove(ctx)
			cancel()
			if err == nil {
				b.o.Log.Info("removed a VM without a job from before the restart", "vm", v.ID)
				b.wake()
				return
			}
			if try%120 == 0 { // hourly
				b.o.Log.Warn("still cannot remove a VM without a job from before the restart", "vm", v.ID, "tries", try, "error", err)
			}
		}
	})
}

// Jobs lists the runners that may still be working.
func (b *Backend) Jobs() ([]string, error) {
	all, err := b.records()
	var out []string
	for _, r := range all {
		if r.Runner != "" {
			out = append(out, r.Runner)
		}
	}
	return out, err
}

// Running lists the runners whose VMs are alive, whoever started them.
func (b *Backend) Running() ([]string, error) {
	all, err := b.records()
	if err != nil {
		return nil, err
	}
	var out []string
	var errs []error
	for _, r := range all {
		if r.Runner == "" {
			continue
		}
		ctx, cancel := context.WithTimeout(b.ctx, 50*time.Millisecond)
		err := b.o.Net.Wait(ctx, r.ID) // at once, if it has ended
		cancel()
		if errors.Is(err, context.DeadlineExceeded) {
			out = append(out, r.Runner)
		} else {
			errs = append(errs, err)
		}
	}
	return out, errors.Join(errs...)
}

// JobEnded gives the job's VM a short time to end by itself. A job can leave
// Docker hung, and then the guest never says that it finished.
// The cache decides now, or when the VM is gone, whether to keep its disk.
func (b *Backend) JobEnded(name string, j runner.Job) {
	b.o.Log.Info("GitHub reports a job's end", "runner", name, "result", j.Result, "repo", j.Repo, "run", j.Run)
	if b.o.Cache != nil {
		b.o.Cache.JobEnded(name, j)
	}
	b.runnerDid(name, j.Result)
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.jobs, name)
	for _, v := range b.vms {
		if v.Runner != name || !v.JobEnded.IsZero() {
			continue
		}
		v.JobEnded = time.Now()
		close(v.reported)
		b.note(v)
	}
}

// note saves a VM's record in the background: a busy disk can take half a minute,
// and GitHub's next message must not wait. Only a restart of the service needs
// what is noted this way, and Close waits for it. No VM outlives a power cut.
func (b *Backend) note(v *vm) {
	b.wg.Go(func() {
		if err := v.save(); err != nil {
			b.o.Log.Warn("could not note what a VM does", "vm", v.ID, "error", err)
		}
	})
}

// askTime is all that a broken network block leaves for asking the VMs, however
// many there are and whatever they do: their jobs must end.
const askTime = time.Second

// RunningJobs implements runner.Lister. It asks the VMs themselves: one can be alive
// for some seconds after its job. Whoever does not answer in time is left out.
func (b *Backend) RunningJobs() (map[string]runner.Job, error) {
	ctx, cancel := context.WithTimeout(b.ctx, askTime)
	defer cancel()
	all, err := b.records()
	if err != nil {
		return nil, err
	}
	answers := make(chan string, len(all))
	jobs := map[string]runner.Job{}
	for _, r := range all {
		if r.Runner == "" || r.Job == nil || !r.JobEnded.IsZero() {
			continue
		}
		jobs[r.Runner] = *r.Job
		go func() {
			if b.working(ctx, r) {
				answers <- r.Runner
			} else {
				answers <- ""
			}
		}()
	}
	out := map[string]runner.Job{}
	for range jobs {
		select {
		case name := <-answers:
			if name != "" {
				out[name] = jobs[name]
			}
		case <-ctx.Done():
			return out, nil
		}
	}
	return out, nil
}

// working reports whether a VM is alive and its guest says that the job goes on. On
// every connection it first sends its present state.
func (b *Backend) working(ctx context.Context, r record) bool {
	wait, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := b.o.Net.Wait(wait, r.ID); !errors.Is(err, context.DeadlineExceeded) {
		return false // at once, if it has ended
	}
	c, err := connect(ctx, r.Dir)
	if err != nil {
		return false
	}
	defer c.Close()
	m, err := c.next(ctx)
	return err == nil && m.Type != "finished" && m.Type != "error" && m.Type != "ready"
}

// DestroyAll ends all VMs of this installation, whether or not this process started them, and deletes
// everything kept about them.
func (b *Backend) DestroyAll(ctx context.Context) error {
	b.mu.Lock()
	b.proven, b.waiting = false, nil // nothing new may start meanwhile
	up := b.booting
	b.mu.Unlock()
	if up != nil {
		<-up
		b.mu.Lock()
		b.waiting = nil
		b.mu.Unlock()
	}
	all, err := b.records()
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range all {
		b.mu.Lock()
		v := b.vms[r.ID]
		b.mu.Unlock()
		if v == nil {
			v = b.newVM(r)
		}
		v.mu.Lock()
		if v.why == nil {
			v.why = &runner.Ended{Why: runner.AllEnded}
		}
		v.mu.Unlock()
		if err := v.remove(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Forget deletes the backend's own files, for uninstall.
func (b *Backend) Forget() error {
	return errors.Join(os.RemoveAll(filepath.Join(b.o.Dir, CacheDir)), os.RemoveAll(filepath.Join(b.o.Dir, "vms")), os.RemoveAll(filepath.Join(b.o.Dir, "logs")))
}

// Close ends the background work and the waiting VM.
func (b *Backend) Close() {
	b.cancel()
	b.wg.Wait()
	b.mu.Lock()
	v := b.waiting
	b.waiting = nil
	b.mu.Unlock()
	if v != nil {
		b.drop(v)
	}
	if b.o.Cache != nil {
		b.o.Cache.Close()
	}
}
