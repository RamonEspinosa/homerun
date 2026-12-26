package cli

import (
	"runtime"
	"strings"
	"testing"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/service"
)

func TestSizeCommand(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("a Mac has no sizes yet")
	}
	m := configured(t, "o/r")
	s, _ := config.Load(m.paths)
	out, err := m.run("", "size", "set", "large", "1", "4096")
	if err != nil {
		t.Fatal(err, out)
	}
	m.want(out, "for jobs with the label "+s.Label+"-large")
	m.want(out, "runs-on: ${{ vars.CI_RUNNER_LARGE || 'ubuntu-latest' }}")
	m.want(out, "at once, if they are small")

	for _, bad := range [][]string{{"large", "100000", "4096"}, {"large", "1", "900000000"}, {"large", "one", "4096"}, {"macos", "1", "4096"}, {"large", "1", "4"}} {
		if out, err := m.run("", append([]string{"size", "set"}, bad...)...); err == nil {
			t.Errorf("%v was accepted: %s", bad, out)
		}
	}
	if s, err = config.Load(m.paths); err != nil || s.Sizes["large"] != (config.Size{CPUs: 1, MemoryMB: 4096}) || len(s.Sizes) != 1 {
		t.Errorf("%+v %v", s.Sizes, err)
	}
	out, _ = m.run("", "size")
	m.want(out, s.Label+"-large  1 CPUs, 4096 MB")
	m.want(out, "the usual size")

	// Someone who had to run one job at a time would wonder.
	out, _ = m.run("", "config", "max_jobs", "1")
	out, _ = m.run("", "size", "set", "large", "1", "4097")
	m.want(out, "max_jobs is 1")
	out, _ = m.run("", "config", "label", "mine")
	m.want(out, "CI_RUNNER_LARGE to mine-large")

	var status strings.Builder
	s, _ = config.Load(m.paths)
	printStatus(&ui{out: &status}, s, service.Status{Limit: 1}, true)
	m.want(status.String(), "labels mine and mine-large")
	m.want(status.String(), "max_jobs is 1")

	if out, err = m.run("", "size", "remove", "large", "small"); err == nil {
		t.Error(out)
	}
	if s, _ = config.Load(m.paths); len(s.Sizes) != 1 {
		t.Error("a failed command removed a size")
	}
	out, err = m.run("", "size", "remove", "large")
	if s, _ = config.Load(m.paths); err != nil || len(s.Sizes) != 0 {
		t.Errorf("%v %v", s.Sizes, err)
	}
	m.want(out, "jobs that wait for mine-large")
}
