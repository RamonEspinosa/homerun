package service

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/RamonEspinosa/homerun/internal/githubapi"
)

const (
	tokenEvery = 5 * time.Minute
	tokenAgain = 30 * time.Second // after a refusal: one alone may be a fault at GitHub
)

// tokenCheck notices that GitHub no longer accepts the credential. An open session
// goes on for up to an hour without it, so the repos look fine for that long. Only
// the main loop uses this.
type tokenCheck struct {
	every, again time.Duration
	next         time.Time
	asking       bool
	answers      chan error // of the question under way
	misses       int        // refusals in a row
	refused      bool
}

func newTokenCheck() *tokenCheck {
	return &tokenCheck{every: tokenEvery, again: tokenAgain, answers: make(chan error, 1)}
}

// look asks GitHub in the background if it is time, and takes in the last answer.
func (c *tokenCheck) look(ctx context.Context, api *githubapi.Client, log *slog.Logger) {
	select {
	case err := <-c.answers:
		c.asking = false
		c.note(err, log)
	default:
	}
	if c.asking || time.Now().Before(c.next) {
		return
	}
	c.asking = true
	go func() { c.answers <- api.CheckCredential(ctx) }()
}

func (c *tokenCheck) note(err error, log *slog.Logger) {
	c.next = time.Now().Add(c.every)
	switch {
	case err == nil:
		c.misses, c.refused = 0, false
	case githubapi.StatusOf(err) == http.StatusUnauthorized:
		if c.misses++; c.misses == 1 {
			c.next = time.Now().Add(c.again)
		} else if !c.refused {
			c.refused = true
			log.Error("GitHub no longer accepts the credential, so no new jobs will come", "error", err)
		}
	} // else GitHub was not reached, which says nothing about the credential
}
