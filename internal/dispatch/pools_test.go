package dispatch

import (
	"slices"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/runner/fake"
)

// applyMac plans for a Mac with 8 cores and 14 GB for jobs. A Linux job takes 2
// cores and 3 GB, a macOS job 4 and 8.
func (r *rig) applyMac(names ...string) {
	p := Plan{Provider: r.hub, Revision: "mac", Options: Options{Name: "m", Label: "linux"}, Limit: 4, CPUs: 8, MemoryMB: 14 << 10,
		Pools: map[string]Pool{
			"":               {Options: Options{Name: "m", Label: "linux"}, CPUs: 2, MemoryMB: 3 << 10},
			config.PoolMacOS: {Options: Options{Name: "mac", Label: "macos"}, CPUs: 4, MemoryMB: 8 << 10, Max: 2},
		}}
	for _, name := range names {
		t, err := config.ParseTarget(name)
		if err != nil {
			r.Fatal(err)
		}
		p.Targets = append(p.Targets, t, t.In(config.PoolMacOS))
	}
	r.d.Apply(p)
}

func pools(b *fake.Backend) (linux, mac int) {
	for _, i := range b.Live() {
		if i.Spec.Pool == "" {
			linux++
		} else {
			mac++
		}
	}
	return
}

func TestEachKindOfJobHasItsOwnLabelAndRunners(t *testing.T) {
	r := start(t, newHub(), fake.New(), nil, fast)
	r.hub.jobs["o/a"], r.hub.jobs["o/a@macos"] = 1, 1
	r.applyMac("o/a")
	r.live(2)
	r.hub.with(func() {
		if r.hub.label["o/a"] != "linux" || r.hub.label["o/a@macos"] != "macos" {
			t.Errorf("labels: %v", r.hub.label)
		}
	})
	for _, i := range r.backend.Live() {
		s := i.Spec
		want := map[string]string{"": "m-", config.PoolMacOS: "mac-"}[s.Pool]
		if s.Target != "o/a" || s.Name[:len(want)] != want {
			t.Errorf("started %+v", s)
		}
	}
}

func TestKindsShareMemory(t *testing.T) {
	r := start(t, newHub(), fake.New(), nil, fast)
	r.hub.jobs["o/a@macos"] = 1
	r.applyMac("o/a")
	r.live(1)
	r.hub.set("o/a", 4, Report{})
	r.steady(3) // 8 + 3 + 3 GB
	if linux, mac := pools(r.backend); linux != 2 || mac != 1 {
		t.Errorf("%d Linux and %d macOS jobs, want 2 and 1", linux, mac)
	}
}

// Else a macOS job that is already here could wait for ever.
func TestSmallJobsDoNotOvertakeALargeOne(t *testing.T) {
	r := start(t, newHub(), fake.New(), nil, fast)
	r.hub.jobs["o/a"] = 4
	r.applyMac("o/a")
	r.live(4)
	r.hub.set("o/a@macos", 1, Report{})
	// Once it is its turn, the 14 - 9 GB that are free after a job stay free.
	for left, live := range []int{4, 3} {
		i := r.backend.Live()[0]
		r.hub.set("o/a", 9-left, Report{Completed: []string{i.Name()}})
		i.Finish()
		r.until("its end", func() bool { return !slices.Contains(r.backend.Live(), i) })
		r.steady(live)
	}
	r.backend.Live()[0].Finish()
	r.until("the macOS job", func() bool { linux, mac := pools(r.backend); return linux == 2 && mac == 1 })
}

// Apple allows two macOS VMs. Linux jobs need not wait for that.
func TestNeverMoreThanTwoMacOSJobs(t *testing.T) {
	r := start(t, newHub(), fake.New(), nil, fast)
	r.hub.jobs["o/a@macos"], r.hub.jobs["o/b@macos"], r.hub.jobs["o/a"] = 2, 2, 1
	p := Plan{Provider: r.hub, Revision: "x", Limit: 10, CPUs: 100, MemoryMB: 1 << 20, Pools: map[string]Pool{
		"": {Options: Options{"m", "linux"}, CPUs: 1, MemoryMB: 1}, config.PoolMacOS: {Options: Options{"mac", "macos"}, CPUs: 1, MemoryMB: 1, Max: 2}}}
	for _, name := range []string{"o/a@macos", "o/b@macos", "o/a"} {
		id, _ := config.ParseID(name)
		p.Targets = append(p.Targets, id)
	}
	r.d.Apply(p)
	r.live(3)
	time.Sleep(50 * time.Millisecond)
	if linux, mac := pools(r.backend); linux != 1 || mac != 2 {
		t.Errorf("%d Linux and %d macOS jobs, want 1 and 2", linux, mac)
	}
}

// A test in another process has one of the two places. GitHub would cancel a job
// that it gave to this machine and that cannot start.
func TestAPlaceThatATestHoldsIsNotOffered(t *testing.T) {
	h := newHub()
	h.assigns = true
	h.queued["o/a@macos"] = 2
	r := start(t, h, fake.New(), nil, fast)
	r.d.Hold(config.PoolMacOS, 1)
	r.d.Apply(Plan{Provider: r.hub, Revision: "x", Limit: 4, CPUs: 100, MemoryMB: 1 << 20, Targets: []config.Target{{Owner: "o", Repo: "a", Pool: config.PoolMacOS}},
		Pools: map[string]Pool{config.PoolMacOS: {Options: Options{"mac", "macos"}, CPUs: 1, MemoryMB: 1, Max: 2}}})
	r.live(1)
	r.steady(1)
	h.with(func() {
		if h.queued["o/a@macos"] != 1 {
			t.Errorf("%d jobs wait at GitHub, want 1", h.queued["o/a@macos"])
		}
	})
	r.d.Hold(config.PoolMacOS, 0)
	r.live(2)
}

// As after a power cut, for each kind of job.
func TestUnnotedRunnersOfEachKindAreRemoved(t *testing.T) {
	h := newHub()
	h.runners[900] = "mac-lost"
	r := start(t, h, fake.New(), nil, fast)
	r.d.Apply(Plan{Provider: listingHub{h}, Limit: 1, CPUs: 8, MemoryMB: 16 << 10, Targets: []config.Target{{Owner: "o", Repo: "a", Pool: config.PoolMacOS}},
		Pools: map[string]Pool{config.PoolMacOS: {Options: Options{"mac", "macos"}, CPUs: 1, MemoryMB: 1, Max: 2}}})
	r.until("the lost runner is removed", func() (gone bool) {
		h.with(func() { gone = h.runners[900] == "" })
		return gone
	})
}

// GitHub must never be offered a job that has no room.
func TestOffersFitTogether(t *testing.T) {
	h := newHub()
	h.assigns = true
	h.queued["o/a"], h.queued["o/a@macos"], h.queued["o/b@macos"] = 6, 3, 3
	r := start(t, h, fake.New(), nil, fast)
	r.applyMac("o/a", "o/b")
	seen := 0
	for end := time.Now().Add(20 * time.Second); seen < 12; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			ts, rs := r.d.Status()
			t.Fatalf("only %d jobs ran\n%+v\n%+v", seen, ts, rs)
		}
		linux, mac := pools(r.backend)
		if 3*linux+8*mac > 14 || linux+mac > 4 {
			t.Fatalf("%d Linux and %d macOS jobs at once", linux, mac)
		}
		for _, i := range r.backend.Live() {
			id := i.Spec.Target
			if i.Spec.Pool != "" {
				id += "@" + i.Spec.Pool
			}
			var left int
			h.with(func() { left = h.jobs[id] - 1 })
			h.set(id, left, Report{Completed: []string{i.Name()}})
			i.Finish()
			seen++
			r.until("its end", func() bool {
				for _, x := range r.backend.Live() {
					if x == i {
						return false
					}
				}
				return true
			})
		}
	}
}

func TestATooLargeJobRunsAlone(t *testing.T) {
	r := start(t, newHub(), fake.New(), nil, fast)
	r.hub.jobs["o/a@macos"] = 1
	r.d.Apply(Plan{Provider: r.hub, Revision: "x", Limit: 4, CPUs: 8, MemoryMB: 6 << 10, Targets: []config.Target{{Owner: "o", Repo: "a", Pool: config.PoolMacOS}},
		Pools: map[string]Pool{config.PoolMacOS: {Options: Options{"mac", "macos"}, CPUs: 4, MemoryMB: 8 << 10, Max: 2}}})
	r.live(1)
}
