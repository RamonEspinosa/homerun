package service

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/credential"
	"github.com/RamonEspinosa/homerun/internal/runner/fake"
	"github.com/RamonEspinosa/homerun/internal/secret"
)

// lacking is a backend without its macOS image, until there is one.
type lacking struct {
	*fake.Backend
	image atomic.Bool
	held  atomic.Int32
}

func (b *lacking) Held(string) int { return int(b.held.Load()) }

func (b *lacking) PoolReady(pool string) error {
	if pool == config.PoolMacOS && !b.image.Load() {
		return errors.New("no macOS image")
	}
	return nil
}

// setups is how often the backend was configured, and whether the last time was
// with macOS jobs. The service must be stopped.
func (b *lacking) setups() (n int, macOS bool) {
	n = len(b.Setups)
	if n > 0 {
		_, macOS = b.Setups[n-1].Pools[config.PoolMacOS]
	}
	return n, macOS
}

func TestAMissingImageStopsOnlyItsOwnJobs(t *testing.T) {
	begin := func() (config.Paths, *lacking, func()) {
		p, b := paths(t), &lacking{Backend: fake.New()}
		set := config.Defaults()
		set.Mac = config.DefaultMac()
		_ = config.Save(p, set)
		_ = credential.Save(p, credential.Credential{Token: secret.New("sample")})
		stop := launch(t, p, b)
		until(t, p, "why macOS jobs do not run", func(s Status) bool {
			return strings.Contains(strings.Join(s.Hints, " "), "no macOS image") && s.Problem == "" && s.JobsOff == ""
		})
		return p, b, stop
	}
	_, b, stop := begin()
	time.Sleep(50 * time.Millisecond)
	stop()
	if n, macOS := b.setups(); n != 1 || macOS {
		t.Errorf("without the image: %d setups, the last with macOS jobs: %v", n, macOS)
	}

	p, b, stop := begin()
	b.image.Store(true) // the settings are the same
	until(t, p, "no hint", func(s Status) bool { return len(s.Hints) == 0 })
	b.image.Store(false) // as while a newer image replaces this one
	time.Sleep(50 * time.Millisecond)
	stop()
	if n, macOS := b.setups(); n != 2 || !macOS {
		t.Errorf("with the image: %d setups, the last with macOS jobs: %v", n, macOS)
	}
}

func TestPlansLeaveOutWhatIsNotReady(t *testing.T) {
	set := config.Defaults()
	set.Mac = config.DefaultMac()
	set.AddRepo("o/r")
	hw := config.Hardware{CPUs: 8, MemoryMB: 16 << 10}
	for _, pools := range [][]string{{""}, {"", config.PoolMacOS}} {
		plan, setup, err := plans(set, hw, 3, pools)
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.Targets) != len(pools) || len(setup.Pools) != len(pools)-1 {
			t.Errorf("%q: targets %v, sizes %v", pools, plan.Targets, setup.Pools)
		}
		if plan.Pools[config.PoolMacOS].Options.Label != set.Mac.Label {
			t.Errorf("%q: an earlier registration cannot be found", pools)
		}
		if plan.Prompt || setup.Cache {
			t.Errorf("%q: jobs on a Mac wait for a cache", pools)
		}
	}
	set.Mac = nil
	if plan, setup, err := plans(set, hw, 3, set.Pools()); err != nil || !plan.Prompt || !setup.Cache || plan.Pools != nil {
		t.Errorf("without a Mac: %+v, %+v, %v", plan, setup, err)
	}
}

func TestPlansForSizes(t *testing.T) {
	set := config.Defaults()
	set.Mac = nil
	set.AddRepo("o/r")
	hw := config.Hardware{CPUs: 14, MemoryMB: 32 << 10}
	without, setup, err := plans(set, hw, 3, set.Pools())
	if !setup.KeepRunner {
		t.Error("GitHub's runner is not kept current")
	}
	off := set
	off.Updates = config.UpdatesOff // of the program only
	if _, s, err := plans(off, hw, 3, set.Pools()); err != nil || !s.KeepRunner {
		t.Error("it depends on the program's own updates", err)
	}
	if err := off.Set("runner_updates", "off"); err != nil {
		t.Fatal(err)
	}
	if _, s, err := plans(off, hw, 3, set.Pools()); err != nil || s.KeepRunner {
		t.Error("it cannot be turned off", err)
	}
	if err != nil || without.Pools != nil || without.KeepRoom || len(without.Targets) != 1 || setup.Pools != nil {
		t.Errorf("who has no sizes got something new: %+v %+v %v", without, setup, err)
	}
	// Its registration may still be there, and must not be taken for the usual one.
	if o := without.Named("large"); o.Name != set.PoolName("large") || o.Name == without.Options.Name {
		t.Errorf("a removed size is registered as %+v", o)
	}
	if err := set.SetSize("large", config.Size{CPUs: 4, MemoryMB: 8192}); err != nil {
		t.Fatal(err)
	}
	plan, setup, err := plans(set, hw, 3, set.Pools())
	if err != nil || len(plan.Targets) != 2 || !plan.KeepRoom || plan.CPUs != 14 || plan.MemoryMB != 30<<10 {
		t.Errorf("%+v %v", plan, err)
	}
	large := plan.Pools["large"]
	if large.CPUs != 4 || large.MemoryMB != 8192 || large.Options.Label != set.Label+"-large" || setup.MemoryMB != set.JobMemoryMB {
		t.Errorf("%+v %+v", large, setup)
	}
	if usual := plan.Pools[""]; usual.CPUs != set.JobCPUs || usual.Options != without.Options {
		t.Errorf("the usual size changed: %+v", usual)
	}
}

func TestThePlanKnowsAllowedPublicRepos(t *testing.T) {
	set := config.Defaults()
	set.Repos = []string{"o/a", "o/b"}
	set.AllowPublic("o/b", 7)
	plan, _, err := plans(set, config.Hardware{CPUs: 4, MemoryMB: 8192}, 1, set.Pools())
	if err != nil || len(plan.Public) != 1 || plan.Public["o/b"] != 7 {
		t.Errorf("%v %v", plan.Public, err)
	}
}
