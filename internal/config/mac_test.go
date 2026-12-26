package config

import (
	"encoding/json"
	"strings"
	"testing"
)

func macSettings() Settings {
	s := Defaults()
	s.Mac = DefaultMac()
	return s
}

func TestMacSettings(t *testing.T) {
	s := macSettings()
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	before := *s.Mac
	for _, kv := range [][2]string{{"macos_label", "macos-26"}, {"macos_label", s.Label}, {"macos_cpus", "1"}, {"macos_memory_mb", "2048"},
		{"macos_image", "xcode"}, {"linux_image", "off"}, {"login", "maybe"}, {"macos_image", "--help"}} {
		if s.Set(kv[0], kv[1]) == nil {
			t.Errorf("%s = %q was accepted", kv[0], kv[1])
		}
	}
	if *s.Mac != before {
		t.Error("a refused value was kept")
	}
	for _, kv := range [][2]string{{"macos_image", "off"}, {"macos_image", "ghcr.io/cirruslabs/macos-tahoe-xcode:26.3"}, {"login", "manual"}} {
		if err := s.Set(kv[0], kv[1]); err != nil {
			t.Error(err)
		}
		if got, err := s.Get(kv[0]); err != nil || got != kv[1] {
			t.Errorf("%s = %q, %v", kv[0], got, err)
		}
	}
	linux := Defaults()
	linux.Mac = nil
	if linux.Set("macos_image", "off") == nil {
		t.Error("a Linux machine took a Mac setting")
	}
}

// Jobs on a Mac keep nothing, so a setting for it would promise too much.
func TestAMacHasNoCacheSetting(t *testing.T) {
	s := macSettings()
	if s.Caches() || s.Set("cache", CacheOff) == nil {
		t.Error("a Mac has caches")
	}
	for _, k := range keysOnMac([]Key{{Name: "label"}, {Name: "cache"}}) {
		if k.Name == "cache" {
			t.Error("the setting is listed")
		}
		if _, err := s.Get(k.Name); err != nil {
			t.Error(err)
		}
	}
	s.Mac = nil
	if !s.Caches() || s.Set("cache", CacheOff) != nil || s.Caches() {
		t.Error("elsewhere the setting decides")
	}
}

// An older version refuses unknown settings, so Linux machines must not get any.
func TestLinuxSettingsHaveNoMacPart(t *testing.T) {
	s := Defaults()
	s.Mac = nil
	if raw, _ := json.Marshal(s); strings.Contains(string(raw), "mac\"") {
		t.Errorf("%s", raw)
	}
}

func TestPools(t *testing.T) {
	s := macSettings()
	if len(s.Pools()) != 2 || s.PoolLabel(PoolMacOS) != "ci-macos-arm64" || s.PoolLabel("") != s.Label {
		t.Error("a Mac takes macOS and Linux jobs, each with its label")
	}
	if a, b := s.PoolName(""), s.PoolName(PoolMacOS); strings.HasPrefix(a, b+"-") || strings.HasPrefix(b, a+"-") {
		t.Errorf("%s and %s cannot be told apart", a, b)
	}
	s.Mac.Image = ImageOff
	if len(s.Pools()) != 1 {
		t.Error("macOS jobs are off")
	}
	id := Target{Owner: "o", Repo: "r", Pool: PoolMacOS}
	if got, err := ParseID(id.ID()); err != nil || got != id || got.String() != "o/r" || got.URL() != "https://github.com/o/r" {
		t.Errorf("%+v, %v", got, err)
	}
	for _, bad := range []string{"o/r@", "o/r@linux", "o/r@macos@macos"} {
		if _, err := ParseID(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	if _, err := ParseTarget("o/r@macos"); err == nil {
		t.Error("a user can type a pool")
	}
}
