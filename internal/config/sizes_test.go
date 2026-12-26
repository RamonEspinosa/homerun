package config

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
)

// An update that fails is taken back. Versions without sizes may refuse the setting,
// so nobody gets it by itself.
func TestOnlyWhoAsksForSizesHasThem(t *testing.T) {
	p := Paths{ConfigDir: t.TempDir()}
	s := Defaults()
	s.Mac = nil
	for _, size := range []bool{false, true, false} {
		if size {
			if err := s.SetSize("large", Size{4, 8192}); err != nil {
				t.Fatal(err)
			}
		} else {
			s.RemoveSize("large")
		}
		if err := Save(p, s); err != nil {
			t.Fatal(err)
		}
		raw, _ := os.ReadFile(p.SettingsFile())
		if strings.Contains(string(raw), "sizes") != size {
			t.Errorf("with a size: %v\n%s", size, raw)
		}
		if got, err := Load(p); err != nil || (got.Sizes["large"] == Size{4, 8192}) != size {
			t.Errorf("%+v %v", got, err)
		}
	}
}

func TestSizes(t *testing.T) {
	s := Defaults()
	s.Mac = nil
	before, _ := json.Marshal(s)
	for name, size := range map[string]Size{"": {4, 8192}, "macos": {4, 8192}, "linux": {4, 8192}, "x-l": {4, 8192}, "Large": {4, 8192}, "xl2": {4, 8192}, "o@a": {4, 8192}, "cpu": {0, 8192}, "mem": {1, 512}} {
		if s.SetSize(name, size) == nil {
			t.Errorf("%q %v was accepted", name, size)
		}
	}
	if after, _ := json.Marshal(s); string(after) != string(before) {
		t.Errorf("a refused size was kept: %s", after)
	}
	if s.SetSize("large", Size{4, 8192}) != nil || s.SetSize("tiny", Size{1, 1024}) != nil {
		t.Fatal("refused")
	}
	if got := s.Pools(); !slices.Equal(got, []string{"", "large", "tiny"}) {
		t.Errorf("%q", got)
	}
	if got := s.Labels(); got[0] != s.Label || got[1] != s.Label+"-large" {
		t.Errorf("%q", got)
	}
	// Runners are told apart by how their names begin.
	for _, a := range s.Pools() {
		for _, b := range append(s.Pools(), PoolMacOS) {
			if a != b && strings.HasPrefix(s.PoolName(a)+"-x", s.PoolName(b)+"-") {
				t.Errorf("%s and %s cannot be told apart", s.PoolName(a), s.PoolName(b))
			}
		}
		id := Target{Owner: "o", Repo: "r", Pool: a}
		if got, err := ParseID(id.ID()); err != nil || got != id {
			t.Errorf("%+v %v", got, err)
		}
	}
	// A registration must be found again after its size was removed.
	name, label := s.PoolName("large"), s.PoolLabel("large")
	if copied := s; !copied.RemoveSize("large") || copied.PoolName("large") != name || copied.PoolLabel("large") != label || s.Sizes["large"].CPUs != 4 {
		t.Error("the removed size lost its name, or a copy shares the sizes")
	}
	hw := Hardware{CPUs: 14, MemoryMB: 31 << 10}
	if n := s.JobLimit(hw); n != 14 { // tiny ones
		t.Errorf("limit %d", n)
	}
	if s.MaxJobs = 2; s.JobLimit(hw) != 2 || s.Counted() == "" {
		t.Error("a fixed max_jobs is not kept or not mentioned")
	}
	if hw.Has(Size{15, 1024}) == nil || hw.Has(Size{1, 32 << 10}) == nil || hw.Has(Size{14, 31 << 10}) != nil {
		t.Error("a job is larger than the machine")
	}
	// Together they must not give a label of GitHub's own runners, or of all others.
	for _, x := range [][2]string{{"ubuntu", "latest"}, {"Windows", "latest"}, {"self", "hosted"}} {
		g := Defaults()
		g.Mac, g.Label = nil, x[0]
		if err := g.SetSize(x[1], Size{4, 8192}); err == nil {
			t.Errorf("the label %s was accepted", g.PoolLabel(x[1]))
		}
		g = Defaults()
		g.Mac = nil
		if err := g.SetSize(x[1], Size{4, 8192}); err != nil {
			t.Error(err)
		} else if g.Set("label", x[0]) == nil {
			t.Errorf("the label %s was accepted later", g.PoolLabel(x[1]))
		}
	}
	s.Mac = DefaultMac()
	if s.Validate() == nil {
		t.Error("a Mac took sizes")
	}
}
