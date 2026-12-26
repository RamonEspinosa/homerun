package dispatch

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/runner/fake"
)

func TestStoreRemembers(t *testing.T) {
	path, since := filepath.Join(t.TempDir(), "s"), time.Now().Round(0)
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(s.AddTarget("o/a"), s.AddTarget("o/b"), s.AddRunner("m-1", RunnerRecord{Target: "o/a", ID: 7}),
		s.AddRunner("m-2", RunnerRecord{Target: "o/b", ID: 8, Public: true, Since: since}), s.RemoveTarget("O/A")); err != nil {
		t.Fatal(err)
	}
	again, err := OpenStore(path)
	if err != nil || fmt.Sprint(again.Targets()) != "[o/b]" || len(again.Runners()) != 1 {
		t.Errorf("%+v, %v", again.data, err)
	}
	if r, _ := again.Runner("m-2"); r.Target != "o/b" || r.ID != 8 || !r.Public || !r.Since.Equal(since) {
		t.Errorf("%+v", r)
	}
}

// Else a second try would find the target there and save nothing.
func TestFailedSaveIsTriedAgain(t *testing.T) {
	s, saved := inMemory(), 0
	s.write = func(string, any) error { return errors.New("disk full") }
	if s.AddTarget("o/a") == nil || len(s.Targets()) != 0 {
		t.Error("the failure was forgotten")
	}
	s.write = func(string, any) error { saved++; return nil }
	if err := s.AddTarget("o/a"); err != nil || saved != 1 {
		t.Errorf("saved %d times, %v", saved, err)
	}
}

// A save can hang for long on a busy disk. Other targets, new settings and the
// status must not wait for it.
func TestStuckSaveBlocksNobodyElse(t *testing.T) {
	r := start(t, newHub(), fake.New(), nil, fast)
	r.apply(2, "l", "o/a", "o/b")
	r.until("both listen", func() (ok bool) {
		r.hub.with(func() { ok = r.hub.listeners["o/a"] != nil && r.hub.listeners["o/b"] != nil })
		return ok
	})
	stuck, free := make(chan struct{}), make(chan struct{})
	r.store.saving.Lock()
	r.store.write = func(string, any) error {
		select {
		case stuck <- struct{}{}:
		case <-free:
		}
		<-free
		return nil
	}
	r.store.saving.Unlock()
	r.hub.set("o/a", 1, Report{}) // its runner is saved before it starts
	<-stuck
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.apply(3, "l", "o/a", "o/b")
		r.hub.set("o/b", 0, Report{})
		r.d.Status()
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Error("everything waits for one save")
	}
	close(free)
	<-done
	r.live(1)
}

func TestDamagedFileIsPutAside(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	_ = os.WriteFile(path, []byte("{\"targets\":[\"o/"), 0o600)
	s, err := OpenStore(path)
	if err != nil || s.Damaged == "" || len(s.Targets()) != 0 {
		t.Fatal(s, err)
	}
	if err := s.AddTarget("o/r"); err != nil {
		t.Fatal(err)
	}
	if s, err := OpenStore(path); err != nil || s.Damaged != "" || len(s.Targets()) != 1 {
		t.Error(s, err)
	}
}
