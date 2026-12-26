package tart

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/disk"
)

// record is the note about one VM. It is written before the VM exists and
// deleted after it is gone, so that nothing is ever left without one.
type record struct {
	Name   string `json:"name"` // of the VM
	Kind   Kind   `json:"kind"`
	Runner string `json:"runner,omitempty"`
	Target string `json:"target,omitempty"`
	Given  bool   `json:"given,omitempty"` // it has, or may have, a job
	// Until is for a VM without a job: another process may use it so long.
	Until   time.Time `json:"until,omitzero"`
	Created time.Time `json:"created"`
}

// vm is one VM. The process that runs it outlives ours. It holds a lock on a
// file of ours, which the system drops when the process ends, however it ends:
// unlike a process number, this can never point to something else later.
type vm struct {
	b    *Backend
	told bool // that its job ended; guarded by Backend.mu

	mu  sync.Mutex
	rec record
	why error // why it was stopped, if not at its own wish
}

func (b *Backend) track(r record) *vm {
	b.mu.Lock()
	defer b.mu.Unlock()
	if v := b.vms[r.Name]; v != nil {
		return v
	}
	v := &vm{b: b, rec: r}
	b.vms[r.Name] = v
	return v
}

func (v *vm) file(suffix string) string { return filepath.Join(v.b.runs(), v.rec.Name+suffix) }

func (v *vm) save() error { return config.WriteJSON(v.file(".json"), v.rec) }

// boot makes a VM from the kind's image and starts it. It returns when the VM
// answers. After an error nothing is left.
func (b *Backend) boot(ctx context.Context, r record, cpus, memoryMB int) (*vm, error) {
	if _, err := b.Image(r.Kind); err != nil {
		return nil, err
	}
	v, err := b.note(r)
	if err != nil {
		return nil, err
	}
	if err := b.start(ctx, v, r.Kind.image(), size(cpus, memoryMB)...); err != nil {
		return nil, err
	}
	return v, nil
}

func size(cpus, memoryMB int) []string {
	return []string{"--cpu", strconv.Itoa(cpus), "--memory", strconv.Itoa(memoryMB)}
}

// start is boot for a VM that is noted already, from any image.
func (b *Backend) start(ctx context.Context, v *vm, from string, set ...string) (err error) {
	defer func() {
		if err != nil {
			b.discard(ctx, v)
		}
	}()
	own, err := b.own(ctx)
	if err != nil {
		return err
	}
	routes, err := b.networks(ctx)
	if err != nil {
		return err
	}
	name := v.rec.Name
	if _, err := b.tart(ctx, "clone", from, name); err != nil {
		return fmt.Errorf("making a VM: %w", err)
	}
	if v.rec.Kind == MacOS {
		// Two VMs must not run with the same identity, which a copy of a macOS VM
		// shares with its image. Tart gives Linux VMs a new one by itself.
		set = append(set, "--random-serial")
	}
	if _, err := b.tart(ctx, append([]string{"set", name}, set...)...); err != nil {
		return fmt.Errorf("setting the VM's size: %w", err)
	}
	args := append([]string{"run", name, "--no-graphics", "--no-audio", "--no-clipboard"}, networkArgs(own, routes)...)
	if err := v.launch(ctx, args); err != nil {
		return fmt.Errorf("starting the VM: %w", err)
	}
	// It answers when Tart's agent runs in it: in macOS, after the login.
	up, cancel := context.WithTimeout(ctx, b.o.Times.Boot)
	defer cancel()
	for {
		try, stop := context.WithTimeout(up, 10*time.Second)
		_, err := b.guest(try, name, "", "true")
		stop()
		if err == nil {
			return nil
		}
		if !v.alive() {
			return fmt.Errorf("the VM ended while it started: %s", explain(v.log()))
		}
		select {
		case <-up.Done():
			return fmt.Errorf("the VM did not answer within %s: %w", b.o.Times.Boot, err)
		case <-time.After(b.o.Times.Poll):
		}
	}
}

// place is note for a VM without a job, which can wait: a test or a new image
// must not fail because jobs have both places of macOS VMs. From then on the VM
// may be used for limit.
func (b *Backend) place(ctx context.Context, r record, limit time.Duration) (*vm, error) {
	for n := 0; ; n++ {
		if n%60 == 0 { // what a killed test left would else keep its place
			b.sweep(ctx)
		}
		r.Until = time.Now().Add(limit + spare)
		v, err := b.note(r)
		if !errors.Is(err, errNoPlace) {
			return v, err
		}
		if n == 0 {
			b.o.Notice(err.Error() + ". Waiting for one to end")
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("%w; none ended: %w", err, ctx.Err())
		case <-time.After(b.o.Times.Poll):
		}
	}
}

var errNoPlace = fmt.Errorf("%d macOS VMs are running, and Apple allows no more on one Mac", config.MacOSLimit)

// note writes the record of a new VM, unless it would be a macOS VM too many.
// The dispatcher keeps to that limit, too, but does not see the VM of a test.
func (b *Backend) note(r record) (*vm, error) {
	if err := b.private(); err != nil {
		return nil, err
	}
	// Held from counting to noting, also against another process.
	lock, err := os.OpenFile(filepath.Join(b.o.Dir, "places.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return nil, err
	}
	if r.Kind == MacOS && b.running(MacOS) >= config.MacOSLimit {
		return nil, errNoPlace
	}
	r.Created = time.Now()
	v := b.track(r)
	if err := v.save(); err != nil {
		return nil, err
	}
	return v, nil
}

// launch starts the process that runs the VM, apart from ours.
func (v *vm) launch(ctx context.Context, args []string) error {
	t, err := v.b.o.Tools(ctx)
	if err != nil {
		return err
	}
	// Checked each time: an update of Softnet takes its rights away.
	if err := v.b.o.Rights(t.Softnet); err != nil {
		return err
	}
	lock, err := os.OpenFile(v.file(".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	log, err := os.OpenFile(v.file(".log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer log.Close()
	cmd := v.b.command(context.Background(), t, args...)
	cmd.Stdout, cmd.Stderr = log, log // files, so that it can go on without us
	cmd.ExtraFiles = []*os.File{lock}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func(c *exec.Cmd) { _ = c.Wait() }(cmd) // if it ends before we do
	return nil
}

// alive reports whether the VM's process runs.
func (v *vm) alive() bool {
	f, err := os.Open(v.file(".lock"))
	if err != nil {
		return false
	}
	defer f.Close() // drops the lock, too
	return errors.Is(syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB), syscall.EWOULDBLOCK)
}

// log is the end of what Tart printed.
func (v *vm) log() string {
	raw, _ := os.ReadFile(v.file(".log"))
	return strings.TrimSpace(string(raw[max(0, len(raw)-1000):]))
}

// explain adds to Tart's words what a person can do about them.
func explain(said string) string {
	switch {
	case strings.Contains(said, "exceeds the system limit"):
		return said + ". Apple allows two macOS VMs at once, and another program runs some"
	case strings.Contains(said, "SecKeyCreateRandomKey_ios failed"), strings.Contains(said, "Failed to generate keypair"),
		strings.Contains(said, "Interaction is not allowed with the Security Server"):
		return said + ". macOS keeps a key for each VM in the login keychain, which is locked. Log in to the Mac on its screen once"
	case said == "":
		return "Tart did not say why"
	}
	return said
}

func (v *vm) Name() string { return v.rec.Runner }

// Wait returns when the VM has ended. The guest shuts itself down after its job.
func (v *vm) Wait(ctx context.Context) error {
	tick := time.NewTicker(v.b.o.Times.Poll)
	defer tick.Stop()
	for n := 1; v.alive(); n++ {
		if n%30 == 0 {
			v.watchDisk()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.why
}

// watchDisk ends the newest VM before the disk is full, which would harm all of
// them and the Mac.
func (v *vm) watchDisk() {
	if _, err := v.b.o.Room(v.b.o.Dir, "", 0, disk.KeepMB); err == nil {
		return
	}
	for _, r := range v.b.records() {
		if r.Created.After(v.rec.Created) {
			return
		}
	}
	v.mu.Lock()
	v.why = errors.New("this Mac's disk is nearly full, so the newest job was ended")
	v.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := v.stop(ctx); err != nil {
		v.b.o.Log.Error("could not stop a VM", "runner", v.rec.Runner, "error", err)
	}
}

// stop ends the VM and returns when its process is gone.
func (v *vm) stop(ctx context.Context) error {
	if !v.alive() {
		return nil
	}
	_, err := v.b.tart(ctx, "stop", v.rec.Name, "--timeout", strconv.Itoa(max(1, int(v.b.o.Times.Stop.Seconds()))))
	for v.alive() { // the error alone may only mean that it ended just before
		select {
		case <-ctx.Done():
			return errors.Join(fmt.Errorf("the VM %s does not end", v.rec.Name), err)
		case <-time.After(v.b.o.Times.Poll):
		}
		if err != nil {
			_, err = v.b.tart(ctx, "stop", v.rec.Name, "--timeout", "1")
		}
	}
	return nil
}

// Destroy ends the VM and deletes it, the note about it last.
func (v *vm) Destroy(ctx context.Context) error {
	if err := v.stop(ctx); err != nil {
		return err
	}
	if v.b.exists(v.rec.Name) {
		if _, err := v.b.tart(ctx, "delete", v.rec.Name); err != nil && v.b.exists(v.rec.Name) {
			return fmt.Errorf("deleting the VM: %w", err)
		}
	}
	v.b.mu.Lock()
	defer v.b.mu.Unlock()
	for _, suffix := range []string{".log", ".lock", ".json"} {
		if err := os.Remove(v.file(suffix)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	delete(v.b.vms, v.rec.Name)
	return nil
}
