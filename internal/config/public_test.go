package config

import (
	"maps"
	"os"
	"strings"
	"testing"
)

func TestAllowedPublicRepos(t *testing.T) {
	p := Paths{ConfigDir: t.TempDir(), StateDir: t.TempDir()}
	s := Defaults()
	s.Repos = []string{"o/A", "o/b", "org"}
	s.AllowPublic("O/A", 1)
	s.AllowPublic("o/a", 7)
	s.AllowPublic("o/gone", 2)
	s.AllowPublic("org", 3)
	load := func(want map[string]int64) Settings {
		t.Helper()
		got, err := Load(p)
		if err != nil || !maps.Equal(got.Public, want) {
			t.Fatalf("%v %v, not %v", got.Public, err, want)
		}
		return got
	}
	save := func(s Settings) {
		t.Helper()
		if err := Save(p, s); err != nil {
			t.Fatal(err)
		}
	}
	save(s)
	s = load(map[string]int64{"o/a": 7}) // neither one that is not listed, nor an organization
	if s.PublicID("O/a") != 7 || s.PublicID("o/b") != 0 {
		t.Error("wrong repo")
	}
	raw, err := os.ReadFile(p.SettingsFile())
	if err != nil || strings.Contains(strings.ToLower(string(raw)), "public") {
		t.Errorf("a version from before refuses this file: %s %v", raw, err)
	}

	// It became private: what was said about this very repo ends.
	if ended, err := EndPublic(p, "o/a", 8); ended || err != nil {
		t.Errorf("ended what was said about another repo: %v", err)
	}
	if ended, err := EndPublic(p, "O/a", 7); !ended || err != nil {
		t.Errorf("not ended: %v", err)
	}
	load(map[string]int64{})

	// A version from before removes the repo, and does not know the other file.
	save(s)
	old := strings.Replace(string(raw), `"o/A",`, "", 1)
	if err := os.WriteFile(p.SettingsFile(), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	s = load(map[string]int64{})
	s.AddRepo("o/a")
	save(s)
	load(map[string]int64{})
}

// A damaged list allows nothing. Everything else works, and saving repairs it.
func TestADamagedListOfPublicRepos(t *testing.T) {
	p := Paths{ConfigDir: t.TempDir(), StateDir: t.TempDir()}
	s := Defaults()
	s.Repos = []string{"o/a", "o/private"}
	s.AllowPublic("o/a", 7)
	if err := Save(p, s); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"{", `{"repos":["o/a"]}`, `{"repos":{"o/a":"7"}}`} {
		if err := os.WriteFile(p.PublicFile(), []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := Load(p)
		if err != nil || len(got.Repos) != 2 || got.PublicID("o/a") != 0 || !strings.Contains(got.PublicProblem, "public.json") {
			t.Errorf("%s: %+v %v", bad, got, err)
		}
		if err := Save(p, got); err != nil {
			t.Error(err)
		}
		if got, err = Load(p); err != nil || got.PublicProblem != "" {
			t.Errorf("%s: not repaired: %v", bad, err)
		}
	}
}
