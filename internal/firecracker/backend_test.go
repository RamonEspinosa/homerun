//go:build linux

package firecracker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/disk"
	"github.com/RamonEspinosa/homerun/internal/image"
	"github.com/RamonEspinosa/homerun/internal/network"
	"github.com/RamonEspinosa/homerun/internal/network/proof"
	"github.com/RamonEspinosa/homerun/internal/runner"
	"github.com/RamonEspinosa/homerun/internal/secret"
)

// fakeNet stands for a network and the VMs in it: each "VM" is a goroutine that
// speaks the guest's side of the contract.
type fakeNet struct {
	reserved func(id string) // when a place was given
	dir      string
	console  string // what the VM adds to its console
	// job plays the guest from the request on; the VM ends when it returns.
	job func(g *guest, r request)

	mu     sync.Mutex
	vms    map[string]*guest
	starts int
	public netip.Addr // as the last VM's Start got it
	parts  string     // see network.Versioned
	ready  string     // what guests say first, if not the usual
	fail   error
	stuck  int // how many calls of Remove fail
	most   int
}

type guest struct {
	id   string
	l    net.Listener
	end  chan struct{}
	once sync.Once

	mu    sync.Mutex
	conn  net.Conn
	state string
	got   chan request
	disks chan cacheAnswer
}

// kill ends the VM, and with it its connections.
func (g *guest) kill() {
	g.once.Do(func() {
		close(g.end)
		g.l.Close()
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.conn != nil {
			g.conn.Close()
		}
	})
}

// say changes the state, which every new connection hears first.
func (g *guest) say(s string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.state = s
	if g.conn != nil {
		fmt.Fprintln(g.conn, s)
	}
}

func (g *guest) serve() {
	for {
		c, err := g.l.Accept()
		if err != nil {
			return
		}
		go func() {
			r := bufio.NewReader(c)
			if line, _ := r.ReadString('\n'); line != "CONNECT 1024\n" {
				c.Close()
				return
			}
			g.mu.Lock()
			g.conn = c
			fmt.Fprintf(c, "OK 7\n%s\n", g.state)
			g.mu.Unlock()
			for {
				line, err := r.ReadString('\n')
				if err != nil {
					return
				}
				var q request
				_ = json.Unmarshal([]byte(line), &q)
				if q.Type == "cache" {
					var a cacheAnswer
					_ = json.Unmarshal([]byte(line), &a)
					g.disks <- a
					continue
				}
				g.got <- q
			}
		}()
	}
}

func (n *fakeNet) Name() string                { return "fake" }
func (n *fakeNet) Ready(context.Context) error { return nil }
func (n *fakeNet) Allow(t string) error {
	if t != "o/r" {
		return errors.New("not allowed: " + t)
	}
	return nil
}
func (n *fakeNet) Reserve(_ context.Context, id string) (network.Place, error) {
	dir := filepath.Join(n.dir, id)
	if n.reserved != nil {
		defer n.reserved(id)
	}
	return network.Place{Dir: dir, Link: network.Link{Device: "tap", Guest: netip.MustParsePrefix("10.1.2.3/30"), Gateway: netip.MustParseAddr("10.1.2.1")}}, os.MkdirAll(dir, 0o700)
}

func (n *fakeNet) Start(_ context.Context, v network.VM) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.starts++
	n.public = v.Public
	if n.fail != nil {
		return n.fail
	}
	_ = os.WriteFile(filepath.Join(n.dir, v.ID, "console.log"), []byte("console of "+v.ID+n.console), 0o600)
	f, err := os.Open(filepath.Join(n.dir, v.ID))
	if err != nil {
		return err
	}
	defer f.Close()
	l, err := net.Listen("unix", fmt.Sprintf("/proc/self/fd/%d/v.sock", f.Fd()))
	if err != nil {
		return err
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	g := &guest{id: v.ID, l: l, end: make(chan struct{}), got: make(chan request, 1), disks: make(chan cacheAnswer, 9), state: `{"type":"ready","contract":1,"features":["late_cache","cache_base"]}`}
	if n.ready != "" {
		g.state = n.ready
	}
	n.vms[v.ID] = g
	n.most = max(n.most, len(n.vms))
	go g.serve()
	go func() {
		select {
		case r := <-g.got:
			n.job(g, r)
			g.kill()
		case <-g.end:
		}
	}()
	return nil
}

func (n *fakeNet) guest(id string) *guest {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.vms[id]
}

func (n *fakeNet) Wait(ctx context.Context, id string) error {
	g := n.guest(id)
	if g == nil {
		return nil
	}
	select {
	case <-g.end:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (n *fakeNet) Remove(_ context.Context, id string) error {
	n.mu.Lock()
	stuck := n.stuck > 0
	if stuck {
		n.stuck--
	}
	n.mu.Unlock()
	if stuck {
		return errors.New("stuck")
	}
	if g := n.guest(id); g != nil {
		g.kill()
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	delete(n.vms, id)
	return os.RemoveAll(filepath.Join(n.dir, id))
}

func (n *fakeNet) List(context.Context) ([]string, error) {
	entries, _ := os.ReadDir(n.dir)
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out, nil
}

func (n *fakeNet) count() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.vms)
}

const (
	running  = `{"type":"running","cache":null}`
	finished = `{"type":"finished","exit_code":0,"cache":null}`
)

func quick(g *guest, _ request) {
	g.say(running)
	g.say(finished)
	time.Sleep(20 * time.Millisecond)
}

type rig struct {
	*Backend
	net *fakeNet
}

func newRig(t *testing.T, dir string, n *fakeNet) rig {
	b := New(Options{Net: n, Dir: dir, Log: slog.New(slog.DiscardHandler), Files: func() (Files, error) {
		return Files{Image: image.Image{Manifest: image.Manifest{BootArgs: "quiet"}}}, nil
	}})
	b.proven = true // the check itself needs a real VM
	t.Cleanup(b.Close)
	return rig{b, n}
}

func fresh(t *testing.T, job func(*guest, request)) rig {
	// Long on purpose: socket paths are limited, folder names are not.
	dir := filepath.Join(t.TempDir(), strings.Repeat("long", 30))
	return newRig(t, dir, &fakeNet{dir: filepath.Join(dir, "net"), job: job, vms: map[string]*guest{}})
}

func (r rig) configure(t *testing.T, prestart bool) {
	t.Helper()
	if err := r.Configure(runner.Setup{Limit: 1, CPUs: 2, MemoryMB: 1, Prestart: prestart, Cache: true, Targets: []string{"o/r"}}); err != nil {
		t.Fatal(err)
	}
}

func (r rig) until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("timed out: " + what)
		}
	}
}

func (r rig) hasWaiting() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.waiting != nil
}

var spec = runner.Spec{Name: "m-1", Target: "o/r", JITConfig: secret.New("jit-value")}

func TestJobLeavesNothingBehind(t *testing.T) {
	var got request
	var size int64
	var r rig
	r = fresh(t, func(g *guest, q request) {
		if info, err := os.Stat(filepath.Join(r.net.dir, g.id, "scratch.img")); err == nil {
			size = info.Size()
		}
		got = q
		quick(g, q)
	})
	r.configure(t, false)
	i, err := r.Start(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(r.recordFile(i.(*vm).ID))
	scratch := size
	if !strings.Contains(string(raw), "m-1") || strings.Contains(string(raw), "jit-value") {
		t.Errorf("record: %s", raw)
	}
	if err := i.Wait(t.Context()); err != nil {
		t.Error(err)
	}
	if free, _ := disk.FreeMB(r.o.Dir); scratch > int64(free)<<20 || scratch > MaxScratchMB<<20 {
		t.Errorf("the job was promised a disk of %d MB, and %d MB are free", scratch>>20, free)
	}
	if got.JITConfig != "jit-value" || got.Script != "" || got.Type != "start" {
		t.Errorf("the guest got %+v", got)
	}
	for range 2 {
		if err := i.Destroy(t.Context()); err != nil {
			t.Error(err)
		}
	}
	for _, dir := range []string{r.net.dir, filepath.Join(r.o.Dir, "vms"), filepath.Join(r.o.Dir, "logs")} {
		if left, _ := os.ReadDir(dir); len(left) != 0 {
			t.Errorf("left in %s: %v", dir, left)
		}
	}
}

func TestStartIsRefused(t *testing.T) {
	r := fresh(t, quick)
	if _, err := r.Start(t.Context(), spec); err == nil {
		t.Error("started before Configure")
	}
	r.configure(t, false)
	other := spec
	other.Target = "o/other"
	if _, err := r.Start(t.Context(), other); err == nil {
		t.Error("the network does not allow this repo")
	}
	if err := r.Configure(runner.Setup{Targets: []string{"o/r", "o/other"}}); err == nil {
		t.Error("a repo that is not allowed was accepted")
	}
	r.proven = false
	if _, err := r.Start(t.Context(), spec); err == nil || r.net.starts != 0 {
		t.Error("started without a checked block")
	}
	r.proven = true
	r.o.KeepDiskMB = 1 << 40
	if _, err := r.Start(t.Context(), spec); err == nil || !strings.Contains(err.Error(), "Free up at least") {
		t.Errorf("full disk: %v", err)
	}
}

func TestFailuresLeaveNothing(t *testing.T) {
	for name, job := range map[string]func(*guest, request){
		"it says no":  func(g *guest, _ request) { g.say(`{"type":"error","message":"no"}`); time.Sleep(50 * time.Millisecond) },
		"it dies":     func(*guest, request) {},
		"it babbles":  func(g *guest, _ request) { g.say("hello") },
		"a long line": func(g *guest, _ request) { g.say(strings.Repeat("x", 2*maxLine)) },
	} {
		r := fresh(t, job)
		r.configure(t, false)
		if _, err := r.Start(t.Context(), spec); err == nil {
			t.Errorf("%s: no error", name)
		}
		if left, _ := r.records(); len(left) != 0 || r.net.count() != 0 {
			t.Errorf("%s: left %v", name, left)
		}
		if logs, _ := filepath.Glob(filepath.Join(r.o.Dir, "logs", "*.log")); len(logs) != 1 {
			t.Errorf("%s: %d consoles kept", name, len(logs))
		}
	}
}

func TestAKeptConsoleIsSafeForATerminal(t *testing.T) {
	for in, want := range map[string]string{
		"Linux 6\r\nä\tok\n":              "Linux 6\nä\tok\n",
		"\x1b]0;title\a\x1b[2Jx\ry\b\x7f": "?]0;title??[2Jx?y??",
		"\u009b31m \u202e \x9b\xff":       "?31m ? ??",
	} {
		if got := string(printable([]byte(in))); got != want {
			t.Errorf("%q became %q, not %q", in, got, want)
		}
	}
	r := fresh(t, func(*guest, request) {})
	r.configure(t, false)
	r.net.console = "\x1b[2Jdone\n"
	if _, err := r.Start(t.Context(), spec); err == nil {
		t.Fatal("no error")
	}
	logs, _ := filepath.Glob(filepath.Join(r.o.Dir, "logs", "*.log"))
	if len(logs) != 1 {
		t.Fatalf("%d consoles kept", len(logs))
	}
	if raw, _ := os.ReadFile(logs[0]); !strings.HasSuffix(string(raw), "?[2Jdone\n") {
		t.Errorf("kept %q", raw)
	}
}

func TestVMThatEndsWithoutAWord(t *testing.T) {
	r := fresh(t, func(g *guest, _ request) { g.say(running); time.Sleep(30 * time.Millisecond) })
	r.configure(t, false)
	i, err := r.Start(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := i.Wait(t.Context()); err == nil || !strings.Contains(err.Error(), "before its job") {
		t.Error(err)
	}
}

// The guest reports with exit code 7 that GitHub refused its runner as too old.
func TestARefusedRunnerIsReported(t *testing.T) {
	for code, refused := range map[int]bool{0: false, 1: false, 7: true} {
		r := fresh(t, func(g *guest, _ request) {
			g.say(running)
			g.say(fmt.Sprintf(`{"type":"finished","exit_code":%d,"cache":null}`, code))
			time.Sleep(20 * time.Millisecond)
		})
		r.configure(t, false)
		i, err := r.Start(t.Context(), spec)
		if err != nil {
			t.Fatal(err)
		}
		if err := i.Wait(t.Context()); errors.Is(err, runner.ErrRefused) != refused || (err != nil) != refused {
			t.Errorf("exit code %d: %v", code, err)
		}
	}
}

// A job can leave Docker hung, and then the guest never says that it finished.
func TestHungVMEndsSoonAfterItsJob(t *testing.T) {
	hang := func(g *guest, _ request) { g.say(running); <-g.end }
	r := fresh(t, hang)
	r.grace = 100 * time.Millisecond
	r.configure(t, false)
	i, err := r.Start(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { waited <- i.Wait(t.Context()) }()
	r.JobEnded("another", runner.Job{Result: "succeeded"})
	select {
	case err := <-waited:
		t.Fatalf("ended without a word from GitHub about its job: %v", err)
	case <-time.After(5 * r.grace):
	}
	r.JobEnded(spec.Name, runner.Job{Result: "succeeded"})
	r.JobEnded(spec.Name, runner.Job{Result: "succeeded"}) // GitHub may repeat itself
	select {
	case err := <-waited:
		if err == nil || !strings.Contains(err.Error(), "did not end after its job") {
			t.Error(err)
		}
	case <-time.After(time.Minute): // the disk can be slow
		t.Fatal("the VM still holds its slot")
	}
	if err := i.Destroy(t.Context()); err != nil || r.net.count() != 0 {
		t.Errorf("%d VMs left, %v", r.net.count(), err)
	}

	// The service may restart between GitHub's word and the end.
	if i, err = r.Start(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	r.JobEnded(spec.Name, runner.Job{Result: "succeeded"})
	r.Close()
	next := newRig(t, r.o.Dir, r.net)
	next.grace = r.grace
	found, err := next.Recover(t.Context())
	if err != nil || len(found) != 1 {
		t.Fatalf("found %v, %v", found, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if err := found[0].Wait(ctx); err == nil || ctx.Err() != nil {
		t.Errorf("after a restart: %v", err)
	}
	_ = found[0].Destroy(t.Context())
	next.JobEnded(spec.Name, runner.Job{})
	if all, err := next.records(); err != nil || len(all) != 0 {
		t.Errorf("records left: %v, %v", all, err)
	}
}

// Commands ask this beside the service, or while it does not know its VMs.
func TestRunningTellsLiveVMsFromEndedOnes(t *testing.T) {
	done := make(chan struct{})
	r := fresh(t, func(g *guest, _ request) { g.say(running); <-done })
	r.configure(t, false)
	i, err := r.Start(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	other := newRig(t, r.o.Dir, r.net)
	if names, err := other.Running(); err != nil || len(names) != 1 || names[0] != spec.Name {
		t.Errorf("%v %v", names, err)
	}
	close(done)
	_ = i.Wait(t.Context())
	if left, err := other.Jobs(); err != nil || len(left) != 1 {
		t.Fatalf("this proves nothing: %v %v", left, err)
	}
	if names, err := other.Running(); err != nil || len(names) != 0 {
		t.Errorf("an ended VM still counts: %v %v", names, err)
	}
	_ = i.Destroy(t.Context())
}

// Writing a record can take half a minute on a busy disk. What GitHub says about
// other jobs must not wait for that.
func TestASlowDiskDoesNotHoldUpGitHubsWord(t *testing.T) {
	r := fresh(t, func(g *guest, _ request) { g.say(running); <-g.end })
	r.configure(t, false)
	slow, writing := make(chan struct{}), make(chan struct{}, 9)
	var mu sync.Mutex
	var last record
	write := r.write
	r.write = func(path string, v any) error {
		if v.(record).Runner != "" { // not the first note, from the VM's boot
			writing <- struct{}{}
			<-slow
		}
		mu.Lock()
		last = v.(record)
		mu.Unlock()
		return write(path, v)
	}
	quickly := func(what string, f func()) {
		t.Helper()
		done := make(chan struct{})
		go func() { f(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			close(slow)
			t.Fatal(what, "waits for the disk")
		}
	}
	started := make(chan runner.Instance, 1)
	go func() {
		i, err := r.Start(t.Context(), spec)
		if err != nil {
			t.Error(err)
		}
		started <- i
	}()
	<-writing
	quickly("JobStarted", func() { r.JobStarted("another", runner.Job{}) })
	quickly("JobEnded", func() { r.JobEnded(spec.Name, runner.Job{Result: "succeeded"}) })
	select {
	case <-started:
		t.Error("the job was handed over before its note was safe")
	case <-time.After(50 * time.Millisecond):
	}
	close(slow)
	i := <-started
	if i == nil {
		t.FailNow()
	}
	r.until(t, "the job's end is noted", func() bool { mu.Lock(); defer mu.Unlock(); return !last.JobEnded.IsZero() })
	if err := i.Destroy(t.Context()); err != nil {
		t.Error(err)
	}
	if err := i.(*vm).save(); err != nil { // one that was still on its way
		t.Error(err)
	}
	if all, err := r.records(); err != nil || len(all) != 0 {
		t.Errorf("records left: %v, %v", all, err)
	}
}

// What GitHub says about a VM's job comes while other things write its record or
// delete it. The last record must hold everything, and none may come back.
func TestRecordsAreNeitherLostNorRevived(t *testing.T) {
	r := fresh(t, quick)
	pause := func() { time.Sleep(time.Duration(rand.IntN(300)) * time.Microsecond) }
	write := r.write
	r.write = func(path string, v any) error { pause(); err := write(path, v); pause(); return err }
	for n := range 200 {
		v := r.newVM(record{ID: fmt.Sprintf("%s%d", r.mark(), n), Runner: fmt.Sprint("runner", n)})
		r.track(v)
		var all sync.WaitGroup
		all.Go(func() { _ = v.save() })
		all.Go(func() { pause(); r.JobStarted(v.Runner, runner.Job{Name: "build"}) })
		all.Go(func() { pause(); r.JobEnded(v.Runner, runner.Job{}) })
		if n%2 == 0 { // deleted meanwhile
			pause()
			if err := r.untrack(v); err != nil {
				t.Fatal(err)
			}
		}
		all.Wait()
		r.wg.Wait() // for the notes
		raw, err := os.ReadFile(r.recordFile(v.ID))
		if n%2 == 0 {
			if !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("a deleted record came back: %s, %v", raw, err)
			}
			continue
		}
		var got record
		if err := errors.Join(err, json.Unmarshal(raw, &got)); err != nil || got.Job == nil || got.JobEnded.IsZero() || got.Runner != v.Runner {
			t.Fatalf("something was lost: %s, %v", raw, err)
		}
		if err := r.untrack(v); err != nil {
			t.Fatal(err)
		}
	}
}

func TestOneVMWaitsForEachJob(t *testing.T) {
	r := fresh(t, quick)
	r.configure(t, true)
	seen := map[string]bool{}
	for n := range 3 {
		r.until(t, "a VM waits", r.hasWaiting)
		r.mu.Lock()
		id := r.waiting.ID
		r.mu.Unlock()
		s := spec
		s.Name = fmt.Sprint("m-", n)
		i, err := r.Start(t.Context(), s)
		if err != nil {
			t.Fatal(err)
		}
		if got := i.(*vm).ID; got != id || seen[got] {
			t.Errorf("job %d ran in %s, not in the waiting %s, or in a used one", n, got, id)
		}
		seen[id] = true
		_ = i.Wait(t.Context())
		_ = i.Destroy(t.Context())
	}
	r.until(t, "a VM waits", r.hasWaiting)
	if r.net.most > 2 {
		t.Errorf("%d VMs at once", r.net.most)
	}
	// A dead one is noticed, and other sizes need another VM.
	r.mu.Lock()
	dead := r.waiting.ID
	r.mu.Unlock()
	r.net.guest(dead).kill()
	i, err := r.Start(t.Context(), spec)
	if err != nil || i.(*vm).ID == dead {
		t.Fatalf("the job went to a dead VM: %v", err)
	}
	_ = i.Destroy(t.Context())
	if err := r.Configure(runner.Setup{Limit: 1, CPUs: 1, MemoryMB: 2, Prestart: true, Cache: true, Targets: []string{"o/r"}}); err != nil {
		t.Fatal(err)
	}
	r.until(t, "a VM of the new size", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.waiting != nil && r.waiting.CPUs == 1
	})
	r.configure(t, false)
	r.until(t, "none waits when turned off", func() bool { return !r.hasWaiting() && r.net.count() == 0 })
}

func TestAJobOfAnotherSizeGetsItsOwnVM(t *testing.T) {
	r := fresh(t, quick)
	size := runner.Size{CPUs: 4, MemoryMB: 8}
	setup := runner.Setup{Limit: 2, CPUs: 2, MemoryMB: 1, Prestart: true, Cache: true, Targets: []string{"o/r"}}
	if err := r.Configure(setup); err != nil {
		t.Fatal(err)
	}
	r.until(t, "a VM waits", r.hasWaiting)
	start := func(name string, size runner.Size) (runner.Instance, error) {
		s := spec
		s.Name, s.Size = "m-"+name, size
		return r.Start(t.Context(), s)
	}
	i, err := start("large", size)
	if err != nil {
		t.Fatal(err)
	}
	if got := i.(runner.Sized).Size(); got != size {
		t.Errorf("got %+v", got)
	}
	if !r.hasWaiting() {
		t.Error("the waiting VM is gone, although there is memory for both")
	}
	_ = i.Destroy(t.Context())
	// The usual size gets the waiting VM.
	r.until(t, "a VM waits", r.hasWaiting)
	r.mu.Lock()
	waiting := r.waiting.ID
	r.mu.Unlock()
	if i, err = start("usual", runner.Size{CPUs: 2, MemoryMB: 1}); err != nil || i.(*vm).ID != waiting {
		t.Errorf("not in the waiting VM: %v", err)
	}
	_ = i.Destroy(t.Context())
	r.until(t, "a VM waits", r.hasWaiting)
	// Short of memory, the job goes first.
	r.mu.Lock()
	waiting = r.waiting.ID
	r.mu.Unlock()
	i, err = start("huge", runner.Size{CPUs: 4, MemoryMB: 1 << 40})
	if err != nil {
		t.Fatal(err)
	}
	if r.net.guest(waiting) != nil {
		t.Error("the waiting VM kept the memory that the job needs")
	}
	_ = i.Destroy(t.Context())
}

// One failed attempt to end a hung VM must not leave it its slot for a day.
func TestEndingAHungVMIsTriedAgain(t *testing.T) {
	r := fresh(t, func(g *guest, _ request) { g.say(running); <-g.end })
	r.grace, r.again = 10*time.Millisecond, 10*time.Millisecond
	r.configure(t, false)
	i, err := r.Start(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	r.net.mu.Lock()
	r.net.stuck = 2
	r.net.mu.Unlock()
	r.JobEnded(spec.Name, runner.Job{Result: "succeeded"})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := i.Wait(ctx); err == nil || ctx.Err() != nil {
		t.Error(err)
	}
}

func TestWaitingVMNeedsRoomWhenItsJobComes(t *testing.T) {
	r := fresh(t, quick)
	r.started.Do(func() {}) // no background work
	r.configure(t, false)
	v, err := r.boot(t.Context(), r.newID(), 2, 1)
	if err != nil {
		t.Fatal(err)
	}
	r.waiting = v
	r.o.KeepDiskMB = 1 << 40
	if _, err := r.Start(t.Context(), spec); err == nil || !strings.Contains(err.Error(), "Free up at least") {
		t.Errorf("full disk: %v", err)
	}
	if r.net.count() != 0 {
		t.Error("the waiting VM was not removed")
	}
}

func TestNoVMWaitsWithoutRepos(t *testing.T) {
	r := fresh(t, quick)
	r.configure(t, true)
	r.until(t, "a VM waits", r.hasWaiting)
	if err := r.Configure(runner.Setup{Limit: 1, CPUs: 2, MemoryMB: 1, Prestart: true}); err != nil {
		t.Fatal(err)
	}
	r.until(t, "none waits", func() bool { return !r.hasWaiting() && r.net.count() == 0 })
}

func TestNoVMWaitsWithoutMemory(t *testing.T) {
	r := fresh(t, quick)
	_ = r.Configure(runner.Setup{Limit: 1, CPUs: 1, MemoryMB: 1 << 40, Prestart: true, Targets: []string{"o/r"}})
	time.Sleep(100 * time.Millisecond)
	if r.net.starts != 0 {
		t.Error("a VM was started without room for it")
	}
}

// The job goes on while the service is down, and the next service hears its end.
func TestRestart(t *testing.T) {
	end := make(chan struct{})
	job := func(g *guest, _ request) { g.say(running); <-end; g.say(finished); time.Sleep(50 * time.Millisecond) }
	r := fresh(t, job)
	r.configure(t, true)
	i, err := r.Start(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	waited := make(chan error, 1)
	go func() { waited <- i.Wait(ctx) }()
	r.until(t, "the next VM waits", r.hasWaiting)
	stop()
	if err := <-waited; !errors.Is(err, context.Canceled) {
		t.Errorf("interrupted wait: %v", err)
	}
	r.Close()
	if r.net.count() != 1 {
		t.Fatalf("%d VMs after the service stopped, want only the job's", r.net.count())
	}
	// As after a crash: a waiting VM without a job, and one that another
	// command is checking the network with.
	next := newRig(t, r.o.Dir, r.net)
	if _, err := next.boot(t.Context(), "vm-idle", 1, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := next.bootFor(t.Context(), self(), "vm-check", 1, 1, script{public: publicNow}); err != nil {
		t.Fatal(err)
	}
	next = newRig(t, r.o.Dir, r.net)
	found, err := next.Recover(t.Context())
	if err != nil || len(found) != 1 || found[0].Name() != "m-1" {
		t.Fatalf("found %v, %v", found, err)
	}
	if r.net.guest("vm-idle") != nil || r.net.guest("vm-check") == nil {
		t.Error("the idle VM must go, and the check must go on")
	}
	go func() { waited <- found[0].Wait(t.Context()) }()
	time.Sleep(50 * time.Millisecond)
	close(end)
	if err := <-waited; err != nil {
		t.Error(err)
	}
	if err := next.DestroyAll(t.Context()); err != nil || r.net.count() != 0 {
		t.Errorf("after DestroyAll: %d VMs, %v", r.net.count(), err)
	}
}

// A crash can leave a VM without a job beside one with a job. If the first cannot be
// removed at once, the service must still know the second, and try again.
func TestAFailedCleanUpDoesNotLoseARunningJob(t *testing.T) {
	r := fresh(t, func(g *guest, _ request) { g.say(running); <-g.end })
	r.configure(t, false)
	if _, err := r.Start(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	idle := r.newID()
	if _, err := r.boot(t.Context(), idle, 1, 1); err != nil {
		t.Fatal(err)
	}
	r.Close()

	next := newRig(t, r.o.Dir, r.net)
	next.again = time.Millisecond
	var log strings.Builder // read only after Close
	next.o.Log = slog.New(slog.NewTextHandler(&log, nil))
	next.net.mu.Lock()
	next.net.stuck = 250
	next.net.mu.Unlock()
	found, err := next.Recover(t.Context())
	if err != nil || len(found) != 1 || found[0].Name() != spec.Name {
		t.Fatalf("found %v, %v", found, err)
	}
	next.until(t, "the idle VM is gone", func() bool { return next.net.guest(idle) == nil })
	next.until(t, "its record is gone", func() bool { all, err := next.records(); return err == nil && len(all) == 1 })
	if next.net.count() != 1 {
		t.Error("the job's VM was ended")
	}
	next.Close()
	if n := strings.Count(log.String(), idle); n != 4 { // at first, twice in between, and at the end
		t.Errorf("%d lines in the log:\n%s", n, log.String())
	}
}

var publicNow = netip.MustParseAddr("45.67.89.99")

// The check finds out the public address once, and that very one must be blocked.
// With two internet lines, a second lookup could give the other line's.
func TestTheCheckedAddressIsTheBlockedOne(t *testing.T) {
	leaks := ""
	var r rig
	r = fresh(t, func(g *guest, q request) { // it can reach what its network does not block
		g.say(running)
		var token string
		n := 0
		for line := range strings.Lines(q.Script) {
			f := strings.Fields(line)
			if v, ok := strings.CutPrefix(strings.TrimSpace(line), "token="); ok {
				token = v
			}
			if len(f) != 6 || f[0] != "try" || f[5] != "&" {
				continue
			}
			to := strings.Trim(f[3], "'")
			r.net.mu.Lock()
			blocked := to != publicNow.String() || to == r.net.public.String()
			r.net.mu.Unlock()
			result := "blocked"
			if f[2] == "web" || !blocked || to != "" && to == leaks {
				result = "reached"
			}
			g.say(fmt.Sprintf(`{"type":"log","data":"proof %s probe %s %s\n"}`, token, f[1], result))
			n++
		}
		g.say(fmt.Sprintf(`{"type":"log","data":"proof %s end %d\n"}`, token, n))
		g.say(finished)
		time.Sleep(20 * time.Millisecond)
	})
	one := func(s string) []netip.Addr { return []netip.Addr{netip.MustParseAddr(s)} }
	lookups := 0
	r.check = func(context.Context) (*proof.Check, error) {
		lookups++
		return proof.NewFor(proof.Targets{Host: one("192.0.2.1"), Public: publicNow, Routers: one("192.0.2.2"), Tailscale: one("100.100.100.100"),
			IPv6: one("2001:db8::1"), Internet: one("1.1.1.1"), Name: "github.com"})
	}
	prove := func() error {
		p, err := r.ProveBlocked(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return p.Check()
	}
	if err := prove(); err != nil || lookups != 1 {
		t.Errorf("%d lookups: %v", lookups, err)
	}
	// A real hole is found as ever.
	for _, leaks = range []string{publicNow.String(), "192.0.2.1", "192.0.2.2"} {
		if err := prove(); !errors.Is(err, runner.ErrExposed) || r.proven {
			t.Errorf("%s can be reached: %v", leaks, err)
		}
	}
	// Without an address there is no check, and no VM.
	starts := r.net.starts
	r.proven = true
	r.check = func(context.Context) (*proof.Check, error) { return nil, errors.New("no usable answer") }
	if _, err := r.ProveBlocked(t.Context()); err == nil || errors.Is(err, runner.ErrExposed) || r.net.starts != starts || !r.proven {
		t.Errorf("%v, and %d VMs", err, r.net.starts-starts)
	}
	// Other VMs leave the lookup to the network.
	if _, err := r.boot(t.Context(), r.newID(), 1, 1); err != nil || r.net.public.IsValid() {
		t.Error(err, r.net.public)
	}
}

// The clock of a waiting VM may stand still while a laptop sleeps, and GitHub
// refuses a runner whose clock is wrong.
func TestAWaitingVMIsReplacedAfterSleep(t *testing.T) {
	for name, c := range map[string]struct {
		awake, wall time.Duration
		stays       bool
	}{
		"used at once":       {time.Second, time.Second, true},
		"clock corrected":    {time.Minute, time.Minute + 2*time.Second, true},
		"slept":              {time.Minute, 10 * time.Minute, false},
		"clock set back":     {time.Minute, -time.Hour, false},
		"waited for an hour": {time.Hour, time.Hour, false},
	} {
		r := fresh(t, quick)
		r.configure(t, true)
		r.until(t, name+": a VM waits", r.hasWaiting)
		r.mu.Lock()
		first := r.waiting
		r.ages = func(since time.Time) (time.Duration, time.Duration) {
			if since.Equal(first.Created) {
				return c.awake, c.wall
			}
			return 0, 0
		}
		r.mu.Unlock()
		i, err := r.Start(t.Context(), spec)
		if err != nil {
			t.Fatal(err)
		}
		if got := i.(*vm).ID == first.ID; got != c.stays {
			t.Errorf("%s: the job got the VM that waited: %v", name, got)
		}
		_ = i.Destroy(t.Context())
	}
	created := time.Now()
	if awake, wall := ages(created); awake < 0 || (wall-awake).Abs() > time.Second {
		t.Errorf("%v and %v right after the start", awake, wall)
	}
}

func (n *fakeNet) Version() string { n.mu.Lock(); defer n.mu.Unlock(); return n.parts }

// Setup may replace the root helper for a security fix. Running jobs go on.
func TestAWaitingVMIsReplacedAfterSetup(t *testing.T) {
	r := fresh(t, func(g *guest, _ request) { g.say(running); <-g.end })
	r.configure(t, true)
	r.until(t, "a VM waits", r.hasWaiting)
	job, err := r.Start(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	r.until(t, "another VM waits", r.hasWaiting)
	r.mu.Lock()
	old := r.waiting
	r.mu.Unlock()
	r.net.mu.Lock()
	r.net.parts = "new"
	r.net.mu.Unlock()
	next := spec
	next.Name = "next"
	i, err := r.Start(t.Context(), next) // at once, before anything had time to notice
	if err != nil {
		t.Fatal(err)
	}
	if i.(*vm).ID == old.ID {
		t.Error("a job got a VM that was started with the old parts")
	}
	r.until(t, "a new VM waits", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.waiting != nil && r.waiting.version == "new"
	})
	soon, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if err := job.Wait(soon); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("the running job was ended: %v", err)
	}
}

// The production network is one for the whole machine. A second installation, or
// a test with folders of its own, must leave alone what it finds there.
func TestVMsOfAnotherInstallationAreLeftAlone(t *testing.T) {
	r := fresh(t, func(g *guest, _ request) { g.say(running); <-g.end })
	r.configure(t, false)
	if _, err := r.Start(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	// Ours without a record, as after a crash at the wrong moment.
	if _, err := r.net.Reserve(t.Context(), r.newID()); err != nil {
		t.Fatal(err)
	}
	other := newRig(t, t.TempDir(), r.net)
	if jobs, err := other.Jobs(); err != nil || len(jobs) != 0 {
		t.Error(jobs, err)
	}
	if found, err := other.Recover(t.Context()); err != nil || len(found) != 0 {
		t.Error(found, err)
	}
	if err := errors.Join(other.DestroyAll(t.Context()), other.Forget()); err != nil {
		t.Error(err)
	}
	if ids, _ := r.net.List(t.Context()); len(ids) != 2 || r.net.count() != 1 {
		t.Errorf("another installation ended VMs: %v are left", ids)
	}
	if err := r.DestroyAll(t.Context()); err != nil {
		t.Error(err)
	}
	if ids, _ := r.net.List(t.Context()); len(ids) != 0 {
		t.Errorf("left: %v", ids)
	}
}

func TestUninstallEndsRunningJobs(t *testing.T) {
	r := fresh(t, func(g *guest, _ request) { g.say(running); <-g.end })
	r.configure(t, true)
	if _, err := r.Start(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	r.Close()
	other := newRig(t, r.o.Dir, r.net) // the uninstall command
	if jobs, err := other.Jobs(); err != nil || len(jobs) != 1 || jobs[0] != "m-1" {
		t.Errorf("jobs %v, %v", jobs, err)
	}
	if err := errors.Join(other.DestroyAll(t.Context()), other.Forget()); err != nil {
		t.Fatal(err)
	}
	if left, _ := other.records(); len(left) != 0 || r.net.count() != 0 {
		t.Errorf("left: %v", left)
	}
}

// Strangers could else make a private repo's job go by writing a little less than it.
func TestFullDiskEndsAPublicJobFirst(t *testing.T) {
	for wrote, first := range map[int64]string{JobDiskMB + 1: "m-public", JobDiskMB - 1: "m-private"} {
		r := fresh(t, func(g *guest, _ request) { g.say(running); <-g.end })
		r.started.Do(func() {}) // no background work: this test calls the guard itself
		r.configure(t, false)
		all := map[string]*vm{}
		for name, mb := range map[string]int64{"m-private": JobDiskMB + 100, "m-public": wrote} {
			s := spec
			s.Name, s.Public = name, name == "m-public"
			i, err := r.Start(t.Context(), s)
			if err != nil {
				t.Fatal(err)
			}
			all[name] = i.(*vm)
			f, err := os.OpenFile(filepath.Join(all[name].Dir, "scratch.img"), os.O_WRONLY, 0)
			if err == nil {
				err = syscall.Fallocate(int(f.Fd()), 0, 0, mb<<20)
				f.Close()
			}
			if err != nil {
				t.Skip(err)
			}
		}
		r.o.KeepDiskMB = 1 << 40
		r.watchDisk()
		for name, v := range all {
			if v.ended() != (name == first) {
				t.Errorf("public job with %d MB: %s ended: %v", wrote, name, v.ended())
			}
		}
	}
}

func TestFullDiskEndsTheBiggestWriter(t *testing.T) {
	r := fresh(t, func(g *guest, _ request) { g.say(running); <-g.end })
	r.started.Do(func() {}) // no background work: this test calls the guard itself
	r.configure(t, false)
	var all []*vm
	for n := range 2 {
		s := spec
		s.Name = fmt.Sprint("m-", n)
		i, err := r.Start(t.Context(), s)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, i.(*vm))
	}
	f, _ := os.OpenFile(filepath.Join(all[1].Dir, "scratch.img"), os.O_WRONLY, 0)
	_, _ = f.Write(make([]byte, 1<<20))
	f.Close()
	all[1].finished = true // a job can forge this and go on writing
	r.o.KeepDiskMB = 1 << 40
	r.watchDisk()
	if err := all[1].Wait(t.Context()); err == nil || !strings.Contains(err.Error(), "disk") {
		t.Errorf("the writer: %v", err)
	}
	if all[0].ended() {
		t.Error("the other job was ended, too")
	}
}

func TestGuestCannotFloodTheService(t *testing.T) {
	r := fresh(t, func(g *guest, _ request) {
		g.say(running)
		for range 200 {
			g.say(`{"type":"log","data":"` + strings.Repeat("x", 60<<10) + `"}`)
		}
	})
	r.configure(t, false)
	i, err := r.Start(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	g := r.net.guest(i.(*vm).ID)
	defer g.kill()
	if err := i.(*vm).listen(t.Context()); err != nil {
		t.Error(err)
	}
}

func TestMachine(t *testing.T) {
	raw, _ := json.Marshal(machine(image.Image{Manifest: image.Manifest{BootArgs: "quiet"}}, network.Link{
		Device: "fc0", Guest: netip.MustParsePrefix("10.0.0.2/30"), Gateway: netip.MustParseAddr("10.0.0.1"),
		DNS: []netip.Addr{netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("8.8.8.8")},
	}, 2, 1024, asyncEngine))
	for _, want := range []string{
		`"boot_args":"quiet ip=10.0.0.2::10.0.0.1:255.255.255.252::eth0:off:1.1.1.1:8.8.8.8"`,
		`{"drive_id":"rootfs","io_engine":"Async","is_read_only":true,"is_root_device":true,"path_on_host":"rootfs.img"}`, `"uds_path":"v.sock"`,
		`{"drive_id":"scratch","io_engine":"Async","is_read_only":false,"is_root_device":false,"path_on_host":"scratch.img"}`, `"mem_size_mib":1024`,
	} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("no %s in %s", want, raw)
		}
	}
}

// What the root part knows about a VM's end is said instead of a bare failure.
func TestKilledForMemory(t *testing.T) {
	const why = "the VM was killed because it reached its memory limit"
	var r rig
	r = fresh(t, func(g *guest, q request) {
		g.say(running)
		_ = os.WriteFile(filepath.Join(r.net.dir, g.id, "ended"), []byte(why), 0o600)
	})
	if _, err := r.runScriptWith(t.Context(), script{text: "x", cpus: 1, memoryMB: 1, public: publicNow}); err == nil || err.Error() != why {
		t.Error("a check:", err)
	}
	if err := r.Configure(runner.Setup{Limit: 1, CPUs: 1, MemoryMB: 1, Targets: []string{"o/r"}}); err != nil {
		t.Fatal(err)
	}
	i, err := r.Start(t.Context(), runner.Spec{Name: "m-1", Target: "o/r", JITConfig: secret.New("x")})
	if err != nil {
		t.Fatal(err)
	}
	if err := i.Wait(t.Context()); err == nil || err.Error() != why {
		t.Error("a job:", err)
	}
}

// Why a job ended is kept and shown, so it must not repeat what a job can say.
func TestWhatIsKeptOfAnEndIsNotFromTheJob(t *testing.T) {
	r := fresh(t, func(g *guest, _ request) {
		g.say(running)
		g.say(`{"type":"error","message":"a password"}`)
	})
	r.configure(t, false)
	i, err := r.Start(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	var end *runner.Ended
	if err := i.Wait(t.Context()); !errors.As(err, &end) || !strings.Contains(err.Error(), "a password") || strings.Contains(end.Why, "a password") {
		t.Errorf("%v, kept: %+v", err, end)
	}
}

// `test` runs a job of ours beside the service, which may start at any moment. It must
// not take that VM for a leftover, however long it runs, unless the command is gone.
func TestAServiceThatStartsLeavesATestJobAlone(t *testing.T) {
	for _, exposed := range []bool{false, true} {
		enter, leave := make(chan struct{}), make(chan struct{})
		test := fresh(t, func(g *guest, _ request) {
			g.say(running)
			close(enter)
			select {
			case <-leave:
				g.say(finished)
				time.Sleep(20 * time.Millisecond)
			case <-g.end:
			}
		})
		done := make(chan error, 1)
		go func() {
			_, err := test.runScriptWith(t.Context(), script{text: "x", cpus: 1, memoryMB: 1})
			done <- err
		}()
		<-enter
		service := newRig(t, test.o.Dir, test.net)
		if found, err := service.Recover(t.Context()); err != nil || len(found) != 0 || test.net.count() != 1 {
			t.Errorf("%v, %d VMs, %v", found, test.net.count(), err)
		}
		if exposed { // a broken network block still ends everything
			if err := service.DestroyAll(t.Context()); err != nil || test.net.count() != 0 {
				t.Errorf("%d VMs left, %v", test.net.count(), err)
			}
		} else {
			close(leave)
		}
		if err := <-done; (err != nil) != exposed {
			t.Errorf("exposed %v: %v", exposed, err)
		}
		if test.net.count() != 0 {
			t.Error("the test left its VM")
		}
	}
}

func TestVMsOfAnEndedCommandAreRemoved(t *testing.T) {
	r := fresh(t, func(*guest, request) {})
	gone := exec.Command("sleep", "60")
	if err := gone.Start(); err != nil {
		t.Fatal(err)
	}
	started, ok := startOf(gone.Process.Pid)
	if !ok {
		t.Fatal("a live process is not seen")
	}
	owner := &process{gone.Process.Pid, started}
	if !owner.alive() {
		t.Error("a live owner counts as dead")
	}
	_ = gone.Process.Kill()
	r.until(t, "it is a zombie or gone", func() bool { return !owner.alive() })
	_ = gone.Wait()
	for id, owner := range map[string]*process{"vm-ended": owner, "vm-reused": {os.Getpid(), "1"}} {
		if _, err := r.bootFor(t.Context(), owner, id, 1, 1, script{}); err != nil {
			t.Fatal(err)
		}
	}
	next := newRig(t, r.o.Dir, r.net)
	if found, err := next.Recover(t.Context()); err != nil || len(found) != 0 || r.net.count() != 0 {
		t.Errorf("%v, %d VMs left, %v", found, r.net.count(), err)
	}
}

// The network knows a place before the VM in it runs, and a command that starts one
// just then must have written down that it is its own.
func TestAPlaceNeverComesBeforeItsRecord(t *testing.T) {
	r := fresh(t, quick)
	r.net.reserved = func(id string) {
		all, err := r.records()
		if err != nil || len(all) != 1 || all[0].Owner == nil || !all[0].Owner.alive() {
			t.Errorf("%s: %+v %v", id, all, err)
		}
	}
	if _, err := r.runScriptWith(t.Context(), script{text: "x", cpus: 1, memoryMB: 1}); err != nil {
		t.Error(err)
	}
	if all, err := r.records(); err != nil || len(all) != 0 {
		t.Errorf("left: %v %v", all, err)
	}
}

// After a power cut, the clock can be behind the times in the records, and some
// records can be damaged. None of their VMs exists any more.
func TestChecksFromBeforeARestartOfTheMachineAreRemoved(t *testing.T) {
	r := fresh(t, func(*guest, request) {})
	for id, raw := range map[string]string{
		"vm-check":   fmt.Sprintf(`{"id":"vm-check","owner":{"pid":%d,"started":%q},"boot":"another","created":"2099-01-01T00:00:00Z"}`, os.Getpid(), self().Started),
		"vm-damaged": ``,
	} {
		if err := config.WriteFile(r.recordFile(id), []byte(raw)); err != nil {
			t.Fatal(err)
		}
	}
	if found, err := r.Recover(t.Context()); err != nil || len(found) != 0 {
		t.Errorf("%v %v", found, err)
	}
	if left, _ := r.records(); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
}

// VMs may be on another drive than what the service remembers. The room there
// counts, not that on the system's disk.
func TestRoomIsMeasuredWhereVMsWrite(t *testing.T) {
	r := fresh(t, quick)
	r.o.Disk = "/proc" // a file system without any room
	r.configure(t, false)
	if _, err := r.Start(t.Context(), spec); err == nil || !strings.Contains(err.Error(), "not enough disk space") {
		t.Error(err)
	}
}
