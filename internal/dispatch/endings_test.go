package dispatch

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/runner"
	"github.com/RamonEspinosa/homerun/internal/runner/fake"
)

var noMemory = &runner.Ended{Why: "this machine ran out of memory"}

// another waits for a runner of the target that is not one of the old ones.
func (r *rig) another(old ...*fake.Instance) (i *fake.Instance) {
	r.Helper()
	r.until("a new runner", func() bool {
		for _, x := range r.backend.Live() {
			known := false
			for _, o := range old {
				known = known || o == x
			}
			if !known {
				i = x
				return true
			}
		}
		return false
	})
	return i
}

func (r *rig) released(i *fake.Instance) {
	r.Helper()
	r.until("the runner is gone", func() bool {
		r.d.mu.Lock()
		defer r.d.mu.Unlock()
		return r.d.runs[i.Name()] == nil
	})
}

func named(i *fake.Instance, name string, run int64) Report {
	return Report{Started: []string{i.Name()}, Jobs: map[string]runner.Job{i.Name(): {Repo: "o/a", Name: name, Run: run}}}
}

func outcome(i *fake.Instance, name string, run int64, word string) Report {
	return Report{Completed: []string{i.Name()}, Results: map[string]runner.Job{i.Name(): {Repo: "o/a", Name: name, Run: run, Result: word}}}
}

func TestJobsThatThisMachineEndedAreNoted(t *testing.T) {
	file, err := OpenStore(filepath.Join(t.TempDir(), "s"))
	if err != nil {
		t.Fatal(err)
	}
	h := newHub()
	h.jobs["o/a"] = 1
	r := start(t, h, fake.New(), file, fast)
	r.apply(1, "l", "o/a")
	i := r.another()
	h.set("o/a", 1, named(i, "te\x1b[31mst\u202e", 7))
	i.Fail(fmt.Errorf("around it: %w", noMemory))
	r.released(i)
	h.set("o/a", 0, outcome(i, "te\x1b[31mst\u202e", 7, "failed"))
	all := r.d.Endings()
	if len(all) != 1 || all[0].Repo != "o/a" || all[0].Job != "te [31mst" || all[0].Run != 7 || all[0].Why != noMemory.Why || all[0].At.IsZero() {
		t.Fatalf("%+v", all)
	}
	r.stop()
	again, err := OpenStore(file.path)
	if err != nil {
		t.Fatal(err)
	}
	if kept := start(t, newHub(), fake.New(), again, fast).d.Endings(); len(kept) != 1 || kept[0].Run != 7 {
		t.Errorf("after a restart: %+v", kept)
	}
}

func TestOnlyJobsThatThisMachineEndedAreNoted(t *testing.T) {
	for name, c := range map[string]struct {
		err    error
		result string
		want   string // of Job, or "" for no note
	}{
		"a guest's words": {err: errors.New("the VM reports: password"), result: "failed"},
		"ended well":      {result: "failed"},
		"job was over":    {err: noMemory, result: "succeeded"},
		"killed":          {err: noMemory, result: "failed", want: "test"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHub()
			h.jobs["o/a"] = 1
			r := start(t, h, fake.New(), nil, fast)
			r.apply(1, "l", "o/a")
			i := r.another()
			h.set("o/a", 1, named(i, "test", 7))
			i.Fail(c.err)
			r.released(i)
			h.set("o/a", 0, outcome(i, "test", 7, c.result))
			got := ""
			for _, e := range r.d.Endings() {
				got += e.Job
			}
			if got != c.want {
				t.Errorf("noted %q", got)
			}
		})
	}
}

// GitHub can say after the end of a runner that it had a job, and a runner without
// one is of no interest.
func TestAJobNamedAfterItsEndIsNoted(t *testing.T) {
	h := newHub()
	h.jobs["o/a"] = 1
	r := start(t, h, fake.New(), nil, fast)
	r.apply(1, "l", "o/a")
	i := r.another()
	i.Fail(noMemory)
	r.released(i)
	if all := r.d.Endings(); len(all) != 0 {
		t.Fatalf("no job was known: %+v", all)
	}
	h.set("o/a", 0, outcome(i, "test", 7, "failed"))
	if all := r.d.Endings(); len(all) != 1 || all[0].Job != "test" || all[0].Run != 7 {
		t.Errorf("%+v", all)
	}
}

// With polling, only the result names the job.
func TestAnEndedJobGetsItsNameLater(t *testing.T) {
	h := newHub()
	h.jobs["o/a"] = 1
	r := start(t, h, fake.New(), nil, fast)
	r.apply(1, "l", "o/a")
	i := r.another()
	h.set("o/a", 1, Report{Started: []string{i.Name()}})
	i.Fail(noMemory)
	r.released(i)
	if all := r.d.Endings(); len(all) != 1 || all[0].Repo != "o/a" || all[0].Job != "" {
		t.Fatalf("%+v", all)
	}
	h.set("o/a", 0, outcome(i, "test", 7, "failed"))
	if all := r.d.Endings(); len(all) != 1 || all[0].Job != "test" {
		t.Errorf("%+v", all)
	}
}

func TestFewEndingsAreKept(t *testing.T) {
	h := newHub()
	r := start(t, h, fake.New(), nil, fast)
	r.apply(1, "l", "o/a")
	var old []*fake.Instance
	for n := range keptEndings + 2 {
		h.set("o/a", 1, Report{})
		i := r.another(old...)
		old = append(old, i)
		h.set("o/a", 1, named(i, strings.Repeat("x", 500), int64(n+1)))
		h.set("o/a", 0, Report{})
		i.Fail(noMemory)
		r.released(i)
	}
	all := r.d.Endings()
	if len(all) != keptEndings || all[0].Run != 3 || len([]rune(all[0].Job)) != 100 {
		t.Errorf("%d: %+v", len(all), all)
	}
	for i := range all {
		all[i].At = all[i].At.Add(-endingAge)
	}
	if left := RecentEndings(all); len(left) != 0 {
		t.Errorf("too old: %+v", left)
	}
}

func TestAnotherTargetCannotChangeANote(t *testing.T) {
	h := newHub()
	h.jobs["o/a"] = 1
	r := start(t, h, fake.New(), nil, fast)
	r.apply(1, "l", "o/a", "o/b")
	i := r.another()
	h.set("o/a", 1, named(i, "test", 7))
	i.Fail(noMemory)
	r.released(i)
	r.until("the other target listens", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.listeners["o/b"] != nil
	})
	h.set("o/b", 0, outcome(i, "forged", 8, "succeeded"))
	if all := r.d.Endings(); len(all) != 1 || all[0].Job != "test" {
		t.Errorf("%+v", all)
	}
}

func TestAFailedSaveOfANoteIsRepeated(t *testing.T) {
	store := onDisk(t)
	write := store.write
	var failed atomic.Int32
	store.write = func(path string, v any) error {
		if d, ok := v.(storeData); ok && len(d.Endings) > 0 && failed.Add(1) <= 3 {
			return errors.New("disk full")
		}
		return write(path, v)
	}
	h := newHub()
	h.jobs["o/a"] = 1
	r := start(t, h, fake.New(), store, fast)
	r.apply(1, "l", "o/a")
	i := r.another()
	h.set("o/a", 1, named(i, "test", 7))
	i.Fail(noMemory)
	r.released(i)
	h.set("o/a", 0, Report{})
	r.until("it is saved", func() bool {
		again, err := OpenStore(store.path)
		return err == nil && len(again.Endings()) == 1
	})
}

// slowHub takes a while to say whether a target is allowed, whatever happens.
type slowHub struct {
	*hub
	asking atomic.Int32
}

func (h *slowHub) Allowed(ctx context.Context, t config.Target) error {
	h.asking.Add(1)
	defer h.asking.Add(-1)
	time.Sleep(30 * time.Millisecond)
	return h.hub.Allowed(ctx, t)
}

// Nothing may still write to the store when the service hands over to the next one.
func TestNothingGoesOnAfterTheEnd(t *testing.T) {
	h := &slowHub{hub: newHub()}
	r := start(t, h.hub, fake.New(), nil, fast)
	target, _ := config.ParseTarget("o/a")
	r.d.Apply(Plan{Provider: h, Options: Options{Name: "m", Label: "l"}, Limit: 1, Targets: []config.Target{target}})
	r.until("it listens", func() bool { ts, _ := r.d.Status(); return ts[0].State == "listening" })
	r.until("it is checked again", func() bool { return h.asking.Load() > 0 })
	r.stop()
	if n := h.asking.Load(); n != 0 {
		t.Error("the check of a target goes on")
	}
}

func onDisk(t *testing.T) *Store {
	t.Helper()
	s, err := OpenStore(filepath.Join(t.TempDir(), "s"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// One loop and one write are enough, however many jobs end while the disk is full.
func TestAFullDiskCausesOneWriteAtATime(t *testing.T) {
	store := inMemory()
	var full, begun atomic.Bool
	var writes atomic.Int32
	full.Store(true)
	saved := make(chan []Ending, 100)
	hold := make(chan struct{})
	store.write = func(_ string, v any) error {
		if full.Load() {
			begun.Store(true)
			return errors.New("disk full")
		}
		writes.Add(1)
		if all := v.(storeData).Endings; len(all) > 0 {
			saved <- all
			<-hold
		}
		return nil
	}
	slow := fast
	slow.RetryMin, slow.RetryMax = 100*time.Millisecond, 100*time.Millisecond
	r := start(t, newHub(), fake.New(), store, slow)
	note := func(run int64) {
		r.d.mu.Lock()
		defer r.d.mu.Unlock()
		r.d.keep(append(r.d.endings, Ending{At: time.Now(), Run: run}))
	}
	for n := range 50 {
		note(int64(n))
		if n == 0 {
			r.until("the first try", begun.Load)
		}
		time.Sleep(time.Millisecond) // for a try of its own, if it had one
	}
	full.Store(false)
	if all := <-saved; all[len(all)-1].Run != 49 {
		t.Errorf("%+v", all)
	}
	note(50) // while the disk is still busy with that write
	hold <- struct{}{}
	select {
	case all := <-saved:
		if all[len(all)-1].Run != 50 {
			t.Errorf("%+v", all)
		}
	case <-time.After(10 * time.Second):
		t.Error("news during a write was not saved")
	}
	close(hold) // for this write, and any that should not come
	time.Sleep(3 * slow.RetryMax)
	if n := writes.Load(); n != 2 {
		t.Errorf("%d writes", n)
	}
}

// A VM can be killed while the service is down, before or after the end of its job.
// GitHub's result decides, whether it comes before the VM is looked at or after.
func TestAKillWhileNobodyListenedNeedsGitHubsWord(t *testing.T) {
	const never = time.Duration(0)
	for name, c := range map[string]struct {
		result   string
		finished time.Duration // after the kill
		noted    bool
	}{
		"GitHub lost the runner":     {"failed", 10 * time.Minute, true},
		"failed by itself before":    {"failed", -5 * time.Second, false},
		"the clocks may differ":      {"failed", 4 * time.Minute, false},
		"GitHub names no time":       {"failed", never, false},
		"it had passed":              {"succeeded", 10 * time.Minute, false},
		"canceled, and GitHub waits": {"canceled", 6 * time.Minute, true},
	} {
		for _, resultFirst := range []bool{true, false} {
			t.Run(fmt.Sprint(name, ", result first ", resultFirst), func(t *testing.T) {
				h, b := newHub(), fake.New()
				h.jobs["o/a"] = 1
				first := start(t, h, b, onDisk(t), fast)
				first.apply(1, "l", "o/a")
				i := first.another()
				h.set("o/a", 1, named(i, "test", 7))
				first.until("it is recorded", func() bool { return len(first.store.Runners()) == 1 })
				first.stop()
				r := start(t, h, b, first.store, fast)
				r.apply(1, "l", "o/a")
				r.until("it listens", func() bool {
					h.mu.Lock()
					defer h.mu.Unlock()
					return h.listeners["o/a"] != nil
				})
				kill := time.Now().Add(-time.Hour)
				over := outcome(i, "test", 7, c.result)
				if c.finished != never {
					j := over.Results[i.Name()]
					j.Ended = kill.Add(c.finished)
					over.Results[i.Name()] = j
				}
				if resultFirst {
					h.set("o/a", 0, over)
				}
				i.Fail(&runner.Ended{Why: "no memory", At: kill})
				r.released(i)
				if !resultFirst {
					if all := r.d.Endings(); len(all) != 1 || !all[0].Killed.Equal(kill) {
						t.Errorf("before GitHub's word: %+v", all)
					}
				}
				h.set("o/a", 0, over)
				all := r.d.Endings()
				if (len(all) == 1 && all[0].Run == 7 && all[0].Killed.IsZero()) != c.noted || !c.noted && len(all) != 0 {
					t.Errorf("%+v", all)
				}
			})
		}
	}
}
