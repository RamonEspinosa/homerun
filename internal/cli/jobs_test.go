package cli

import (
	"strings"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/dispatch"
)

func TestJobsAreListed(t *testing.T) {
	m := fresh(t)
	out, err := m.run("", "jobs")
	if err != nil {
		t.Fatal(err)
	}
	m.want(out, "No job is remembered yet")
	if out, _ = m.run("", "jobs", "--json"); strings.TrimSpace(out) != "[]" {
		t.Error(out)
	}
	at := time.Date(2026, 12, 24, 14, 5, 0, 0, time.Local)
	jobs := []dispatch.JobRecord{
		{Runner: "a", Noted: at.Add(time.Hour), Repo: "o/first", Result: "canceled"},
		{Runner: "b", Noted: at, Repo: "o/r", Job: "web", Run: 7, Queued: at.Add(-3 * time.Second), Began: at, Ended: at.Add(36 * time.Second), Result: "succeeded", Cache: "used"},
		{Runner: "c", Noted: at, Repo: "o/r", Job: "android", Run: 8, Queued: at.Add(-3 * time.Second), Began: at, Cache: "empty", Reason: dispatch.Reason{Why: "this machine ran out of memory"}},
	}
	if err := config.WriteJSON(dispatch.JobsFile(m.paths.StateFile()), jobs); err != nil {
		t.Fatal(err)
	}
	if out, err = m.run("", "jobs"); err != nil {
		t.Fatal(err)
	}
	t.Log("\n" + out)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 4 {
		t.Fatalf("%d lines", len(lines))
	}
	for n, want := range []string{
		"STARTED REPO JOB WAITED RAN RESULT CACHE",
		"24 Dec 14:05 o/r android 3s unknown unknown empty ended early: this machine ran out of memory",
		"24 Dec 14:05 o/r web 3s 36s succeeded used",
		"before 24 Dec 15:05 o/first unknown unknown unknown canceled unknown",
	} {
		if got := strings.Join(strings.Fields(lines[n]), " "); got != want {
			t.Errorf("got  %s\nwant %s", got, want)
		}
	}
	jobs = append(jobs, dispatch.JobRecord{Runner: "d", Repo: "o/r", Job: "unsure", Reason: dispatch.Reason{Why: "no memory", Killed: at}})
	if err := config.WriteJSON(dispatch.JobsFile(m.paths.StateFile()), jobs); err != nil {
		t.Fatal(err)
	}
	out, _ = m.run("", "jobs")
	m.want(out, "ended early: probably: no memory")
	m.want(out, "ended early: this machine")
	jobs = jobs[:3]
	if err := config.WriteJSON(dispatch.JobsFile(m.paths.StateFile()), jobs); err != nil {
		t.Fatal(err)
	}
	if out, _ = m.run("", "jobs", "-n", "1"); !strings.Contains(out, "android") || strings.Contains(out, "web") {
		t.Error(out)
	}
}

func TestADamagedListOfJobsIsNoFailure(t *testing.T) {
	m := fresh(t)
	if err := config.WriteFile(dispatch.JobsFile(m.paths.StateFile()), []byte("{damaged")); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"jobs"}, {"jobs", "--json"}} {
		out, err := m.run("", args...)
		if err != nil {
			t.Errorf("%v: %v", args, err)
		}
		m.want(out, "cannot read the list of recent jobs")
		m.want(out, "starts a new one")
	}
}
