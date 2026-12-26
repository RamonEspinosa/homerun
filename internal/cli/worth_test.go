package cli

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/dispatch"
)

func ranFor(d time.Duration) dispatch.JobRecord {
	at := time.Date(2026, 12, 24, 14, 5, 0, 0, time.UTC)
	return dispatch.JobRecord{Runner: "m", Target: "o/r", Repo: "o/r", Noted: at, Began: at, Ended: at.Add(d), Private: true}
}

func TestWhatJobsWouldCostOnGitHub(t *testing.T) {
	public, unknown, macOS, large := ranFor(time.Hour), ranFor(time.Hour), ranFor(time.Minute), ranFor(time.Minute)
	public.Private = false
	unknown.Ended = time.Time{}
	macOS.Target = "o/r@macos"
	large.Target = "o/r@large"
	for name, c := range map[string]struct {
		jobs []dispatch.JobRecord
		arch string
		want string
	}{
		"100 jobs":            {slices.Repeat([]dispatch.JobRecord{ranFor(4 * time.Minute)}, 100), "amd64", "Last 100 jobs of private repos: 400 minutes, worth about $2.40 at GitHub's price."},
		"on ARM":              {slices.Repeat([]dispatch.JobRecord{ranFor(4 * time.Minute)}, 100), "arm64", "Last 100 jobs of private repos: 400 minutes, worth about $2.00 at GitHub's price."},
		"each job is rounded": {[]dispatch.JobRecord{ranFor(time.Second), ranFor(time.Minute), ranFor(time.Minute + 1)}, "amd64", "Last 3 jobs of private repos: 4 minutes, worth about $0.02 at GitHub's price."},
		"one job":             {[]dispatch.JobRecord{ranFor(time.Second)}, "arm64", "Last job of a private repo: 1 minute, worth about $0.01 at GitHub's price."},
		"public and unknown":  {[]dispatch.JobRecord{public, ranFor(10 * time.Minute), unknown}, "amd64", "Last job of a private repo: 10 minutes, worth about $0.06 at GitHub's price."},
		"macOS and a size":    {[]dispatch.JobRecord{macOS, large}, "arm64", "Last 2 jobs of private repos: 2 minutes, worth about $0.07 at GitHub's price."},
		"more than a dollar":  {[]dispatch.JobRecord{ranFor(2001 * time.Minute)}, "amd64", "Last job of a private repo: 2001 minutes, worth about $12.01 at GitHub's price."},
		"none that counts":    {[]dispatch.JobRecord{public, unknown}, "amd64", ""},
		"no job":              {nil, "amd64", ""},
	} {
		if got := worth(c.jobs, c.arch); got != c.want {
			t.Errorf("%s:\ngot  %s\nwant %s", name, got, c.want)
		}
	}
}

func TestJobsShowsWhatAllOfThemAreWorth(t *testing.T) {
	m := fresh(t)
	save := func(jobs ...dispatch.JobRecord) {
		t.Helper()
		if err := config.WriteJSON(dispatch.JobsFile(m.paths.StateFile()), jobs); err != nil {
			t.Fatal(err)
		}
	}
	save(ranFor(time.Second), ranFor(time.Minute), ranFor(61*time.Second))
	for _, args := range [][]string{{"jobs"}, {"jobs", "--last", "1"}} {
		out, err := m.run("", args...)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(out), "\n")
		if last := lines[len(lines)-1]; !strings.HasPrefix(last, "Last 3 jobs of private repos: 4 minutes, worth about $0.02") {
			t.Errorf("%v:\n%s", args, out)
		}
	}

	out, err := m.run("", "jobs", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var got []map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil || len(got) != 3 {
		t.Fatalf("%v:\n%s", err, out)
	}
	if _, there := got[0]["private"]; there {
		t.Errorf("the format has changed:\n%s", out)
	}

	public := ranFor(time.Minute)
	public.Private = false
	save(public)
	if out, _ = m.run("", "jobs"); strings.Contains(out, "worth") {
		t.Error(out)
	}
}
