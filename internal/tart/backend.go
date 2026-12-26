// Package tart starts each job in a virtual machine of its own on a Mac, with
// Tart: macOS VMs for macOS, iOS and Android builds, and Linux VMs with Docker
// for everything else. docs/mac.md says why and how.
//
// Nothing here has run on a real Mac yet. docs/first-mac-run.md lists what only
// one can show.
package tart

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/disk"
	"github.com/RamonEspinosa/homerun/internal/network"
	"github.com/RamonEspinosa/homerun/internal/network/proof"
	"github.com/RamonEspinosa/homerun/internal/runner"
)

// Options say where the backend keeps its files and what it uses.
type Options struct {
	// Dir belongs to this backend alone. No other user may enter it: whoever
	// reaches a VM's socket in it can run commands in that VM.
	Dir string
	Log *slog.Logger
	// Notice tells the person at the terminal what a test or a new image waits
	// for. nil means the log.
	Notice func(string)
	// The rest is replaced in tests. nil means the real thing.
	Tools  func(context.Context) (Tools, error)
	Rights func(softnet string) error
	Check  func(context.Context) (*proof.Check, error)
	Public func(context.Context) (netip.Addr, error)
	Routes func(context.Context) (string, error) // as netstat prints them
	Room   func(dir, what string, needMB, keepMB int) (int, error)
	Times  Times
}

// Times are how long things may take.
type Times struct {
	Boot   time.Duration // until the VM answers
	Check  time.Duration
	Grace  time.Duration // for a VM to end by itself after GitHub reported its job's end
	Stop   time.Duration // for a VM to end when told to
	Poll   time.Duration // how often a VM's end is looked for
	Public time.Duration // how long the public address is taken to be the same
	Sweep  time.Duration // how often VMs that nobody uses are looked for
}

var defaultTimes = Times{Boot: 5 * time.Minute, Check: 8 * time.Minute, Grace: 90 * time.Second, Stop: 10 * time.Second, Poll: time.Second, Public: 5 * time.Minute, Sweep: time.Minute}

const (
	// JobDiskMB must be free for a job to start. Its disk is a copy that only
	// takes up what the job writes.
	JobDiskMB = 15 << 10

	checkCPUs, checkMemoryMB = 2, 2048

	// cleanUp is how long removing a VM may take. spare is more than that: so
	// long after its time a VM without a job stays, for its user to remove it.
	cleanUp, spare = time.Minute, 2 * time.Minute
)

// Backend implements runner.Backend.
type Backend struct {
	o Options

	mu       sync.Mutex
	setup    *runner.Setup
	stop     context.CancelFunc // ends the sweeps, if they began
	proven   bool
	vms      map[string]*vm // by VM name
	public   netip.Addr
	publicAt time.Time
}

// New returns the backend. It does nothing yet.
func New(o Options) *Backend {
	if o.Tools == nil {
		o.Tools = FindTools
	}
	if o.Rights == nil {
		o.Rights = SoftnetReady
	}
	if o.Check == nil {
		o.Check = proof.New
	}
	if o.Public == nil {
		o.Public = proof.PublicAddress
	}
	if o.Routes == nil {
		o.Routes = proof.RouteTable
	}
	if o.Room == nil {
		o.Room = disk.Room
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.Notice == nil {
		o.Notice = func(s string) { o.Log.Info(s) }
	}
	if o.Times == (Times{}) {
		o.Times = defaultTimes
	}
	return &Backend{o: o, vms: map[string]*vm{}}
}

func (b *Backend) home() string { return filepath.Join(b.o.Dir, "tart") } // TART_HOME
func (b *Backend) runs() string { return filepath.Join(b.o.Dir, "runs") } // our notes

// exists asks the file system, not `tart list`, which is slow and has made
// boots fail that began at the same time.
func (b *Backend) exists(name string) bool {
	_, err := os.Stat(filepath.Join(b.home(), "vms", name, "config.json"))
	return err == nil
}

func (b *Backend) Name() string {
	name := "Tart virtual machines"
	for _, k := range Kinds {
		if i, err := b.Image(k); err == nil && time.Since(i.Created) > imageAge {
			return name + fmt.Sprintf("; the %s image is %d days old, and GitHub soon refuses its runner: run setup with --refresh-images",
				k, int(time.Since(i.Created).Hours()/24))
		}
	}
	return name
}

func (b *Backend) Ready(ctx context.Context) error {
	t, err := b.o.Tools(ctx)
	if err != nil {
		return err
	}
	if err := b.o.Rights(t.Softnet); err != nil {
		return err
	}
	if err := b.private(); err != nil {
		return err
	}
	_, err = b.Image(Linux) // the check runs in it, also when only macOS jobs are wanted
	return err
}

// private makes our folder, and refuses one that others can enter.
func (b *Backend) private() error {
	for _, dir := range []string{b.o.Dir, b.home(), b.runs()} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	return os.Chmod(b.o.Dir, 0o700)
}

// ProveBlocked runs the network check in a Linux VM of its own. macOS VMs get
// the same rules from the same place, and take one of the two that Apple allows.
func (b *Backend) ProveBlocked(ctx context.Context) (runner.Proof, error) {
	ctx, cancel := context.WithTimeout(ctx, b.o.Times.Check)
	defer cancel()
	c, err := b.o.Check(ctx)
	if err != nil {
		return runner.Proof{}, err
	}
	defer c.Close()
	// c tries the public address of now, so the VM must block that one: this Mac
	// may have moved to another network since the last look.
	b.mu.Lock()
	b.publicAt = time.Time{}
	b.mu.Unlock()
	out, err := b.runScript(ctx, Linux, c.Script(), checkCPUs, checkMemoryMB, b.o.Times.Check)
	if err != nil {
		return runner.Proof{}, err
	}
	p, err := c.Finish(out)
	if err != nil {
		return runner.Proof{}, err
	}
	// A repeated check that could not be made changes nothing here: whether to
	// go on is the caller's decision. One that finds a hole stops new jobs.
	if err := p.Check(); err == nil || errors.Is(err, runner.ErrExposed) {
		b.mu.Lock()
		b.proven = err == nil
		b.mu.Unlock()
	}
	return p, nil
}

// runScript runs one of our own scripts in a fresh VM and returns its output.
// limit is for the VM's start and the script; waiting for a place comes before.
func (b *Backend) runScript(ctx context.Context, k Kind, script string, cpus, memoryMB int, limit time.Duration) (string, error) {
	if _, err := b.Image(k); err != nil {
		return "", err
	}
	v, err := b.place(ctx, record{Name: newName("check"), Kind: k}, limit)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	if err := b.start(ctx, v, k.image(), size(cpus, memoryMB)...); err != nil {
		return "", err
	}
	defer b.discard(ctx, v)
	return b.guest(ctx, v.rec.Name, "", k.shell(script)...)
}

// discard removes a VM that nobody else watches. If that fails, its note says
// that its time is over, so that a later sweep tries again.
func (b *Backend) discard(ctx context.Context, v *vm) {
	clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanUp)
	defer cancel()
	err := v.Destroy(clean)
	if err == nil {
		return
	}
	v.mu.Lock()
	v.rec.Given, v.rec.Until = false, time.Now()
	err = errors.Join(err, v.save())
	v.mu.Unlock()
	b.o.Log.Error("could not remove a VM; trying again later", "vm", v.rec.Name, "error", err)
}

// sweep removes the VMs without a job whose time is over. Whoever used them was
// killed, or could not remove them.
func (b *Backend) sweep(ctx context.Context) {
	for _, r := range b.records() {
		if !r.Given && !r.Until.IsZero() && time.Now().After(r.Until) {
			b.discard(ctx, b.track(r))
		}
	}
}

// sweeps repeats that until Close. Only the service needs it: a test in another
// process sweeps when it finds no place.
func (b *Backend) sweeps(ctx context.Context) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stop != nil {
		return
	}
	ctx, b.stop = context.WithCancel(context.WithoutCancel(ctx))
	go func() {
		tick := time.NewTicker(b.o.Times.Sweep)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				b.sweep(ctx)
			}
		}
	}()
}

// guest runs a command in a VM. input reaches it as its standard input, so it
// shows in no list of processes, on neither side.
func (b *Backend) guest(ctx context.Context, name, input string, command ...string) (string, error) {
	t, err := b.o.Tools(ctx)
	if err != nil {
		return "", err
	}
	args := []string{"exec", name}
	if input != "" {
		args = []string{"exec", "-i", name}
	}
	cmd := b.command(ctx, t, append(args, command...)...)
	if input != "" {
		cmd.Stdin = strings.NewReader(input)
	}
	return output(cmd, "a command in the VM")
}

//go:embed testjob.sh
var testJob string

// TestJob runs a small script of ours in a VM of the size jobs get, for each
// kind of job that has an image. The error has the end of its output.
func (b *Backend) TestJob(ctx context.Context, cpus, memoryMB int) error {
	for _, k := range Kinds {
		if _, err := b.Image(k); errors.Is(err, ErrNoImage) && k != Linux {
			continue
		}
		size := runner.Size{CPUs: cpus, MemoryMB: memoryMB}
		if k == MacOS {
			size = runner.Size{CPUs: 2, MemoryMB: 4096} // the least that macOS starts with
		}
		token := rand.Text()
		out, err := b.runScript(ctx, k, "token="+token+"\n"+testJob, size.CPUs, size.MemoryMB, b.o.Times.Boot+10*time.Minute)
		out = strings.TrimSpace(out)
		if err == nil && strings.HasSuffix(out, "passed "+token) {
			continue
		}
		if len(out) > 600 {
			out = out[len(out)-600:]
		}
		if err == nil {
			err = errors.New("it did not finish")
		}
		return fmt.Errorf("%s: %w; its output ended with %q", k, err, out)
	}
	return nil
}

// PoolReady implements runner.PoolChecker. Without the Linux image the gate is
// closed, so only the macOS one can be missing here.
func (b *Backend) PoolReady(pool string) error {
	if pool != config.PoolMacOS {
		return nil
	}
	if _, err := b.Image(MacOS); err != nil {
		return fmt.Errorf("macOS jobs do not run: %w", err)
	}
	return nil
}

// Held implements runner.PoolChecker. Only macOS VMs have a limit of their own. A
// test or a new image has a time in its note; so has a job's VM that could not be
// removed, whose slot the dispatcher takes for free.
func (b *Backend) Held(pool string) int {
	n := 0
	for _, r := range b.records() {
		if pool == config.PoolMacOS && r.Kind == MacOS && !r.Until.IsZero() {
			n++
		}
	}
	return n
}

func (b *Backend) Configure(s runner.Setup) error {
	if _, ok := s.Pools[config.PoolMacOS]; ok {
		if _, err := b.Image(MacOS); err != nil {
			return err
		}
	}
	s.Targets = slices.Clone(s.Targets)
	b.mu.Lock()
	b.setup = &s
	b.mu.Unlock()
	return nil
}

// Start boots a VM for one job and gives it the runner's configuration.
func (b *Backend) Start(ctx context.Context, s runner.Spec) (runner.Instance, error) {
	b.mu.Lock()
	setup, proven := b.setup, b.proven
	b.mu.Unlock()
	if setup == nil || !proven {
		return nil, errors.New("the network block was not checked, so no job may start")
	}
	k, size := Linux, runner.Size{CPUs: setup.CPUs, MemoryMB: setup.MemoryMB}
	if s.Pool != "" {
		var ok bool
		if size, ok = setup.Pools[s.Pool]; !ok || s.Pool != config.PoolMacOS {
			return nil, fmt.Errorf("there is no VM for %q jobs", s.Pool)
		}
		k = MacOS
	}
	if s.Size != (runner.Size{}) { // what was set aside, whatever the settings say by now
		size = s.Size
	}
	if _, err := b.o.Room(b.o.Dir, "a job", JobDiskMB, disk.KeepMB); err != nil {
		return nil, err
	}
	began := time.Now()
	v, err := b.boot(ctx, record{Name: newName("job"), Kind: k, Runner: s.Name, Target: s.Target}, size.CPUs, size.MemoryMB)
	if err != nil {
		return nil, err
	}
	up := time.Now()
	fail := func(err error) (runner.Instance, error) {
		b.discard(ctx, v)
		return nil, fmt.Errorf("giving the VM its job: %w", err)
	}
	// First the note, then the job: a restart must never take it for an idle VM.
	v.mu.Lock()
	v.rec.Given = true
	err = v.save()
	v.mu.Unlock()
	if err != nil {
		return fail(err)
	}
	out, err := b.guest(ctx, v.rec.Name, s.JITConfig.Reveal()+"\n", k.shell(jobScript)...)
	if err != nil {
		return fail(err)
	}
	if strings.TrimSpace(out) != "started" {
		return fail(fmt.Errorf("the runner did not start: %.200q", out))
	}
	b.o.Log.Info("VM took a job", "vm", v.rec.Name, "runner", s.Name, "boot", up.Sub(began).Round(100*time.Millisecond), "handover", time.Since(up).Round(100*time.Millisecond))
	return v, nil
}

//go:embed job.sh
var jobScript string

// own returns this Mac's addresses that no range covers. The public one belongs
// to the router, whose open ports a job must not reach from inside either.
func (b *Backend) own(ctx context.Context) ([]netip.Addr, error) {
	b.mu.Lock()
	public, at := b.public, b.publicAt
	b.mu.Unlock()
	if !public.IsValid() || time.Since(at) > b.o.Times.Public {
		var err error
		if public, err = b.o.Public(ctx); err != nil {
			return nil, fmt.Errorf("no VM can start: its network block must include the home's public address: %w", err)
		}
		b.mu.Lock()
		b.public, b.publicAt = public, time.Now()
		b.mu.Unlock()
	}
	host, err := network.HostAddresses()
	if err != nil {
		return nil, err
	}
	return append(host, public), nil
}

// networks returns what this Mac has a route to now.
func (b *Backend) networks(ctx context.Context) ([]netip.Prefix, error) {
	table, err := b.o.Routes(ctx)
	if err == nil {
		var out []netip.Prefix
		if out, err = proof.MacNetworks(table); err == nil {
			return out, nil
		}
	}
	return nil, fmt.Errorf("no VM can start: its network block must include the networks of this Mac: %w", err)
}

func (b *Backend) running(k Kind) int {
	n := 0
	for _, r := range b.records() {
		if r.Kind == k {
			n++
		}
	}
	return n
}

// records reads the notes of all VMs, also those of another process.
func (b *Backend) records() []record {
	files, _ := filepath.Glob(filepath.Join(b.runs(), "*.json"))
	var out []record
	for _, f := range files {
		var r record
		raw, err := os.ReadFile(f)
		if errors.Is(err, fs.ErrNotExist) {
			continue // removed just now
		}
		if err == nil {
			err = json.Unmarshal(raw, &r)
		}
		if err != nil || r.Name+".json" != filepath.Base(f) {
			b.o.Log.Error("a note about a VM cannot be read", "file", f, "error", err)
			r = record{Name: strings.TrimSuffix(filepath.Base(f), ".json")}
		}
		out = append(out, r)
	}
	return out
}

// Recover finds the VMs from before a restart. Those with a job go on.
func (b *Backend) Recover(ctx context.Context) ([]runner.Instance, error) {
	if err := b.private(); err != nil {
		return nil, err
	}
	b.sweeps(ctx)
	var out []runner.Instance
	var errs []error
	for _, r := range b.records() {
		if time.Now().Before(r.Until) {
			continue
		}
		v := b.track(r)
		if r.Given {
			out = append(out, v)
			continue
		}
		errs = append(errs, v.Destroy(ctx))
	}
	return out, errors.Join(errs...)
}

// Jobs lists the runners whose VMs still run.
func (b *Backend) Jobs() []string {
	var out []string
	for _, r := range b.records() {
		if v := (&vm{b: b, rec: r}); r.Given && v.alive() {
			out = append(out, r.Runner)
		}
	}
	return out
}

func (b *Backend) JobStarted(string, runner.Job) {}

// JobEnded ends a VM that goes on although its job is over.
func (b *Backend) JobEnded(name string, _ runner.Job) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, v := range b.vms {
		if v.rec.Runner == name && !v.told {
			v.told = true
			time.AfterFunc(b.o.Times.Grace, func() {
				if !v.alive() {
					return
				}
				b.o.Log.Warn("the VM did not end after its job, so it is stopped", "runner", name)
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				if err := v.stop(ctx); err != nil {
					b.o.Log.Error("could not stop a VM", "runner", name, "error", err)
				}
			})
		}
	}
}

func (b *Backend) DestroyAll(ctx context.Context) error {
	var errs []error
	for _, r := range b.records() {
		errs = append(errs, b.track(r).Destroy(ctx))
	}
	return errors.Join(errs...)
}

// Forget deletes everything, images included. No VM may be running.
func (b *Backend) Forget() error { return os.RemoveAll(b.o.Dir) }

// Close leaves running jobs alone. No VM only waits here.
func (b *Backend) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stop != nil {
		b.stop()
	}
}

func newName(what string) string { return what + "-" + strings.ToLower(rand.Text()[:8]) }

var (
	_ runner.Backend     = (*Backend)(nil)
	_ runner.PoolChecker = (*Backend)(nil)
)
