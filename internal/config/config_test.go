package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestJobLimit(t *testing.T) {
	cases := []struct{ cpus, mem, max, want int }{
		{4, 8106, 0, 1},     // Raspberry Pi 5, 8 GB: memory is the tighter limit
		{16, 65536, 0, 8},   // CPU is the tighter limit
		{16, 16384, 0, 4},   // memory again
		{1, 1024, 0, 1},     // never zero
		{4, 8106, 3, 3},     // an explicit setting wins
		{96, 393216, 0, 30}, // a large server: no more than there are places for VMs
		{96, 393216, 500, 30},
	}
	for _, c := range cases {
		s := Defaults()
		s.MaxJobs = c.max
		if got := s.JobLimit(Hardware{c.cpus, c.mem}); got != c.want {
			t.Errorf("%+v: got %d", c, got)
		}
	}
}

func TestSaveLoad(t *testing.T) {
	p := Paths{ConfigDir: filepath.Join(t.TempDir(), "new")}
	s := Defaults()
	s.AddRepo("Some-Org")
	s.AddRepo("a/b")
	if s.AddRepo("A/B") {
		t.Error("added the same repo twice")
	}
	if err := s.Set("max_jobs", "3"); err != nil {
		t.Fatal(err)
	}
	if err := Save(p, s); err != nil {
		t.Fatal(err)
	}
	got, err := Load(p)
	if err != nil || got.MaxJobs != 3 || len(got.Repos) != 2 || got.Machine != s.Machine {
		t.Fatalf("got %+v, %v", got, err)
	}
	for path, want := range map[string]os.FileMode{p.ConfigDir: 0o700, p.SettingsFile(): 0o600} {
		if fi, _ := os.Stat(path); fi.Mode().Perm() != want {
			t.Errorf("%s has mode %o", path, fi.Mode().Perm())
		}
	}
	if got.RemoveRepo("A/B") != "a/b" || got.RemoveRepo("x/y") != "" {
		t.Error("RemoveRepo")
	}
	_ = os.WriteFile(p.SettingsFile(), []byte(`{"machine":"abcd","typo":1}`), 0o600)
	if _, err := Load(p); err == nil || !strings.Contains(err.Error(), "typo") {
		t.Errorf("unknown field accepted: %v", err)
	}
}

// Settings of a version that did not know caches keep their meaning.
func TestCacheSetting(t *testing.T) {
	p := Paths{ConfigDir: t.TempDir()}
	_ = os.WriteFile(p.SettingsFile(), []byte(`{"machine":"abcd"}`), 0o600)
	s, err := Load(p)
	if err != nil || s.Cache != CacheAuto {
		t.Fatalf("%+v, %v", s, err)
	}
	s.Mac = nil // a Mac does not have it
	if err := s.Set("cache", "off"); err != nil {
		t.Fatal(err)
	}
	if err := Save(p, s); err != nil {
		t.Fatal(err)
	}
	if s, err = Load(p); err != nil || s.Cache != CacheOff {
		t.Errorf("%+v, %v", s, err)
	}
}

func TestSetRejects(t *testing.T) {
	s := Defaults()
	before := s.Label
	for _, kv := range [][2]string{{"label", "ubuntu-latest"}, {"label", "macos-15"}, {"label", "self-hosted"}, {"label", "a b"},
		{"max_jobs", "0"}, {"max_jobs", "-1"}, {"max_jobs", "x"}, {"cache", "on"}, {"dispatch", "x"}, {"job_memory_mb", "10"}, {"nope", "x"}} {
		if err := s.Set(kv[0], kv[1]); err == nil {
			t.Errorf("%v accepted", kv)
		}
	}
	if s.Label != before {
		t.Error("a rejected value changed the settings")
	}
	for _, k := range Keys {
		if _, err := s.Get(k.Name); err != nil {
			t.Error(err)
		}
	}
}

func TestParseTarget(t *testing.T) {
	for in, want := range map[string]string{
		"a/b": "a/b", "org": "org", "https://github.com/a/b.git": "a/b", "git@github.com:a/b.git": "a/b", " a/b/ ": "a/b", "org/": "org",
	} {
		if got, err := ParseTarget(in); err != nil || got.String() != want {
			t.Errorf("%q: %v, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "/", "/b", "a/b/c", "a b", "a/..", "https://evil.example/a/b"} {
		if got, err := ParseTarget(in); err == nil {
			t.Errorf("%q accepted as %v", in, got)
		}
	}
}

func TestParseMeminfo(t *testing.T) {
	if n, err := parseMeminfo("MemTotal:        8300544 kB\nMemFree: 1 kB\n"); err != nil || n != 8106 {
		t.Errorf("%d %v", n, err)
	}
	if _, err := parseMeminfo("x"); err == nil {
		t.Error("no error")
	}
}

// Earlier versions wrote a setting "mode". Their files keep working, and lose it
// with the next change. Those versions read a file without it as "fresh".
func TestModeOfEarlierVersionsIsIgnored(t *testing.T) {
	for _, mode := range []string{`"mode":"fresh",`, `"mode":"persistent",`, ``} {
		p := Paths{ConfigDir: t.TempDir()}
		_ = os.WriteFile(p.SettingsFile(), []byte(`{"machine":"abcd",`+mode+`"max_jobs":3,"repos":["a/b"]}`), 0o600)
		s, err := Load(p)
		if err != nil || s.Machine != "abcd" || s.MaxJobs != 3 || len(s.Repos) != 1 || s.Cache != CacheAuto {
			t.Fatalf("%s %+v, %v", mode, s, err)
		}
		if err := s.Set("mode", "fresh"); err == nil || !strings.Contains(err.Error(), "every job starts fresh") {
			t.Error(err)
		}
		if err := Save(p, s); err != nil {
			t.Fatal(err)
		}
		if raw, _ := os.ReadFile(p.SettingsFile()); strings.Contains(string(raw), "mode") {
			t.Errorf("written again: %s", raw)
		}
	}
}
