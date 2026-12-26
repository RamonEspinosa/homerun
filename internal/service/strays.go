package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/dispatch"
	"github.com/RamonEspinosa/homerun/internal/githubapi"
)

const (
	strayEvery = 5 * time.Minute
	strayAge   = 10 * time.Minute
)

// strays notices jobs that wait at GitHub although this machine has been free:
// GitHub sometimes stops offering a job after cancelling its assignment. It
// needs "Actions: read"; without that, the status says that it cannot look.
type strays struct {
	label func(pool string) string
	next  time.Time
	free  time.Time // since when a slot has been free
	found *findings // of the latest look, filled in the background
}

type findings struct {
	mu    sync.Mutex
	hints []string
}

type answer struct {
	jobs []githubapi.Job
	err  error
}

func (s *strays) hints() []string {
	if s.found == nil {
		return nil
	}
	s.found.mu.Lock()
	defer s.found.mu.Unlock()
	return s.found.hints
}

func (s *strays) look(ctx context.Context, api *githubapi.Client, d *dispatch.Dispatcher, limit int) {
	targets, runners := d.Status()
	now := time.Now()
	if len(runners) >= limit || d.Tight() {
		s.free = time.Time{}
	} else if s.free.IsZero() {
		s.free = now
	}
	if now.Before(s.next) {
		return
	}
	s.next = now.Add(strayEvery)
	found, long, label := &findings{}, !s.free.IsZero() && now.Sub(s.free) > strayAge, s.label
	if s.found != nil {
		found.hints = s.hints()
	}
	s.found = found
	go func() {
		var hints []string
		active := map[string]answer{} // sizes of a repo share it
		for _, ts := range targets {
			t, err := config.ParseID(ts.Name)
			if err != nil || t.IsOrg() || ts.State != "listening" {
				continue
			}
			a, asked := active[t.String()]
			if ts.Public { // not its jobs: strangers could send enough of them to use up the token
				if !asked {
					active[t.String()] = answer{}
					if note := api.ApprovalNote(ctx, t); note != "" {
						hints = append(hints, note)
					}
				}
				continue
			}
			if !asked {
				a.jobs, a.err = api.ActiveJobs(ctx, t)
				active[t.String()] = a
			}
			jobs, err := a.jobs, a.err
			switch {
			case errors.Is(err, githubapi.ErrNoActions):
				hints = append(hints, fmt.Sprintf("%s: %v, so jobs that GitHub leaves behind go unnoticed", t, err))
			case err == nil:
				if n := mixed(jobs, label(t.Pool), now); n > 0 {
					hints = append(hints, fmt.Sprintf("%s: %d waiting job(s) ask for %s together with other labels, so this machine never takes them. Give runs-on that one label only", t, n, label(t.Pool)))
				}
				if !long {
					continue
				}
				if n := left(jobs, label(t.Pool), now); n > 0 {
					hints = append(hints, fmt.Sprintf("%s: %d job(s) have waited over %d minutes while this machine was free. Cancel the run on GitHub, then re-run its failed jobs", t, n, int(strayAge.Minutes())))
				}
			}
		}
		found.mu.Lock()
		defer found.mu.Unlock()
		found.hints = hints
	}()
}

func left(jobs []githubapi.Job, label string, now time.Time) int {
	n := 0
	for _, j := range jobs {
		if j.Status == "queued" && len(j.Labels) == 1 && strings.EqualFold(j.Labels[0], label) && now.Sub(j.Created) > strayAge {
			n++
		}
	}
	return n
}

// mixed counts jobs that ask for the label together with others. Neither way of
// finding jobs takes them, because runners have this one label only.
func mixed(jobs []githubapi.Job, label string, now time.Time) int {
	n := 0
	for _, j := range jobs {
		has := slices.ContainsFunc(j.Labels, func(l string) bool { return strings.EqualFold(l, label) })
		if j.Status == "queued" && len(j.Labels) > 1 && has && now.Sub(j.Created) > strayAge {
			n++
		}
	}
	return n
}
