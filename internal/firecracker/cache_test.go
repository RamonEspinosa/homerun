//go:build linux

package firecracker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/cache"
	"github.com/RamonEspinosa/homerun/internal/runner"
)

// swaps plays the part of Firecracker that opens a drive's file again, and
// returns the requests it got.
func (n *fakeNet) swaps(t *testing.T, g *guest) *[]string {
	f, err := os.Open(filepath.Join(n.dir, g.id))
	if err != nil {
		t.Error(err)
		return nil
	}
	l, err := net.Listen("unix", fmt.Sprintf("/proc/self/fd/%d/api.sock", f.Fd()))
	if err != nil {
		t.Error(err)
		return nil
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	var got []string
	s := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.Path)
		if !regexp.MustCompile(`^/drives/[A-Za-z0-9_]+$`).MatchString(r.URL.Path) { // like the real one
			http.Error(w, "invalid ID", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})}
	go s.Serve(l)
	t.Cleanup(func() { s.Close(); f.Close() })
	return &got
}

func TestJobGetsItsCacheOnceItIsKnown(t *testing.T) {
	const asks = `{"type":"job_started","workflow":"forged","job":"forged"}`
	var r rig
	var answer cacheAnswer
	var swapped []string
	write := ""
	r = fresh(t, func(g *guest, q request) {
		if !q.LateCache {
			t.Error("the guest was not told that its cache comes late")
		}
		got := r.net.swaps(t, g)
		g.say(running)
		g.say(asks)
		g.say(asks) // a second time changes nothing
		answer = <-g.disks
		swapped = *got
		if answer.Cache != nil && answer.Cache.BaseSize == 0 && write != "" {
			f, err := os.OpenFile(filepath.Join(r.net.dir, g.id, cache.DiskFile), os.O_WRONLY, 0)
			if err != nil {
				t.Error(err)
				return
			}
			fmt.Fprint(f, write)
			f.Close()
		}
		g.say(`{"type":"finished","exit_code":0,"cache":{"id":"x","clean":true}}`)
		time.Sleep(20 * time.Millisecond)
	})
	dir := filepath.Join(r.o.Dir, CacheDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	var err error
	r.o.Cache, err = cache.Open(cache.Options{Dir: dir, LimitMB: 1000, DiskMB: 4, Log: slog.New(slog.DiscardHandler),
		Trusted: func(context.Context, runner.Job) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	r.configure(t, false)
	const never = time.Duration(-1)
	job := func(name string, word time.Duration) { // when GitHub's word comes
		t.Helper()
		s := spec
		s.Name, s.Announced = name, true
		i, err := r.Start(t.Context(), s)
		if err != nil {
			t.Fatal(err)
		}
		j := runner.Job{Repo: "o/r", Workflow: "o/r/.github/workflows/ci.yml@refs/heads/main", Name: "check", Event: "push", Run: 1}
		if word != never {
			time.AfterFunc(word, func() { r.JobStarted(name, j) })
		}
		if err := i.Wait(t.Context()); err != nil {
			t.Error(err)
		}
		if n := len(i.(runner.Asker).Asks()); n != 1 { // the guest claimed it twice
			t.Errorf("%d claims were passed on", n)
		}
		j.Result = "succeeded"
		r.JobEnded(name, j)
		if err := i.Destroy(t.Context()); err != nil {
			t.Error(err)
		}
	}
	r.jobKnown, r.jobKnownCached = 300*time.Millisecond, 20*time.Second
	job("early", 2*time.Second) // in a repo without a cache, there is nothing worth a long wait
	if answer.Cache != nil {
		t.Error("a job without a cache waited longer")
	}
	write = "warm"
	job("first", 50*time.Millisecond)
	if answer.Cache == nil || answer.Cache.Size != 4<<20 || fmt.Sprint(swapped) != "[PATCH /drives/cache]" {
		t.Fatalf("first job: %+v, %v", answer.Cache, swapped)
	}
	disks := func() []string { found, _ := filepath.Glob(filepath.Join(dir, "disks", "*", "*.img")); return found }
	r.until(t, "the disk is kept", func() bool { return len(disks()) == 1 })
	if raw, _ := os.ReadFile(disks()[0]); len(raw) < 4 || string(raw[:4]) != "warm" {
		t.Error("the disk is not the job's")
	}
	job("second", time.Second) // late, but there is a cache
	want := "[PATCH /drives/cache_base PATCH /drives/cache]"
	if answer.Cache == nil || answer.Cache.BaseSize != 4<<20 && answer.Cache.Size != 4<<20 || answer.Cache.BaseSize > 0 && fmt.Sprint(swapped) != want {
		t.Errorf("second job: %+v, %v", answer.Cache, swapped)
	}
	r.jobKnownCached = 600 * time.Millisecond
	job("unknown", never) // GitHub says nothing: the job must not wait forever
	if answer.Cache != nil {
		t.Error("a cache was chosen without GitHub's word")
	}
}

// GitHub says only once which job a runner got.
func TestARestartKeepsWhatGitHubSaidAboutAJob(t *testing.T) {
	ask := make(chan struct{})
	answers := make(chan cacheAnswer, 1)
	var r rig
	r = fresh(t, func(g *guest, _ request) {
		r.net.swaps(t, g)
		g.say(running)
		<-ask
		g.say(`{"type":"job_started"}`)
		answers <- <-g.disks
		g.say(finished)
		time.Sleep(20 * time.Millisecond)
	})
	store := func() *cache.Store {
		dir := filepath.Join(r.o.Dir, CacheDir)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		s, err := cache.Open(cache.Options{Dir: dir, LimitMB: 1000, DiskMB: 4, Log: slog.New(slog.DiscardHandler)})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	r.o.Cache = store()
	r.configure(t, false)
	s := spec
	s.Announced = true
	if _, err := r.Start(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	r.JobStarted(s.Name, runner.Job{Repo: "o/r", Workflow: "o/r/.github/workflows/ci.yml@refs/heads/main", Name: "check", Event: "push", Run: 1})
	r.Close()

	next := newRig(t, r.o.Dir, r.net)
	next.o.Cache = store()
	next.jobKnown = 100 * time.Millisecond
	found, err := next.Recover(t.Context())
	if err != nil || len(found) != 1 {
		t.Fatalf("found %v, %v", found, err)
	}
	close(ask)
	if err := found[0].Wait(t.Context()); err != nil {
		t.Error(err)
	}
	if a := <-answers; a.Cache == nil {
		t.Error("the job lost its cache")
	}
	if err := found[0].Destroy(t.Context()); err != nil {
		t.Error(err)
	}
}

// The guest does not wait forever, so finding the disk must not take longer.
func TestTheSearchForACacheEnds(t *testing.T) {
	var answer cacheAnswer
	var r rig
	r = fresh(t, func(g *guest, _ request) {
		g.say(running)
		g.say(`{"type":"job_started"}`)
		answer = <-g.disks
		g.say(finished)
		time.Sleep(20 * time.Millisecond)
	})
	dir := filepath.Join(r.o.Dir, CacheDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	var err error
	r.o.Cache, err = cache.Open(cache.Options{Dir: dir, LimitMB: 1000, DiskMB: 4, Log: slog.New(slog.DiscardHandler),
		RepoID: func(ctx context.Context, _ runner.Job) (int64, error) { <-ctx.Done(); return 0, ctx.Err() }})
	if err != nil {
		t.Fatal(err)
	}
	r.attachTime = 100 * time.Millisecond
	r.configure(t, false)
	s := spec
	s.Announced = true
	i, err := r.Start(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	r.JobStarted(s.Name, runner.Job{Repo: "o/r", Workflow: "o/r/.github/workflows/ci.yml@refs/heads/main", Name: "check", Event: "push", Run: 1})
	began := time.Now()
	if err := i.Wait(t.Context()); err != nil {
		t.Error(err)
	}
	if answer.Cache != nil || time.Since(began) > 5*time.Second {
		t.Errorf("%+v after %v", answer.Cache, time.Since(began))
	}
	_ = i.Destroy(t.Context())
}

func TestTheLogSaysWhetherAJobReallyGotItsCache(t *testing.T) {
	for says, wants := range map[string][2]string{
		`{"type":"cache_mounted","cache":{"id":"x","state":"warm"}}`: {`msg="a job got its cache"`, runner.CacheUsed},
		`{"type":"cache_mounted","cache":{"id":"x","state":"new"}}`:  {`msg="a job got its cache"`, runner.CacheEmpty},
		`{"type":"cache_mounted","cache":null}`:                      {`msg="a job runs without a cache"`, runner.CacheNone}, // it came too late
		"":                                                           {`msg="a job runs without a cache"`, runner.CacheNone},
	} {
		want := wants[0]
		var r rig
		r = fresh(t, func(g *guest, _ request) {
			r.net.swaps(t, g)
			g.say(running)
			g.say(`{"type":"job_started"}`)
			<-g.disks
			if says != "" {
				g.say(says)
				g.say(says) // as after a reconnect
			}
			g.say(finished)
			time.Sleep(20 * time.Millisecond)
		})
		dir := filepath.Join(r.o.Dir, CacheDir)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		var err error
		if r.o.Cache, err = cache.Open(cache.Options{Dir: dir, LimitMB: 1000, DiskMB: 4, Log: slog.New(slog.DiscardHandler)}); err != nil {
			t.Fatal(err)
		}
		var log bytes.Buffer // slog writes one line at a time
		r.o.Log = slog.New(slog.NewTextHandler(&log, nil))
		r.configure(t, false)
		s := spec
		s.Announced = true
		i, err := r.Start(t.Context(), s)
		if err != nil {
			t.Fatal(err)
		}
		r.JobStarted(s.Name, runner.Job{Repo: "o/r", Workflow: "o/r/.github/workflows/ci.yml@refs/heads/main", Name: "check", Event: "push", Run: 1})
		if err := i.Wait(t.Context()); err != nil {
			t.Error(err)
		}
		_ = i.Destroy(t.Context())
		r.Close()
		if n := strings.Count(log.String(), "a job "); n != 1 || !strings.Contains(log.String(), want) {
			t.Errorf("the guest said %q, and the log:\n%s", says, &log)
		}
		if use := i.(runner.CacheUser).CacheUse(); use != wants[1] {
			t.Errorf("the guest said %q, so the cache was %q", says, use)
		}
	}
}

// With polling, GitHub never says which job a runner got. Such a job must start
// at once, as if there were no caches.
func TestAJobNobodyAnnouncesDoesNotWait(t *testing.T) {
	late := true
	r := fresh(t, func(g *guest, q request) {
		late = q.LateCache
		g.say(running)
		g.say(`{"type":"finished","exit_code":0,"cache":null}`)
		time.Sleep(20 * time.Millisecond)
	})
	var err error
	r.o.Cache, err = cache.Open(cache.Options{Dir: filepath.Join(r.o.Dir, CacheDir), LimitMB: 1000, DiskMB: 4, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	r.configure(t, false)
	i, err := r.Start(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := i.Wait(t.Context()); err != nil || late {
		t.Error("the guest would wait for a cache", err)
	}
}

// Turning caches off changes nothing for the job that runs, and gives later ones
// the very VM they would get without caches.
func TestCachesCanBeTurnedOff(t *testing.T) {
	go1 := make(chan struct{})
	requests := make(chan request, 2)
	var r rig
	r = fresh(t, func(g *guest, q request) {
		requests <- q
		g.say(running)
		if !q.LateCache {
			g.say(finished)
			time.Sleep(20 * time.Millisecond)
			return
		}
		r.net.swaps(t, g)
		g.say(`{"type":"job_started"}`)
		if a := <-g.disks; a.Cache == nil {
			t.Error("no cache while it is on")
		}
		<-go1
		g.say(`{"type":"finished","exit_code":0,"cache":{"id":"x","clean":true}}`)
		time.Sleep(20 * time.Millisecond)
	})
	dir := filepath.Join(r.o.Dir, CacheDir)
	var err error
	r.o.Cache, err = cache.Open(cache.Options{Dir: dir, LimitMB: 1000, DiskMB: 4, Log: slog.New(slog.DiscardHandler),
		Trusted: func(context.Context, runner.Job) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	drives := func(id string) int {
		var c struct{ Drives []any }
		raw, err := os.ReadFile(filepath.Join(r.net.dir, id, "config.json"))
		if err == nil {
			err = json.Unmarshal(raw, &c)
		}
		if err != nil {
			t.Error(err)
		}
		return len(c.Drives)
	}
	waiting := func(n int) string { // the ID of a waiting VM with so many drives
		var id string
		r.until(t, fmt.Sprint("a VM with ", n, " drives waits"), func() bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.waiting == nil {
				return false
			}
			id = r.waiting.ID
			return drives(id) == n
		})
		return id
	}
	r.configure(t, true)
	waiting(4)
	s := spec
	s.Announced = true
	first, err := r.Start(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	j := runner.Job{Repo: "o/r", Workflow: "o/r/.github/workflows/ci.yml@refs/heads/main", Name: "check", Event: "push", Run: 1}
	r.JobStarted(s.Name, j)
	waiting(4)

	off := *r.setup
	off.Cache = false
	if err := r.Configure(off); err != nil {
		t.Fatal(err)
	}
	id := waiting(2)
	if first.(*vm).ended() {
		t.Error("the running job was ended")
	}
	close(go1)
	if err := first.Wait(t.Context()); err != nil {
		t.Error(err)
	}
	j.Result = "succeeded"
	r.JobEnded(s.Name, j)
	_ = first.Destroy(t.Context())
	disks := func() int { found, _ := filepath.Glob(filepath.Join(dir, "disks", "*", "*.img")); return len(found) }
	r.until(t, "the running job's cache is kept", func() bool { return disks() == 1 })

	s.Name = "m-2"
	second, err := r.Start(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Wait(t.Context()); err != nil || second.(*vm).ID != id {
		t.Error("the second job", err)
	}
	if q := <-requests; !q.LateCache {
		t.Error("the first job was not to have a cache")
	}
	if q := <-requests; q.LateCache {
		t.Error("the second job waits for a cache")
	}
	_ = second.Destroy(t.Context())
	if disks() != 1 {
		t.Error("turning caches off deleted one")
	}
	if done, err := cache.Clear(dir, "o/r"); err != nil || !done || disks() != 0 {
		t.Error("cannot be cleared while off", done, err)
	}
	on := off
	on.Cache = true
	if err := r.Configure(on); err != nil {
		t.Fatal(err)
	}
	waiting(4)
}

func TestTheVMCannotWriteToTheBase(t *testing.T) {
	raw, _ := json.Marshal(cacheDrives(asyncEngine))
	want := `[{"drive_id":"cache","io_engine":"Async","is_read_only":false,"is_root_device":false,"path_on_host":"cache.img"},` +
		`{"drive_id":"cache_base","io_engine":"Async","is_read_only":true,"is_root_device":false,"path_on_host":"cache-base.img"}]`
	if string(raw) != want { // the guest knows them by their order
		t.Errorf("drives %s", raw)
	}
}

// What a job writes to its cache disk counts like the rest when the disk fills up.
func TestFullDiskCountsTheCache(t *testing.T) {
	r := fresh(t, func(g *guest, _ request) { g.say(running); <-g.end })
	r.started.Do(func() {})
	r.configure(t, false)
	var all []*vm
	for n, size := range []int{1 << 20, 2 << 20} {
		s := spec
		s.Name = fmt.Sprint("m-", n)
		i, err := r.Start(t.Context(), s)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, i.(*vm))
		name := []string{"scratch.img", cache.DiskFile}[n]
		if err := os.WriteFile(filepath.Join(all[n].Dir, name), make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r.o.KeepDiskMB = 1 << 40
	r.watchDisk()
	if !all[1].ended() || all[0].ended() {
		t.Error("the job that wrote the most to its cache must be ended, and only that one")
	}
}
