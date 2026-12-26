package tart

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/network"
	"github.com/RamonEspinosa/homerun/internal/network/proof"
	"github.com/RamonEspinosa/homerun/internal/runner"
	"github.com/RamonEspinosa/homerun/internal/secret"
)

type rig struct {
	*testing.T
	b    *Backend
	opts Options
	home string // TART_HOME
}

func addr(s string) netip.Addr { return netip.MustParseAddr(s) }

var public = addr("203.0.113.7") // reserved for documentation

// routes is what netstat prints on a Mac in a network with public addresses, with a
// VPN to another one. 45.0.0.0/8 and 46.0.0.0/8 stand for such addresses.
const routes = `Routing tables

Internet:
Destination        Gateway            Flags               Netif Expire
default            45.99.0.1          UGScg                 en0
45.99              link#6             UCS                   en0      !
45.99.0.1          2:0:0:0:0:1        UHLWIir               en0   1182
46.1.4/22          10.8.0.1           UGSc                utun4
127                127.0.0.1          UCS                   lo0
192.168.64         link#22            UC              bridge100      !
`

func newRig(t *testing.T) *rig {
	t.Helper()
	bin := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"tart", "softnet"} {
		if err := os.Symlink(self, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	o := Options{
		Dir: filepath.Join(t.TempDir(), "mac"), Log: slog.New(slog.DiscardHandler),
		Tools: func(context.Context) (Tools, error) {
			return Tools{filepath.Join(bin, "tart"), filepath.Join(bin, "softnet")}, nil
		},
		Rights: func(string) error { return nil },
		Room:   func(string, string, int, int) (int, error) { return 0, nil },
		Public: func(context.Context) (netip.Addr, error) { return public, nil },
		Routes: func(context.Context) (string, error) { return routes, nil },
		Check: func(context.Context) (*proof.Check, error) {
			return proof.NewFor(proof.Targets{Host: []netip.Addr{addr("192.0.2.1")}, Public: public, Routers: []netip.Addr{addr("192.0.2.2")},
				Tailscale: []netip.Addr{addr("100.100.100.100")}, IPv6: []netip.Addr{addr("2001:db8::1")},
				Internet: []netip.Addr{addr("198.51.100.1")}, Name: "example.com"})
		},
		Times: Times{Boot: 10 * time.Second, Check: 20 * time.Second, Grace: 50 * time.Millisecond, Stop: time.Second, Poll: 5 * time.Millisecond, Public: time.Hour, Sweep: 10 * time.Millisecond},
	}
	r := &rig{t, New(o), o, filepath.Join(o.Dir, "tart")}
	t.Cleanup(func() { _ = r.b.DestroyAll(context.Background()) })
	releases(t)
	return r
}

// releases stands in for GitHub's list of runner versions, in its format.
func releases(t *testing.T) {
	asset := func(name string) string {
		return fmt.Sprintf(`{"name":%q,"browser_download_url":"https://github.com/actions/runner/releases/download/v2.339.1/%s","digest":"sha256:%s"}`, name, name, strings.Repeat("0f", 32))
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"tag_name":"v2.339.1","assets":[%s,%s]}`, asset("actions-runner-linux-arm64-2.339.1.tar.gz"), asset("actions-runner-osx-arm64-2.339.1.tar.gz"))
	}))
	old := releaseAPI
	releaseAPI = s.URL
	t.Cleanup(func() { s.Close(); releaseAPI = old })
}

func (r *rig) must(err error) {
	r.Helper()
	if err != nil {
		r.Fatal(err)
	}
}

func (r *rig) flag(name, content string, mode os.FileMode) {
	r.must(os.WriteFile(filepath.Join(r.home, name), []byte(content), mode))
}

func (r *rig) prepare(kinds ...Kind) {
	r.Helper()
	for _, k := range kinds {
		r.must(r.b.Prepare(context.Background(), k, "ghcr.io/example/"+strings.ToLower(string(k))+":latest", os.Stderr))
	}
}

var setup = runner.Setup{Limit: 4, CPUs: 2, MemoryMB: 3072, Targets: []string{"o/r"}, Pools: map[string]runner.Size{config.PoolMacOS: {CPUs: 4, MemoryMB: 8192}}}

// ready prepares both images, opens the gate and applies settings.
func (r *rig) ready() {
	r.Helper()
	r.prepare(Linux, MacOS)
	r.must(runner.Gate(context.Background(), r.b))
	r.must(r.b.Configure(setup))
}

func (r *rig) start(name, pool string) runner.Instance {
	r.Helper()
	i, err := r.b.Start(context.Background(), runner.Spec{Name: name, Target: "o/r", Pool: pool, JITConfig: secret.New("SECRET-" + name)})
	r.must(err)
	return i
}

func (r *rig) vms() (names []string) {
	all, _ := filepath.Glob(filepath.Join(r.home, "vms", "*"))
	for _, d := range all {
		names = append(names, filepath.Base(d))
	}
	return names
}

func (r *rig) clean() {
	r.Helper()
	if got := r.vms(); !slices.Equal(got, []string{"image-linux", "image-macos"}) {
		r.Errorf("VMs left: %v", got)
	}
	if left, _ := os.ReadDir(r.b.runs()); len(left) > 0 {
		r.Errorf("notes left: %v", left)
	}
}

func (r *rig) calls() string {
	raw, err := os.ReadFile(filepath.Join(r.home, "calls"))
	r.must(err)
	return string(raw)
}

func wait(t *testing.T, i runner.Instance) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err := i.Wait(ctx)
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("the VM did not end")
	}
	return err
}

func TestAJobRunsInItsOwnVM(t *testing.T) {
	for _, c := range []struct{ pool, size string }{{"", "--cpu 2 --memory 3072"}, {config.PoolMacOS, "--cpu 4 --memory 8192"}} {
		t.Run("pool "+c.pool, func(t *testing.T) {
			r := newRig(t)
			out := filepath.Join(t.TempDir(), "out")
			r.ready()
			r.flag("run.sh", "#!/bin/sh\necho \"$ACTIONS_RUNNER_INPUT_JITCONFIG\" > '"+out+"'\n", 0o700)
			i := r.start("runner-1", c.pool)
			if i.Name() != "runner-1" {
				t.Error(i.Name())
			}
			if err := wait(t, i); err != nil { // the guest shuts itself down
				t.Error(err)
			}
			r.must(i.Destroy(context.Background()))
			r.must(i.Destroy(context.Background())) // twice is fine
			r.clean()
			if got, _ := os.ReadFile(out); string(got) != "SECRET-runner-1\n" {
				t.Errorf("the runner got %q", got)
			}
			if !strings.Contains(r.calls(), c.size) {
				t.Errorf("no VM of size %s:\n%s", c.size, r.calls())
			}
		})
	}
}

// The settings can change between the moment when room was set aside and the start.
func TestAJobGetsTheSizeItWasCountedWith(t *testing.T) {
	for pool, size := range map[string]runner.Size{"": {CPUs: 1, MemoryMB: 2048}, config.PoolMacOS: {CPUs: 3, MemoryMB: 6144}} {
		t.Run("pool_"+pool, func(t *testing.T) {
			r := newRig(t)
			r.ready()
			i, err := r.b.Start(context.Background(), runner.Spec{Name: "a", Target: "o/r", Pool: pool, Size: size, JITConfig: secret.New("a")})
			if err != nil {
				t.Fatal(err)
			}
			defer i.Destroy(context.Background())
			if want := fmt.Sprintf("--cpu %d --memory %d", size.CPUs, size.MemoryMB); !strings.Contains(r.calls(), want) {
				t.Errorf("no VM with %s:\n%s", want, r.calls())
			}
		})
	}
}

// Other users of the Mac can list arguments, and files outlive a job.
func TestTheRunnerConfigurationIsNowhereElse(t *testing.T) {
	r := newRig(t)
	r.ready()
	r.flag("run.sh", "#!/bin/sh\nsleep 0.3\n", 0o700)
	i := r.start("runner-1", "")
	if strings.Contains(r.calls(), "SECRET") {
		t.Error("it is in the arguments of tart")
	}
	r.must(filepath.WalkDir(r.b.o.Dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if raw, _ := os.ReadFile(path); strings.Contains(string(raw), "SECRET") {
				t.Errorf("it is in %s", path)
			}
		}
		return nil
	}))
	if info, err := os.Stat(r.b.o.Dir); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("other users can enter the folder: %v, %v", info.Mode(), err)
	}
	r.must(i.Destroy(context.Background()))
	r.clean()
}

func TestEveryVMHasTheSameNetworkBlock(t *testing.T) {
	r := newRig(t)
	r.ready()
	r.must(r.b.TestJob(context.Background(), 2, 3072))
	r.must(r.start("a", "").Destroy(context.Background()))
	r.must(r.start("b", config.PoolMacOS).Destroy(context.Background()))
	n, first := 0, ""
	for line := range strings.Lines(r.calls()) {
		f := strings.Fields(line)
		if f[0] != "run" {
			continue
		}
		n++
		args := strings.Join(f[2:], " ")
		if first == "" {
			first = args
		}
		if args != first {
			t.Errorf("one VM has %s\nanother %s", first, args)
		}
	}
	if n != 7 { // two images, the check, two test jobs, two jobs
		t.Errorf("%d VMs ran", n)
	}
	for _, want := range append([]netip.Prefix{netip.PrefixFrom(public, 32)}, network.Forbidden...) {
		if !strings.Contains(first+",", "="+want.String()+",") && !strings.Contains(first+",", ","+want.String()+",") {
			t.Errorf("%s is not blocked: %s", want, first)
		}
	}
	for _, want := range []string{"--net-softnet ", "=@host,", "--no-clipboard"} {
		if !strings.Contains(first, want) {
			t.Errorf("%s is missing: %s", want, first)
		}
	}
	for _, never := range []string{"allow", "expose", "--dir", "bridged", "--net-host"} {
		if strings.Contains(first, never) {
			t.Errorf("%s opens the VM: %s", never, first)
		}
	}
}

func TestNoJobWithoutAPassedCheck(t *testing.T) {
	r := newRig(t)
	r.prepare(Linux, MacOS)
	r.must(r.b.Configure(setup))
	spec := runner.Spec{Name: "x", Target: "o/r", JITConfig: secret.New("x")}
	if _, err := r.b.Start(context.Background(), spec); err == nil {
		t.Fatal("a job started before the check")
	}
	r.must(runner.Gate(context.Background(), r.b))
	r.flag("open", "", 0o600) // from now on, everything can be reached
	if err := runner.Gate(context.Background(), r.b); !errors.Is(err, runner.ErrExposed) {
		t.Fatalf("the gate says %v", err)
	}
	if _, err := r.b.Start(context.Background(), spec); err == nil {
		t.Fatal("a job started although the check failed")
	}
	r.clean()
}

func TestTheGateSaysWhyItIsClosed(t *testing.T) {
	for want, spoil := range map[string]func(*rig){
		"does not have the rights": func(r *rig) { r.b.o.Rights = SoftnetReady }, // this test program is not root's
		"Tart is not installed": func(r *rig) {
			r.b.o.Tools = func(ctx context.Context) (Tools, error) { return findTools(ctx, []string{r.TempDir()}) }
		},
		"no VM image": func(r *rig) { r.must(os.Remove(r.b.imageFile(Linux))) },
		"public address: offline": func(r *rig) {
			r.b.publicAt = time.Time{}
			r.b.o.Public = func(context.Context) (netip.Addr, error) { return netip.Addr{}, errors.New("offline") }
		},
		"login keychain": func(r *rig) { r.flag("key-locked", "", 0o600) },
		"did not answer": func(r *rig) { r.flag("no-agent", "", 0o600); r.b.o.Times.Boot = 200 * time.Millisecond },
	} {
		t.Run(want, func(t *testing.T) {
			r := newRig(t)
			r.prepare(Linux)
			spoil(r)
			err := runner.Gate(context.Background(), r.b)
			if !errors.Is(err, runner.ErrGateClosed) || !strings.Contains(err.Error(), want) {
				t.Errorf("got %v", err)
			}
			if got := r.vms(); len(got) != 1 {
				t.Errorf("VMs left: %v", got)
			}
		})
	}
}

func TestAtMostTwoMacOSVMs(t *testing.T) {
	r := newRig(t)
	r.ready()
	r.flag("run.sh", "#!/bin/sh\nsleep 5\n", 0o700)
	r.start("a", config.PoolMacOS)
	r.start("b", config.PoolMacOS)
	_, err := r.b.Start(context.Background(), runner.Spec{Name: "c", Target: "o/r", Pool: config.PoolMacOS, JITConfig: secret.New("c")})
	if err == nil || !strings.Contains(err.Error(), "Apple") {
		t.Fatalf("a third one: %v", err)
	}
	r.start("d", "") // Linux VMs do not count
	r.must(r.b.DestroyAll(context.Background()))
	r.clean()
}

// Apple's rule for VMs that run at once: none shares its identity with another.
func TestNoTwoMacOSVMsHaveTheSameIdentity(t *testing.T) {
	r := newRig(t)
	r.ready()
	r.flag("run.sh", "#!/bin/sh\nsleep 5\n", 0o700)
	r.start("a", config.PoolMacOS)
	r.start("b", config.PoolMacOS)
	seen := map[string]bool{"": true, "as downloaded": true}
	n := 0
	for _, name := range r.vms() {
		var got fakeVM
		raw, err := os.ReadFile(filepath.Join(r.home, "vms", name, "config.json"))
		r.must(err)
		r.must(json.Unmarshal(raw, &got))
		if got.OS != "darwin" {
			continue
		}
		n++
		if seen[got.Serial] {
			t.Errorf("%s has the identity %q of another", name, got.Serial)
		}
		seen[got.Serial] = true
	}
	if n != 3 { // the image and two jobs
		t.Errorf("%d macOS VMs", n)
	}
}

// A test and a new image wait for jobs to end, and the wait costs them no time.
func TestTestsAndImagesWaitForAPlace(t *testing.T) {
	r := newRig(t)
	var notices atomic.Int32
	r.opts.Notice = func(s string) {
		if !strings.Contains(s, "Apple") || !strings.Contains(s, "Waiting") {
			t.Errorf("the notice says %q", s)
		}
		notices.Add(1)
	}
	r.b = New(r.opts)
	r.ready()
	r.flag("run.sh", "#!/bin/sh\nsleep 30\n", 0o700)
	const limit = time.Minute
	for name, work := range map[string]func() error{
		"test": func() error { return r.b.TestJob(context.Background(), 2, 3072) },
		"image": func() error {
			return r.b.Prepare(context.Background(), MacOS, "ghcr.io/example/macos:latest", io.Discard)
		},
		"until": func() error {
			v, err := r.b.place(context.Background(), record{Name: "check-late", Kind: MacOS}, limit)
			if err != nil {
				return err
			}
			if left := time.Until(v.rec.Until); left < limit+spare-100*time.Millisecond {
				t.Errorf("the wait used up its time: %s are left", left)
			}
			return v.Destroy(context.Background())
		},
	} {
		notices.Store(0)
		a, b := r.start("a-"+name, config.PoolMacOS), r.start("b-"+name, config.PoolMacOS)
		done := make(chan error, 1)
		go func() { done <- work() }()
		for end := time.Now().Add(20 * time.Second); notices.Load() == 0; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s: no word about the wait", name)
			}
		}
		time.Sleep(300 * time.Millisecond)
		select {
		case err := <-done:
			t.Fatalf("%s did not wait: %v", name, err)
		default:
		}
		r.must(a.Destroy(context.Background()))
		if err := <-done; err != nil {
			t.Errorf("%s: %v", name, err)
		}
		r.must(b.Destroy(context.Background()))
		if n := notices.Load(); n != 1 {
			t.Errorf("%s: %d notices", name, n)
		}
	}
	r.clean()
}

// The service and a test are two processes, and may ask at the same moment.
func TestPlacesAreCountedByOneAtATime(t *testing.T) {
	r := newRig(t)
	var got atomic.Int32
	var wg sync.WaitGroup
	for range 40 {
		b := New(r.opts)
		wg.Go(func() {
			if _, err := b.note(record{Name: newName("check"), Kind: MacOS}); err == nil {
				got.Add(1)
			} else if !errors.Is(err, errNoPlace) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := got.Load(); n != config.MacOSLimit {
		t.Errorf("%d got a place", n)
	}
}

func TestOnlyVMsWithoutAJobHoldPlaces(t *testing.T) {
	r := newRig(t)
	r.ready()
	r.flag("run.sh", "#!/bin/sh\nsleep 30\n", 0o700)
	r.start("a", config.PoolMacOS)
	if n := r.b.Held(config.PoolMacOS); n != 0 {
		t.Errorf("a job holds %d places", n)
	}
	for _, k := range Kinds {
		_, err := r.b.place(context.Background(), record{Name: newName("check"), Kind: k}, time.Minute)
		r.must(err)
	}
	if n := New(r.opts).Held(config.PoolMacOS); n != 1 {
		t.Errorf("a macOS test and a Linux one hold %d places", n)
	}
}

func TestAWaitForAPlaceCanBeEnded(t *testing.T) {
	r := newRig(t)
	r.ready()
	r.flag("run.sh", "#!/bin/sh\nsleep 5\n", 0o700)
	r.start("a", config.PoolMacOS)
	r.start("b", config.PoolMacOS)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := r.b.place(ctx, record{Name: "check-x", Kind: MacOS}, time.Minute); !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, errNoPlace) {
		t.Errorf("got %v", err)
	}
}

// gone waits until a sweep has removed a VM and its note.
func (r *rig) gone(name string) {
	r.Helper()
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		_, err := os.Stat(filepath.Join(r.b.runs(), name+".json"))
		if errors.Is(err, fs.ErrNotExist) && !r.b.exists(name) {
			return
		}
		if time.Now().After(end) {
			r.Fatalf("%s is still there", name)
		}
	}
}

// The service was killed during a check. The next one must not end a test that
// still runs, and must not wait for another restart either.
func TestTheServiceRemovesVMsWhoseTimeIsOver(t *testing.T) {
	r := newRig(t)
	r.ready()
	r.flag("run.sh", "#!/bin/sh\nsleep 30\n", 0o700)
	job := r.start("job", "").(*vm)
	soon := record{Name: "check-soon", Kind: MacOS, Until: time.Now().Add(1500 * time.Millisecond)}
	_, err := r.b.boot(context.Background(), soon, 2, 4096)
	r.must(err)
	live, err := r.b.boot(context.Background(), record{Name: "check-live", Kind: Linux, Until: time.Now().Add(time.Minute)}, 2, 2048)
	r.must(err)

	next := New(r.opts)
	defer next.Close()
	_, err = next.Recover(context.Background())
	r.must(err)
	r.gone("check-soon")
	if time.Now().Before(soon.Until) {
		t.Error("it was removed while it may have been in use")
	}
	if !live.alive() || !job.alive() {
		t.Error("a VM in use was ended")
	}
	r.must(next.DestroyAll(context.Background()))
	r.clean()
}

func TestAVMThatCouldNotBeRemovedIsTriedAgain(t *testing.T) {
	r := newRig(t)
	r.ready()
	_, err := r.b.Recover(context.Background())
	r.must(err)
	defer r.b.Close()
	r.flag("delete-fails", "", 0o600)
	// Its job never arrives, so nobody would look after it.
	if _, err := r.b.Start(context.Background(), runner.Spec{Name: "x", Target: "o/r", Pool: config.PoolMacOS}); err == nil {
		t.Fatal("a job without a configuration started")
	}
	left := r.b.records()
	if len(left) != 1 || left[0].Given {
		t.Fatalf("notes: %+v", left)
	}
	r.must(os.Remove(filepath.Join(r.home, "delete-fails")))
	r.gone(left[0].Name)
	r.clean()
}

// A sweep must never end a test that still has time.
func TestAVMsNoteOutlivesItsUse(t *testing.T) {
	r := newRig(t)
	r.prepare(Linux)
	r.b.o.Times = defaultTimes
	for _, limit := range []time.Duration{defaultTimes.Check, defaultTimes.Boot + 10*time.Minute, time.Hour} {
		v, err := r.b.place(context.Background(), record{Name: newName("check"), Kind: Linux}, limit)
		r.must(err)
		if time.Until(v.rec.Until) <= limit+cleanUp {
			t.Errorf("with %s to run, its time is over at %s", limit, v.rec.Until)
		}
		r.must(v.Destroy(context.Background()))
	}
}

func TestJobsSurviveARestartOfTheService(t *testing.T) {
	r := newRig(t)
	r.ready()
	r.flag("run.sh", "#!/bin/sh\nsleep 1\n", 0o700)
	r.start("goes-on", "")
	// One that was starting when the service was killed, and one of a test that
	// runs in another process now.
	r.must(r.b.private())
	idle, err := r.b.boot(context.Background(), record{Name: "job-idle", Kind: Linux, Runner: "idle"}, 2, 2048)
	r.must(err)
	_, err = r.b.boot(context.Background(), record{Name: "check-now", Kind: Linux, Until: time.Now().Add(time.Minute)}, 2, 2048)
	r.must(err)

	next := New(r.opts)
	if got := next.Jobs(); !slices.Equal(got, []string{"goes-on"}) {
		t.Errorf("jobs: %v", got)
	}
	left, err := next.Recover(context.Background())
	r.must(err)
	if len(left) != 1 || left[0].Name() != "goes-on" {
		t.Fatalf("recovered %v", left)
	}
	if idle.alive() || next.exists("job-idle") {
		t.Error("a VM without a job is still there")
	}
	if !next.exists("check-now") {
		t.Error("the VM of a running test is gone")
	}
	r.must(wait(t, left[0]))
	r.must(left[0].Destroy(context.Background()))
	r.must(next.DestroyAll(context.Background()))
	r.clean()
}

// After a power cut the notes are there, and no process is.
func TestAfterARebootNothingIsLeft(t *testing.T) {
	r := newRig(t)
	r.ready()
	r.flag("run.sh", "#!/bin/sh\nsleep 30\n", 0o700)
	v := r.start("lost", "").(*vm)
	raw, err := os.ReadFile(filepath.Join(r.home, "vms", v.rec.Name, "pid"))
	r.must(err)
	r.must(exec.Command("kill", "-9", string(raw)).Run())
	next := New(r.opts)
	left, err := next.Recover(context.Background())
	r.must(err)
	if len(left) != 1 {
		t.Fatalf("recovered %v", left)
	}
	r.must(wait(t, left[0]))
	r.must(left[0].Destroy(context.Background()))
	r.clean()
}

func TestAVMThatGoesOnAfterItsJobIsStopped(t *testing.T) {
	r := newRig(t)
	r.ready()
	r.flag("run.sh", "#!/bin/sh\nsleep 30\n", 0o700)
	r.flag("hangs", "", 0o600) // not even SIGINT ends it
	i := r.start("hung", "")
	r.b.JobEnded("hung", runner.Job{Result: "succeeded"})
	r.b.JobEnded("hung", runner.Job{Result: "succeeded"})
	_ = wait(t, i)
	r.must(i.Destroy(context.Background()))
	r.clean()
}

func TestAFailedHandoverLeavesNothing(t *testing.T) {
	r := newRig(t)
	r.ready()
	if _, err := r.b.Start(context.Background(), runner.Spec{Name: "x", Target: "o/r"}); err == nil || !strings.Contains(err.Error(), "no runner configuration arrived") {
		t.Errorf("got %v", err)
	}
	r.clean()
}

func TestAnImageIsReplacedOnlyByAGoodOne(t *testing.T) {
	r := newRig(t)
	r.prepare(Linux)
	first, err := r.b.Image(Linux)
	r.must(err)
	if first.Runner != "2.339.1" || !strings.Contains(first.Exact, "@sha256:") {
		t.Errorf("%+v", first)
	}
	raw, _ := os.ReadFile(filepath.Join(r.home, "vms", "image-linux", "prepared"))
	if want := "https://github.com/actions/runner/releases/download/v2.339.1/actions-runner-linux-arm64-2.339.1.tar.gz\n" + strings.Repeat("0f", 32); string(raw) != want {
		t.Errorf("the script got %q", raw)
	}
	r.flag("prepare-fails", "", 0o600)
	err = r.b.Prepare(context.Background(), Linux, "ghcr.io/example/other:latest", os.Stderr)
	if err == nil || !strings.Contains(err.Error(), "Unable to locate package") {
		t.Errorf("got %v", err)
	}
	if now, err := r.b.Image(Linux); err != nil || !now.Created.Equal(first.Created) {
		t.Errorf("the earlier image is gone: %+v, %v", now, err)
	}
	r.must(os.Remove(filepath.Join(r.home, "prepare-fails")))
	r.prepare(Linux)
	if got := r.vms(); !slices.Equal(got, []string{"image-linux"}) {
		t.Errorf("VMs: %v", got)
	}
	if err := r.b.Prepare(context.Background(), Linux, "ghcr.io/example/missing:latest", os.Stderr); err == nil {
		t.Error("a missing image was no error")
	}
}

// Ctrl+C while the new image takes the earlier one's place.
func TestAnInterruptionLeavesAnImage(t *testing.T) {
	r := newRig(t)
	r.prepare(Linux)
	r.flag("slow-rename", "", 0o600)
	before := strings.Count(r.calls(), "\nrename ")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- r.b.Prepare(ctx, Linux, "ghcr.io/example/linux:latest", io.Discard) }()
	for end := time.Now().Add(20 * time.Second); strings.Count(r.calls(), "\nrename ") == before; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("no image was replaced")
		}
	}
	time.Sleep(50 * time.Millisecond) // the earlier image has its other name by now
	cancel()
	err := <-done
	if _, gone := r.b.Image(Linux); gone != nil {
		t.Errorf("after %v: %v", err, gone)
	}
}

// After a move to another network, a check with the old public address could
// reach the new one, and end all jobs for a hole that is none.
func TestEachCheckBlocksThePublicAddressOfNow(t *testing.T) {
	r := newRig(t)
	r.prepare(Linux)
	r.must(runner.Gate(context.Background(), r.b))
	r.b.o.Public = func(context.Context) (netip.Addr, error) { return addr("203.0.113.99"), nil }
	r.must(runner.Gate(context.Background(), r.b))
	last := ""
	for line := range strings.Lines(r.calls()) {
		if strings.HasPrefix(line, "run ") {
			last = line
		}
	}
	if !strings.Contains(last, "203.0.113.99/32") {
		t.Errorf("the check ran with %s", last)
	}
}

func TestNetworksWithPublicAddressesAreBlocked(t *testing.T) {
	r := newRig(t)
	r.prepare(Linux)
	r.must(runner.Gate(context.Background(), r.b))
	runs := func() (out []string) {
		for line := range strings.Lines(r.calls()) {
			if strings.HasPrefix(line, "run ") {
				out = append(out, line)
			}
		}
		return out
	}
	all := runs()
	if len(all) == 0 {
		t.Fatal("no VM started")
	}
	for _, line := range all {
		_, list, _ := strings.Cut(line, "--net-softnet-block=")
		blocked := strings.Split(strings.Fields(list)[0], ",")
		for _, want := range []string{"@host", "192.168.0.0/16", "45.99.0.0/16", "46.1.4.0/22"} {
			if !slices.Contains(blocked, want) {
				t.Errorf("%s is not blocked: %v", want, blocked)
			}
		}
		for _, no := range []string{"0.0.0.0/0", "192.168.64.0/24"} { // the internet; blocked already
			if slices.Contains(blocked, no) {
				t.Errorf("%s is in the list: %v", no, blocked)
			}
		}
	}
	for what, f := range map[string]func(context.Context) (string, error){
		"no netstat":   func(context.Context) (string, error) { return "", errors.New("it is missing") },
		"other format": func(context.Context) (string, error) { return routes + "?? link#1 UCS en0\n", nil },
	} {
		r.b.o.Routes = f
		if err := r.b.TestJob(context.Background(), 2, 2048); err == nil || !strings.Contains(err.Error(), "networks of this Mac") {
			t.Errorf("%s: %v", what, err)
		}
	}
	if now := runs(); len(now) != len(all) {
		t.Error("a VM started without the list of networks")
	}
	r.must(r.b.DestroyAll(context.Background()))
}

func TestNetworkArgs(t *testing.T) {
	net := netip.MustParsePrefix
	got := networkArgs([]netip.Addr{addr("10.0.0.5"), addr("45.99.0.7"), addr("2001:db8::1"), public},
		[]netip.Prefix{net("45.99.0.0/16"), net("46.1.4.0/22"), net("192.168.64.0/24"), net("0.0.0.0/1")})
	want := "--net-softnet-block=@host"
	for _, p := range network.Forbidden {
		want += "," + p.String()
	}
	want += ",45.99.0.0/16,46.1.4.0/22,0.0.0.0/1,45.99.0.7/32,203.0.113.7/32"
	if len(got) != 2 || got[0] != "--net-softnet" || got[1] != want {
		t.Errorf("%v\nnot %s", got, want)
	}
}

func TestMacOSJobsNeedTheirImage(t *testing.T) {
	r := newRig(t)
	r.prepare(Linux)
	if err := r.b.Configure(setup); !errors.Is(err, ErrNoImage) {
		t.Errorf("got %v", err)
	}
	if err := r.b.PoolReady(config.PoolMacOS); !errors.Is(err, ErrNoImage) || !strings.Contains(err.Error(), "macOS jobs do not run") {
		t.Errorf("got %v", err)
	}
	r.must(r.b.PoolReady(""))
	only := setup
	only.Pools = nil
	r.must(r.b.Configure(only))
	r.prepare(MacOS)
	r.must(r.b.PoolReady(config.PoolMacOS))
	r.must(r.b.Configure(setup))
}

func TestAFullDiskStartsNothingAndEndsTheNewestJob(t *testing.T) {
	r := newRig(t)
	r.ready()
	r.flag("run.sh", "#!/bin/sh\nsleep 5\n", 0o700)
	old, young := r.start("old", ""), r.start("young", "")
	r.b.o.Room = func(_, what string, need, _ int) (int, error) { return 0, errors.New("not enough disk space") }
	if _, err := r.b.Start(context.Background(), runner.Spec{Name: "x", Target: "o/r", JITConfig: secret.New("x")}); err == nil {
		t.Error("a job started")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = old.Wait(ctx) }()
	if err := wait(t, young); err == nil || !strings.Contains(err.Error(), "disk") {
		t.Errorf("got %v", err)
	}
	if !old.(*vm).alive() {
		t.Error("the older job was ended, too")
	}
}

func TestAFailedTestJobSaysWhy(t *testing.T) {
	r := newRig(t)
	r.prepare(Linux)
	r.flag("test-fails", "", 0o600)
	if err := r.b.TestJob(context.Background(), 2, 2048); err == nil || !strings.Contains(err.Error(), "docker: not found") {
		t.Errorf("got %v", err)
	}
}

func TestOldVersionsAreRefused(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"2.42.9", "2.43.0", true}, {"2.43.0", "2.43.0", false}, {"2.100.0", "2.43.0", false}, {"3.0.0", "2.43.0", false}, {"0.9.0", "0.26.0", true}} {
		if older(c.a, c.b) != c.want {
			t.Errorf("older(%s, %s)", c.a, c.b)
		}
	}
	if version("softnet 0.26.0-abc\n") != "0.26.0" {
		t.Error("version")
	}
}

func TestTheImageFitsTheMac(t *testing.T) {
	m := config.DefaultMac()
	if got := Source(MacOS, m, 26); !strings.Contains(got, "tahoe") {
		t.Error(got)
	}
	if got := Source(MacOS, m, 27); !strings.Contains(got, "golden-gate") {
		t.Error(got)
	}
	m.Image = config.ImageOff
	if Source(MacOS, m, 27) != "" || Source(Linux, m, 27) != m.LinuxImage {
		t.Error("only Linux jobs are wanted")
	}
}
