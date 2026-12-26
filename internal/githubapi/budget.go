package githubapi

import (
	"context"
	"fmt"
	"strings"
	"time"
)

type seenRepo struct {
	id     int64
	public bool
	at     time.Time
}

func (c *Client) known(repo string) seenRepo {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.repos[strings.ToLower(repo)]
}

// mostPublicLooks is how many requests an hour go into looking at the jobs of one public
// repo. Such looks cost more the more jobs there are, strangers send them, and GitHub
// counts the requests for all repos together: 5000 an hour. A private repo has no such
// limit: only people with access send its jobs, and polling finds none without asking.
const mostPublicLooks = 500

type spent struct {
	since time.Time
	n     int
}

// BudgetError means that a public repo has used up its looks. The others go on.
type BudgetError struct {
	Repo string
	Wait time.Duration
}

func (e *BudgetError) Error() string {
	return fmt.Sprintf("%s has too many jobs to look at them all: enough questions about it for %s", e.Repo, e.Wait.Round(time.Minute))
}

// spend takes one request from a public repo's part, or refuses it.
func (c *Client) spend(repo string) error {
	if !c.known(repo).public {
		return nil
	}
	key := strings.ToLower(repo)
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.spent[key]
	if s == nil || time.Since(s.since) >= time.Hour {
		s = &spent{since: time.Now()}
		c.spent[key] = s
	}
	if s.n >= mostPublicLooks {
		return &BudgetError{repo, time.Hour - time.Since(s.since)}
	}
	s.n++
	return nil
}

// look is getCached within a public repo's part. GitHub does not count unchanged answers.
func (c *Client) look(ctx context.Context, repo, path string, out any) error {
	if err := c.spend(repo); err != nil {
		return err
	}
	free, err := c.getCached(ctx, path, out)
	if free {
		c.mu.Lock()
		if s := c.spent[strings.ToLower(repo)]; s != nil && s.n > 0 {
			s.n--
		}
		c.mu.Unlock()
	}
	return err
}
