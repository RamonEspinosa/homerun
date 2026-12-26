//go:build linux

package firecracker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/disk"
	"github.com/RamonEspinosa/homerun/internal/ghrunner"
	"github.com/RamonEspinosa/homerun/internal/image"
	"github.com/RamonEspinosa/homerun/internal/network"
	"github.com/RamonEspinosa/homerun/internal/runner"
)

const (
	bootTime  = 90 * time.Second // until ready; a busy small machine needs a while
	startTime = 2 * time.Minute  // from start to running
	endTime   = 30 * time.Second // from finished to the end of the process
	// From GitHub's word that the job ended to the end of the process. The guest
	// needs some of it to stop Docker; one that hangs must not hold its slot.
	graceTime  = time.Minute
	lifetime   = 26 * time.Hour // more than any job may take, plus waiting before it
	consoleCap = 1 << 20
	keptLogs   = 10
	// refusedCode is the runner's exit code when GitHub refuses its version.
	refusedCode = 7
	// heardCap limits what a job can make the service read over the channel.
	heardCap = 1 << 20
)

// record remembers a VM across restarts of the service. It holds no secrets.
type record struct {
	ID       string    `json:"id"`
	Dir      string    `json:"dir"`
	MemoryMB int       `json:"memory_mb"`
	CPUs     int       `json:"cpus"`
	Created  time.Time `json:"created"`
	// Runner is set just before the VM gets its job. Without it, the VM only
	// waited, or checked the network.
	Runner string `json:"runner,omitempty"`
	Target string `json:"target,omitempty"`
	// Public means that a stranger may have sent its job.
	Public bool `json:"public,omitempty"`
	// Owner is the process that runs a script of ours in the VM. While it lives, a
	// service that starts must leave the VM alone: it may be a `test` command's.
	Owner *process `json:"owner,omitempty"`
	// Job is what GitHub said about the job when it started. It says so only once,
	// and the VM may ask for its cache after a restart of the service.
	Job *runner.Job `json:"job,omitempty"`
	// Boot names the time between two starts of this machine in which the VM was
	// started. No VM outlives it.
	Boot string `json:"boot,omitempty"`
	// JobEnded is when GitHub reported the end of the job.
	JobEnded time.Time `json:"job_ended,omitzero"`
	// RunnerVersion is GitHub's runner in the VM.
	RunnerVersion string `json:"runner_version,omitempty"`
}

type vm struct {
	record
	b *Backend
	c *channel // nil when not connected

	img          image.Image // that it was started from
	imageVersion string      // the same's, also after a restart: ""
	idle         bool        // it waits for a job; guarded by the backend's lock
	disk         *runnerDisk // with its runner, if that is not the image's

	version  string        // of the network's parts, just before it started
	given    []any         // for the log: the cache it was sent, until it says what came of that
	reported chan struct{} // closed once GitHub reported the end of the job
	asks     chan struct{} // gets one value when the guest asks for its cache

	noting sync.Mutex // held while the record's file changes; taken before the backend's lock
	gone   bool       // the record was deleted for good

	mu       sync.Mutex
	why      error  // why the service ended it
	finished bool   // the guest said so
	clean    bool   // the guest says that its cache disk is in good order
	cached   bool   // it has drives for a cache disk
	late     bool   // the guest can take its cache disk after the job started
	asked    bool   // for its cache disk
	saved    bool   // its console was kept
	use      string // of a cache, see runner.CacheUser
	followed bool   // this process hears the guest, so it would know if it finished
	refused  bool   // the guest says that GitHub refused its runner
}

var (
	_ runner.Instance = (*vm)(nil)
	_ runner.Asker    = (*vm)(nil)

	_ runner.Described = (*vm)(nil)
	_ runner.CacheUser = (*vm)(nil)
	_ runner.Lister    = (*Backend)(nil)
)

func (b *Backend) newVM(r record) *vm {
	return &vm{b: b, record: r, reported: make(chan struct{}), asks: make(chan struct{}, 1)}
}

// CacheUse implements runner.CacheUser.
func (v *vm) CacheUse() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.use
}

func (v *vm) setUse(use string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.use = use
}

// Described implements runner.Described.
func (v *vm) Described() (runner.Job, bool) {
	v.b.mu.Lock()
	defer v.b.mu.Unlock()
	if v.Job == nil || !v.JobEnded.IsZero() {
		return runner.Job{}, false
	}
	return *v.Job, true
}

// Size implements runner.Sized.
func (v *vm) Size() runner.Size { return runner.Size{CPUs: v.CPUs, MemoryMB: v.MemoryMB} }

// Asks implements runner.Asker.
func (v *vm) Asks() <-chan struct{} { return v.asks }

func (b *Backend) recordFile(id string) string { return filepath.Join(b.o.Dir, "vms", id+".json") }

// boot starts a VM for a job and returns when it waits for its one request.
func (b *Backend) boot(ctx context.Context, id string, cpus, memoryMB int) (*vm, error) {
	return b.bootFor(ctx, nil, id, cpus, memoryMB, script{})
}

// bootFor starts a VM. One with an owner is for that script, and ends with the owner's
// work. The script's public address is the one that the network check tries.
func (b *Backend) bootFor(ctx context.Context, owner *process, id string, cpus, memoryMB int, s script) (_ *vm, err error) {
	public := s.public
	check := public.IsValid()
	files, err := b.filesOr(s.files)
	if err != nil {
		return nil, err
	}
	if err := b.o.Net.Ready(ctx); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(b.o.Dir, 0o700); err != nil {
		return nil, err
	}
	what, need := "a job", JobDiskMB
	if check {
		what, need = "the network check", checkDiskMB
	} else if s.source != "" {
		what, need = "making a disk of GitHub's runner", makeDiskMB
	}
	b.trimCaches(need)
	free, err := disk.Room(b.o.Disk, what, need, b.o.KeepDiskMB)
	if err != nil {
		return nil, err
	}
	v := b.newVM(record{ID: id, MemoryMB: memoryMB, CPUs: cpus, Created: time.Now(), Owner: owner, Boot: bootID()})
	v.version, v.img, v.imageVersion = b.version(), files.Image, files.Image.ImageVersion
	v.idle = s.idle
	r := s.runner
	if owner == nil {
		if r = b.jobRunner(files.Image, v); r == nil && files.Image.Runner != nil {
			return nil, errNoRunner
		}
	}
	defer func() {
		if err != nil {
			err = v.explain(ctx, err)
			v.keepConsole()
			if v.c != nil {
				v.c.Close()
			}
			clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			if e := v.remove(clean); e != nil {
				err = errors.Join(err, e)
			}
		}
	}()
	// First the record, then the place: a service that starts now would take a
	// place without a record for a leftover.
	if owner != nil {
		if err := v.save(); err != nil {
			return nil, err
		}
	}
	place, err := b.o.Net.Reserve(ctx, id)
	if err != nil {
		return nil, err
	}
	v.Dir = place.Dir
	b.track(v)
	if err := v.save(); err != nil {
		return nil, err
	}
	// As large as the job may really fill it, so that a job that writes too much
	// sees a full disk instead of being ended. It is sparse: other VMs may use the
	// same space, which is why the guard still watches. That also removes caches if
	// the job needs their space, so they count as free.
	if b.o.Cache != nil {
		free += b.o.Cache.Evictable()
	}
	scratch := int64(min(MaxScratchMB, free-b.o.KeepDiskMB-guardMarginMB)) << 20
	if err := sparse(filepath.Join(v.Dir, "scratch.img"), scratch); err != nil {
		return nil, err
	}
	engine := diskEngine()
	if engine == syncEngine {
		b.slowDisks.Do(func() {
			b.o.Log.Warn("this machine's kernel does not offer io_uring to job VMs, so a job that writes a lot to a slow disk can lose its network meanwhile")
		})
	}
	config := machine(files.Image, place.Link, cpus, memoryMB, engine)
	b.mu.Lock()
	v.cached = !check && s.source == "" && b.setup != nil && b.caches(*b.setup)
	b.mu.Unlock()
	if v.cached {
		if err := b.o.Cache.Placeholders(v.Dir); err != nil {
			return nil, err
		}
		config["drives"] = append(config["drives"].([]any), cacheDrives(engine)...)
	}
	if s.source != "" {
		if err := errors.Join(sparse(filepath.Join(v.Dir, madeFile), ghrunner.DiskMB<<20), linkOrCopy(s.source, filepath.Join(v.Dir, sourceFile))); err != nil {
			return nil, err
		}
		config["drives"] = append(config["drives"].([]any), drive("made", madeFile, false, engine), drive("source", sourceFile, true, engine))
	}
	runnerPath := ""
	if r != nil { // the last one: the guest counts them
		if runnerPath = s.runnerDisk; runnerPath == "" {
			runnerPath = b.o.Runners.Path(r.Version)
		}
		v.disk = &runnerDisk{Device: "vd" + string(rune('a'+len(config["drives"].([]any)))), Size: r.Disk.Size}
		config["drives"] = append(config["drives"].([]any), drive("runner", runnerFile, true, engine))
	}
	raw, err := json.Marshal(config)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(v.Dir, "config.json"), raw, 0o600); err != nil {
		return nil, err
	}
	err = b.o.Net.Start(ctx, network.VM{
		ID: id, Firecracker: files.Firecracker, Kernel: files.Image.Kernel, RootFS: files.Image.RootFS, Runner: runnerPath,
		CPUs: cpus, MemoryMB: memoryMB, Public: public, Lifetime: lifetime, ConsoleBytes: consoleCap,
	})
	if err != nil {
		return nil, err
	}
	wait, cancel := context.WithTimeout(ctx, bootTime)
	defer cancel()
	go func() { // no use waiting for one that has ended
		if b.o.Net.Wait(wait, id) == nil {
			cancel()
		}
	}()
	if v.c, err = connect(wait, v.Dir); err != nil {
		return nil, err
	}
	m, err := v.c.expect(wait, "ready", nil)
	if err != nil {
		return nil, err
	}
	if !image.Speaks(m.Contract) {
		return nil, fmt.Errorf("the VM speaks version %d of the contract, not %d to %d", m.Contract, image.OldestContract, image.Contract)
	}
	if !b.canTake(files.Image, m.Features) && v.disk != nil {
		if owner != nil {
			return nil, errors.New("this VM image cannot take another runner than its own")
		}
		v.disk = nil
		b.mu.Lock()
		v.RunnerVersion = files.Image.RunnerVersion
		b.mu.Unlock()
	}
	v.late = v.cached && slices.Contains(m.Features, "late_cache") && slices.Contains(m.Features, "cache_base")
	b.o.Log.Debug("VM is ready", "vm", id, "seconds", time.Since(v.Created).Seconds())
	return v, nil
}

// filesOr returns the given files, or else those of jobs.
func (b *Backend) filesOr(f *Files) (Files, error) {
	if f != nil {
		return *f, nil
	}
	return b.o.Files()
}

// machine is Firecracker's configuration. Paths are relative to the VM's folder,
// which is all it can see in a jail.
func machine(img image.Image, l network.Link, cpus, memoryMB int, engine string) map[string]any {
	mask := make([]string, 4)
	for i := range mask {
		mask[i] = fmt.Sprint(0xff << max(0, 8-max(0, l.Guest.Bits()-8*i)) & 0xff)
	}
	args := fmt.Sprintf("%s ip=%s::%s:%s::eth0:off", img.BootArgs, l.Guest.Addr(), l.Gateway, strings.Join(mask, "."))
	for _, d := range l.DNS[:min(2, len(l.DNS))] {
		args += ":" + d.String()
	}
	nic := map[string]any{"iface_id": "eth0", "host_dev_name": l.Device}
	if l.MAC != "" {
		nic["guest_mac"] = l.MAC
	}
	return map[string]any{
		"boot-source": map[string]any{"kernel_image_path": "vmlinux", "boot_args": args},
		"drives": []any{
			drive("rootfs", "rootfs.img", true, engine),
			drive("scratch", "scratch.img", false, engine),
		},
		"machine-config":     map[string]any{"vcpu_count": cpus, "mem_size_mib": memoryMB},
		"network-interfaces": []any{nic},
		"vsock":              map[string]any{"guest_cid": 3, "uds_path": "v.sock"},
		"entropy":            map[string]any{},
	}
}

// drive is a disk of the VM. The read-only ones need the engine too: while other
// writes keep the disk busy, a single read of the root disk can take 14 seconds,
// and with syncEngine the VM has no network for that long.
//
// Firecracker's default cache_type is right for both engines: a guest's flush does
// not reach the host's disk, but a write is reported as done only once the host's
// kernel has it, so all that reads the file after the VM's end sees it. A cache is
// flushed by the host before it replaces an older one; a power cut before that
// loses only the new one.
func drive(id, path string, readOnly bool, engine string) map[string]any {
	return map[string]any{"drive_id": id, "path_on_host": path, "is_root_device": id == "rootfs", "is_read_only": readOnly, "io_engine": engine}
}

// linkOrCopy gives a VM a file to read, also from another drive.
func linkOrCopy(from, to string) error {
	if os.Link(from, to) == nil {
		return nil
	}
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Chmod(0o644), out.Close())
}

func sparse(path string, size int64) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return errors.Join(f.Truncate(size), f.Close())
}

func bootID() string {
	raw, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(raw))
}

// process names one process between two starts of this machine. Its number alone
// would not do, because the kernel uses numbers again.
type process struct {
	PID     int    `json:"pid"`
	Started string `json:"started"` // as the kernel counts it
}

// self is this process.
func self() *process {
	p := &process{PID: os.Getpid()}
	p.Started, _ = startOf(p.PID)
	return p
}

func (p *process) alive() bool {
	started, ok := startOf(p.PID)
	return ok && started == p.Started
}

// startOf says when a process started, if it still runs.
func startOf(pid int) (string, bool) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return "", false
	}
	// The program's name comes before the last ")", and can hold anything.
	f := strings.Fields(string(raw[bytes.LastIndexByte(raw, ')')+1:]))
	if len(f) < 20 || f[0] == "Z" || f[0] == "X" {
		return "", false
	}
	return f[19], true
}

// save writes the record as it is now. Callers must not hold the backend's lock:
// this waits for the disk.
func (v *vm) save() error {
	v.noting.Lock()
	defer v.noting.Unlock()
	if v.gone {
		return nil
	}
	v.b.mu.Lock()
	r := v.record
	v.b.mu.Unlock()
	return v.b.write(v.b.recordFile(v.ID), r)
}

// Name is the runner's.
func (v *vm) Name() string { return v.Runner }

// run hands over the request and returns once the guest runs it.
func (v *vm) run(ctx context.Context, r request) error {
	ctx, cancel := context.WithTimeout(ctx, startTime)
	defer cancel()
	r.Type, r.Runner = "start", v.disk
	if err := v.c.send(r); err != nil {
		return err
	}
	_, err := v.c.expect(ctx, "running", nil)
	v.follow(err == nil)
	return err
}

func (v *vm) follow(on bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.followed = on
}

// Wait returns when the VM's process has ended.
func (v *vm) Wait(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	inner, cancel := context.WithCancel(ctx)
	ended, heard := make(chan error, 1), make(chan error, 1)
	go func() { ended <- v.b.o.Net.Wait(inner, v.ID) }()
	go func() { heard <- v.listen(inner) }()
	late, reported := (<-chan time.Time)(nil), v.reported
	var said error
	listening := true
	for {
		select {
		case said = <-heard:
			listening = false
			if late == nil && (v.done() || said != nil) {
				late = time.After(endTime)
			}
		case <-reported:
			reported = nil
			if late == nil {
				late = time.After(v.b.grace)
			}
		case <-late:
			if ctx.Err() == nil {
				v.b.o.Log.Warn("a VM did not end by itself", "vm", v.ID)
				why := errors.New("the VM did not end after its job")
				if said != nil {
					why = said
				}
				v.stop(why)
			}
			late = time.After(v.b.again) // in case that failed
		case err := <-ended:
			if listening && ctx.Err() == nil { // its last words may still be on their way
				select {
				case said = <-heard:
				case <-time.After(time.Second):
				}
			}
			cancel()
			if ctx.Err() == nil {
				v.collectCache()
			}
			v.mu.Lock()
			defer v.mu.Unlock()
			switch {
			case ctx.Err() != nil:
				return ctx.Err()
			case v.why != nil && v.finished: // not what ended the job
				return fmt.Errorf("after its job: %s", v.why.Error())
			case v.why != nil:
				return v.why
			case said != nil:
				return said
			case !v.finished:
				if !v.followed {
					err := v.explain(ctx, errors.New("the VM ended, and whether its job had finished is not known"))
					var killed *runner.Ended
					if errors.As(err, &killed) { // but that may have been after the job
						killed.At = time.Unix(0, 0)
						if info, err := os.Stat(filepath.Join(v.Dir, "ended")); err == nil {
							killed.At = info.ModTime()
						}
					}
					return err
				}
				return v.explain(ctx, &runner.Ended{Why: "the VM ended before its job did"})
			case v.refused:
				return v.b.refusedRunner(v)
			}
			return err
		}
	}
}

// explain replaces err by what the network's side knows about the end of the VM's
// process, such as that it was killed for its memory.
func (v *vm) explain(ctx context.Context, err error) error {
	if v.Dir == "" {
		return err
	}
	// The connection can break a moment before the reason is known.
	wait, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if v.b.o.Net.Wait(wait, v.ID) != nil {
		return err // it still runs
	}
	raw, e := os.ReadFile(filepath.Join(v.Dir, "ended"))
	if e != nil || len(raw) == 0 {
		return err
	}
	return &runner.Ended{Why: string(raw)}
}

func (v *vm) done() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.finished
}

// listen follows the guest until it says that it finished, reconnecting as
// needed. nil also means that it stopped listening to a guest that talks too
// much; the end of the process says enough.
func (v *vm) listen(ctx context.Context) error {
	defer func() {
		if v.c != nil {
			v.c.Close()
		}
	}()
	heard := 0
	for {
		if v.c == nil {
			c, err := connect(ctx, v.Dir)
			if err != nil {
				return nil // ctx ended: the VM did, or the service
			}
			v.c = c
		}
		m, err := v.c.next(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			v.c.Close()
			v.c = nil
			heard += 1 << 10 // so that a guest cannot make this loop forever
			if err != io.EOF {
				heard += maxLine
			}
			if heard > heardCap {
				v.follow(false)
				return nil
			}
			select {
			case <-ctx.Done():
			case <-time.After(500 * time.Millisecond):
			}
			continue
		}
		v.follow(true)
		switch m.Type {
		case "finished":
			v.mu.Lock()
			v.finished, v.clean, v.refused = true, m.Cache.Clean, m.ExitCode == refusedCode
			v.mu.Unlock()
			v.mounted("") // if it never said
			return nil
		case "error":
			return &runner.Ended{Why: "the VM reported a problem, which the log names", Err: fmt.Errorf("the VM reports: %.500q", m.Message)}
		case "job_started":
			v.giveCache(ctx)
		case "cache_mounted":
			v.mounted(m.Cache.State)
		case "ready": // recorded, but the service ended before it sent the job
			err := errors.New("the VM never got its job")
			v.stop(err)
			return err
		}
		if heard += 256 + len(m.Data) + len(m.Message); heard > heardCap {
			v.follow(false)
			return nil
		}
	}
}

// stop ends the process, and makes Wait return why.
func (v *vm) stop(why error) {
	v.mu.Lock()
	if v.why == nil {
		v.why = why
	}
	v.mu.Unlock()
	v.keepConsole()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := v.b.o.Net.Remove(ctx, v.ID); err != nil {
		v.b.o.Log.Error("could not end a VM", "vm", v.ID, "error", err)
	}
}

func (v *vm) Destroy(ctx context.Context) error {
	if !v.done() {
		v.keepConsole()
	}
	if err := v.remove(ctx); err != nil {
		return err
	}
	v.b.wake()
	return nil
}

func (v *vm) remove(ctx context.Context) error {
	if err := v.b.o.Net.Remove(ctx, v.ID); err != nil {
		return err
	}
	if err := v.b.untrack(v); err != nil {
		return err
	}
	v.b.dropCache(v)
	return nil
}

// keepConsole saves the console of a VM that did not end well. Jobs can write to
// it, so it is only for people, capped in size and number, and safe for a terminal.
func (v *vm) keepConsole() {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.saved || v.Dir == "" {
		return
	}
	f, err := os.OpenFile(filepath.Join(v.Dir, "console.log"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) // no link, no waiting for a pipe
	if err != nil {
		return
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, consoleCap))
	if err != nil || len(raw) == 0 {
		return
	}
	v.saved = true
	dir := filepath.Join(v.b.o.Dir, "logs")
	name := time.Now().UTC().Format("20060102-150405.000") + "-" + v.ID + ".log"
	if err := config.WriteFile(filepath.Join(dir, name), printable(raw)); err != nil {
		return
	}
	old, _ := filepath.Glob(filepath.Join(dir, "*.log")) // sorted, so by time
	for len(old) > keptLogs {
		_ = os.Remove(old[0])
		old = old[1:]
	}
}

// printable replaces what can take over a terminal, such as control characters.
func printable(raw []byte) []byte {
	raw = bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
	return bytes.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || unicode.IsPrint(r) && r != utf8.RuneError {
			return r
		}
		return '?'
	}, raw)
}

// allocated is how much disk a sparse file takes.
func allocated(path string) int64 {
	var s syscall.Stat_t
	if syscall.Stat(path, &s) != nil {
		return 0
	}
	return s.Blocks * 512
}
