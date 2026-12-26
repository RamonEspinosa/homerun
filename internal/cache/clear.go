//go:build linux

package cache

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
)

// clearEvery is how often a running service looks for requests. It also looks
// before every use of a cache, so no job starts with one that was to be cleared.
const clearEvery = 2 * time.Second

type clearRequest struct {
	Repo string `json:"repo"` // empty: all
}

// Clear asks the service that owns the caches in dir to delete those of a repo,
// or all for "". It waits a moment, and reports whether that is done. If not, it
// happens before the next job gets a cache.
func Clear(dir, repo string) (done bool, err error) {
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return true, nil // there never were any
	}
	p := filepath.Join(dir, "clear", hash(repo)+".json")
	if err := config.WriteJSON(p, clearRequest{repo}); err != nil {
		return false, err
	}
	for range 50 {
		if !exists(p) {
			return true, nil
		}
		time.Sleep(clearEvery / 25)
	}
	return false, nil
}

// Found reports whether the caches in dir hold anything of a repo, or of any for
// "": what is kept, a refusal, or what a running job may leave.
func Found(dir, repo string) bool {
	folder := "*"
	if repo != "" {
		folder = hash(strings.ToLower(repo))
	}
	if kept, _ := filepath.Glob(filepath.Join(dir, "disks", folder, "*")); len(kept) > 0 {
		return true
	}
	jobs, _ := filepath.Glob(filepath.Join(dir, "jobs", "*.json"))
	for _, p := range jobs {
		var l lease
		raw, err := os.ReadFile(p)
		if err == nil && json.Unmarshal(raw, &l) == nil && (repo == "" || strings.EqualFold(l.Job.Repo, repo)) {
			return true
		}
	}
	return false
}

// clear does what was asked. A request goes away only once it is done.
func (s *Store) clear() {
	paths, _ := filepath.Glob(s.dir("clear", "*.json"))
	for _, p := range paths {
		var q clearRequest
		raw, err := os.ReadFile(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err == nil {
			err = json.Unmarshal(raw, &q) // unreadable: all, to be safe
		}
		if err != nil {
			q.Repo = ""
		}
		if err := s.Reset(q.Repo); err != nil {
			s.o.Log.Error("cannot clear caches", "repo", q.Repo, "error", err)
			continue
		}
		s.o.Log.Info("caches cleared", "repo", q.Repo)
		_ = remove(p)
	}
}
