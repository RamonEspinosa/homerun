package cli

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/dispatch"
	"github.com/RamonEspinosa/homerun/internal/service"
)

func TestStatusNamesCachesThatAreTooLarge(t *testing.T) {
	var out bytes.Buffer
	const text = `o/r, job "image": too large to be kept`
	printStatus(&ui{out: &out}, config.Defaults(), service.Status{Refused: []string{text}}, true)
	if !strings.Contains(out.String(), text) {
		t.Error(out.String())
	}
}

// A service that hangs, such as on a dead drive, still counts as running.
func TestStatusSaysWhenTheServiceIsSilent(t *testing.T) {
	for old, silent := range map[time.Duration]bool{time.Minute: false, 10 * time.Minute: true} {
		var out bytes.Buffer
		printStatus(&ui{out: &out}, config.Defaults(), service.Status{Updated: time.Now().Add(-old)}, true)
		if strings.Contains(out.String(), "no news for 10m") != silent {
			t.Errorf("after %v: %s", old, out.String())
		}
	}
}

func TestStatusSeesADeadDriveBeforeTheService(t *testing.T) {
	var out bytes.Buffer
	var st service.Status
	noteStorage(&st, errors.New("the drive was unplugged"))
	printStatus(&ui{out: &out}, config.Defaults(), st, true)
	if !strings.Contains(out.String(), "the drive was unplugged") {
		t.Error(out.String())
	}
}

// More jobs than the network has places for are not refused, so say what happens.
func TestTooManyJobsAreMentioned(t *testing.T) {
	const note = "max_jobs is 40, but homerun runs at most 30 jobs at once"
	m := fresh(t)
	if err := config.Save(m.paths, config.Defaults()); err != nil {
		t.Fatal(err)
	}
	for value, capped := range map[string]bool{"auto": false, "30": false, "40": true} {
		out, err := m.run("", "config", "max_jobs", value)
		if err != nil || strings.Contains(out, note) != capped {
			t.Errorf("config max_jobs %s: %v\n%s", value, err, out)
		}
		s, err := config.Load(m.paths)
		if err != nil {
			t.Fatal(err)
		}
		var status bytes.Buffer
		printStatus(&ui{out: &status}, s, service.Status{Limit: 30}, true)
		if strings.Contains(status.String(), note) != capped {
			t.Errorf("status with max_jobs %s:\n%s", value, status.String())
		}
	}
	out, _ := m.run(good+"\n", "setup", "--no-system", "--token-stdin", "--set", "max_jobs=40")
	m.want(out, "30 jobs at a time")
	m.want(out, note)
}

func TestStatusSaysOnceThatTheTokenIsRefused(t *testing.T) {
	var out bytes.Buffer
	st := service.Status{TokenRefused: true, TokenExpires: time.Now().Add(time.Hour),
		Targets: []dispatch.TargetStatus{{Name: "o/a", State: "listening"}, {Name: "o/b", Problem: "GitHub answered 401"}}}
	printStatus(&ui{out: &out}, config.Defaults(), st, true)
	text := out.String()
	if strings.Count(text, "homerun login") != 1 || !strings.Contains(text, "FAIL Token") || strings.Contains(text, "ok   Repo") || strings.Contains(text, "401") {
		t.Error(text)
	}
	t.Log("\n" + text)
}
