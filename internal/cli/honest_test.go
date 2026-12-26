package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/RamonEspinosa/homerun/internal/config"
)

func configured(t *testing.T, repos ...string) machine {
	m := fresh(t)
	s := config.Defaults()
	s.Repos = append(s.Repos, repos...)
	if err := config.Save(m.paths, s); err != nil {
		t.Fatal(err)
	}
	return m
}

// A bad cache must not stay in use behind an "ok" for a mistyped repo.
func TestClearingAMistypedRepoIsNotASuccess(t *testing.T) {
	m := configured(t, "o/app", "org")
	oldHas, oldClear := hasCaches, clearCaches
	t.Cleanup(func() { hasCaches, clearCaches = oldHas, oldClear })
	var asked []string
	hasCaches = func(_ config.Paths, repo string) bool { return repo == "o/full" }
	clearCaches = func(_ config.Paths, repo string) (bool, error) { asked = append(asked, repo); return true, nil }
	for _, c := range []struct {
		arg, says string
		fails     bool
	}{
		{"o/ap", "nothing was deleted", true},
		{"o/full", "ok   Cleared", false}, // not listed any more, but its cache is there
		{"O/app", "there was no cache", false},
		{"org/any", "there was no cache", false},
		{"--all", "there was no cache", false},
	} {
		out, err := m.run("", "cache", "clear", c.arg)
		if (err != nil) != c.fails || !strings.Contains(out, c.says) {
			t.Errorf("%s: %v\n%s", c.arg, err, out)
		}
	}
	if len(asked) != 5 { // whatever was found: a job may leave a cache right then
		t.Errorf("cleared only %q", asked)
	}
}

func TestSizesThatThisMachineLacksAreRefused(t *testing.T) {
	m := configured(t)
	for _, set := range []string{"job_cpus=100000", "job_memory_mb=900000000"} {
		k, v, _ := strings.Cut(set, "=")
		out, err := m.run("", "config", k, v)
		if err == nil {
			t.Errorf("accepted: %s", out)
		}
		m.want(out, "this machine has")
		out, err = m.run(good+"\n", "setup", "--no-system", "--token-stdin", "--set", set)
		if err == nil {
			t.Errorf("setup accepted: %s", out)
		}
		m.want(out, "this machine has")
	}
	s, err := config.Load(m.paths)
	if err != nil || s.JobCPUs != 2 || s.JobMemoryMB != 3072 {
		t.Errorf("%+v %v", s, err)
	}
	// A disk that moved to a smaller machine, or an earlier version, may have such settings.
	s.JobCPUs = 100000
	if err := config.Save(m.paths, s); err != nil {
		t.Fatal(err)
	}
	if out, err := m.run("", "config", "max_jobs", "2"); err != nil {
		t.Errorf("an unrelated change is refused: %s", out)
	}
	out, err := m.run("", "config", "job_cpus", fmt.Sprint(runtime.NumCPU()))
	if err != nil {
		t.Error(out)
	}
	m.want(out, "at most 2 jobs at once")
}

func TestPollingSaysThatItHasNoCaches(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("no caches there anyway")
	}
	const note = "polling"
	m := fresh(t)
	_, _ = m.run("", "setup", "--no-system", "--token-file", m.file, "--repo", "o/second")
	out, err := m.run("", "config", "dispatch", "polling")
	if err != nil {
		t.Error(out)
	}
	m.want(out, "note Cache")
	out, _ = m.run("", "config", "cache", "off")
	if strings.Contains(out, note) {
		t.Error(out)
	}
	out, _ = m.run("", "config", "cache", "auto")
	m.want(out, note)
	out, _ = m.run("", "config", "dispatch", "scaleset")
	if strings.Contains(out, note) {
		t.Error(out)
	}
}

func TestANewLabelNeedsAChangeAtGitHub(t *testing.T) {
	m := configured(t)
	old, _ := m.run("", "config", "label")
	out, err := m.run("", "config", "label", "new-label")
	if err != nil {
		t.Error(out)
	}
	m.want(out, "CI_RUNNER")
	m.want(out, strings.TrimSpace(old))
	if out, _ = m.run("", "config", "label", "new-label"); strings.Contains(out, "CI_RUNNER") {
		t.Errorf("nothing changed: %s", out)
	}
}

// Someone with a broken settings file must still get rid of a bad cache.
func TestClearingWorksWithoutValidSettings(t *testing.T) {
	m := configured(t)
	if err := os.WriteFile(filepath.Join(m.paths.ConfigDir, "settings.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldHas, oldClear := hasCaches, clearCaches
	t.Cleanup(func() { hasCaches, clearCaches = oldHas, oldClear })
	cleared := ""
	hasCaches = func(_ config.Paths, repo string) bool { return repo != "o/ap" }
	clearCaches = func(_ config.Paths, repo string) (bool, error) { cleared += "[" + repo + "]"; return true, nil }
	for _, arg := range []string{"--all", "o/app"} {
		if out, err := m.run("", "cache", "clear", arg); err != nil || !strings.Contains(out, "ok   Cleared") {
			t.Errorf("%s: %v\n%s", arg, err, out)
		}
	}
	out, err := m.run("", "cache", "clear", "o/ap")
	if err == nil {
		t.Errorf("a name that nobody knows: %s", out)
	}
	m.want(out, "not valid")
	if cleared != "[][o/app][o/ap]" {
		t.Error(cleared)
	}
}
