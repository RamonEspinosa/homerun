//go:build linux

package cache

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/runner"
)

const (
	// After a cache from nothing did not fit either, the next try waits this long.
	renewEvery = 7 * 24 * time.Hour
	// A refusal that did not happen again is of no interest any more.
	refusalAge = 30 * 24 * time.Hour
)

// refusal notes that what a job left was too large to be kept.
type refusal struct {
	Repo   string `json:"repo"`
	RepoID int64  `json:"repo_id,omitempty"`
	// Workflow includes the branch: only a job like the refused one may change
	// the cache, so only such a one may be made to start without it.
	Workflow string    `json:"workflow"`
	Job      string    `json:"job"`
	MB       int       `json:"mb"`
	MaxMB    int       `json:"max_mb"`
	At       time.Time `json:"at"`
	// Tried is when a job last had to start from nothing because of this, and
	// Fresh means that what such a job left did not fit either.
	Tried time.Time `json:"tried,omitzero"`
	Fresh bool      `json:"fresh,omitempty"`
}

func (s *Store) refusal(key string) (r refusal, err error) {
	raw, err := os.ReadFile(s.file(key, ".full"))
	if err == nil {
		err = json.Unmarshal(raw, &r)
	}
	return r, err
}

// small reports whether a disk would leave its job less room than none.
func (s *Store) small(key string) bool {
	have, err := look(s.file(key, ".img"))
	return err == nil && have.size < int64(s.o.DiskMB)<<20
}

// renew decides whether a job starts from nothing although it has a cache: the
// last job like it left more than may be kept. If this one fails, the next goes
// on with the old cache, so that not every try of a broken job is slow.
func (s *Store) renew(key string, j runner.Job, repoID int64) bool {
	r, err := s.refusal(key)
	if err != nil || r.RepoID != repoID || r.Workflow != j.Workflow || mayUpdate(j) != nil ||
		!r.At.After(r.Tried) || r.Fresh && time.Since(r.Tried) < renewEvery {
		return false
	}
	r.Tried = time.Now()
	if err := config.WriteJSONUnsynced(s.file(key, ".full"), r); err != nil { // or it would happen every time
		s.o.Log.Warn("cannot renew a cache", "error", err)
		return false
	}
	s.o.Log.Info("a job starts a new cache, because the old one has outgrown its limit", "repo", j.Repo, "job", j.Name)
	return true
}

// fits returns an error if the cache would take more than it may after a job.
func (s *Store) fits(l *lease, key string) error {
	size, err := s.after(l, key)
	if err != nil || size <= int64(s.o.MaxMB)<<20 {
		return err
	}
	r, _ := s.refusal(key)
	if r.RepoID != l.RepoID {
		r = refusal{}
	}
	r.Repo, r.RepoID, r.Workflow, r.Job = l.Job.Repo, l.RepoID, l.Job.Workflow, l.Job.Name
	r.MB, r.MaxMB, r.At, r.Fresh = int(size>>20), s.o.MaxMB, time.Now(), r.Fresh || !l.Overlay && l.Base == ""
	if err := os.MkdirAll(filepath.Dir(s.file(key, "")), 0o700); err != nil {
		return err
	}
	if err := config.WriteJSON(s.file(key, ".full"), r); err != nil {
		return err
	}
	return fmt.Errorf("it would take %d MB, and one cache may take %d MB; %s", r.MB, r.MaxMB, s.instead(key))
}

func (s *Store) instead(key string) string {
	if e, err := s.entry(key); err == nil {
		return "later jobs use the last one that fitted, last used " + e.Used.Format(time.DateTime)
	}
	return "later jobs start without one"
}

// after is how much space the cache would take with what the job left.
func (s *Store) after(l *lease, key string) (int64, error) {
	left, err := look(l.file)
	if err != nil || !l.Overlay {
		return left.used, err
	}
	have, err := look(s.file(key, ".img"))
	if err != nil {
		return 0, fmt.Errorf("the disk it started from was removed: %w", err)
	}
	changes, err := os.Open(l.file)
	if err != nil {
		return 0, err
	}
	defer changes.Close()
	base, err := os.Open(s.file(key, ".img"))
	if err != nil {
		return 0, err
	}
	defer base.Close()
	size := have.used
	err = walk(changes, left.size, have.size, func(to, _, n int64) error {
		size += n - filled(base, to, n)
		return nil
	})
	return size, err
}

// filled is how much of a part of a sparse file takes space already.
func filled(f *os.File, from, n int64) (sum int64) {
	const seekData, seekHole = 3, 4
	for at, end := from, from+n; at < end; {
		data, err := f.Seek(at, seekData)
		if err != nil || data >= end { // ENXIO: only a hole until the end
			return sum
		}
		hole, err := f.Seek(data, seekHole)
		if err != nil {
			return sum
		}
		sum += min(hole, end) - data
		at = hole
	}
	return sum
}

// Refused describes, for people, whose caches are not kept because of their size.
func (s *Store) Refused() (out []string) {
	paths, _ := filepath.Glob(s.dir("disks", "*", "*.full"))
	for _, p := range paths {
		key, _ := s.split(p)
		r, err := s.refusal(key)
		if err != nil || time.Since(r.At) > refusalAge {
			continue
		}
		out = append(out, fmt.Sprintf("%s, job %q: too large to be kept, %d MB of at most %d MB; %s", r.Repo, r.Job, r.MB, r.MaxMB, s.instead(key)))
	}
	return out
}

// dropLeft gives up the disk of an ended job that takes more than this many bytes,
// if nothing was decided about it yet.
func (s *Store) dropLeft(more int64) bool {
	s.mu.Lock()
	var found *lease
	for _, l := range s.leases {
		if have, err := look(l.file); l.file != "" && !l.decided && err == nil && have.used > more {
			found = l
			l.decided = true
			if l.drop != nil {
				l.drop.Stop()
			}
			break
		}
	}
	s.mu.Unlock()
	if found != nil {
		s.forget(found, "its space was needed")
	}
	return found != nil
}

// dropWaiting gives up changes that wait until no VM reads their disk.
func (s *Store) dropWaiting() bool {
	for _, key := range s.keys("*") {
		if !exists(s.file(key, ".next")) || !s.tryLock(key) {
			continue
		}
		err := os.Remove(s.file(key, ".next"))
		s.unlock(key)
		if err == nil {
			s.o.Log.Info("dropped changes to a cache to make room")
			return true
		}
	}
	return false
}

// Evictable is how many MB Trim could free if it had to.
func (s *Store) Evictable() int {
	var sum int64
	for _, key := range s.keys("*") {
		if have, err := look(s.file(key, ".img")); err == nil && have.links == 1 {
			sum += have.used
		}
		if have, err := look(s.file(key, ".next")); err == nil {
			sum += have.used
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, l := range s.leases {
		if have, err := look(l.file); l.file != "" && !l.decided && err == nil {
			sum += have.used
		}
	}
	return int(sum >> 20)
}
