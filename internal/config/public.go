package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
)

// PublicFile lists the public repos that a person allowed. It is not part of the
// settings file: a version from before would refuse to start with a setting that it
// does not know. Without knowing this file, it refuses public repos, which is right.
func (p Paths) PublicFile() string { return filepath.Join(p.ConfigDir, "public.json") }

type publicRepos struct {
	// Repos holds GitHub's number for each: a name can pass to another repo.
	Repos map[string]int64 `json:"repos"`
}

// loadPublic keeps only repos that are listed. So one that was removed, also by a
// version from before, has to be allowed again when it comes back. A file that cannot
// be read allows nothing, and is no reason to stop serving private repos.
func (s *Settings) loadPublic(p Paths) {
	s.Public, s.PublicProblem = nil, ""
	raw, err := os.ReadFile(p.PublicFile())
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	var file publicRepos
	if err == nil {
		err = json.Unmarshal(raw, &file)
	}
	if err != nil {
		s.PublicProblem = fmt.Sprintf("the list of allowed public repos, %s, cannot be read, so all of them are refused. Allow them again: %v", p.PublicFile(), err)
		return
	}
	for name, id := range file.Repos {
		s.AllowPublic(name, id)
	}
	s.Public = s.listedPublic()
}

func (s Settings) listedPublic() map[string]int64 {
	out := map[string]int64{}
	for _, r := range s.Repos {
		if id := s.PublicID(r); id != 0 && strings.Contains(r, "/") {
			out[strings.ToLower(r)] = id
		}
	}
	return out
}

// savePublic comes before the settings: whatever a crash in between leaves, a repo
// that is not both listed and allowed is refused.
func (s Settings) savePublic(p Paths) error {
	repos := s.listedPublic()
	if len(repos) == 0 {
		if err := os.Remove(p.PublicFile()); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	return WriteJSON(p.PublicFile(), publicRepos{repos})
}

// PublicID is the number of the repo that a person allowed under this name although
// strangers can send it jobs, or 0.
func (s Settings) PublicID(repo string) int64 { return s.Public[strings.ToLower(repo)] }

// AllowPublic lets a public repo in, or no longer with 0.
func (s *Settings) AllowPublic(repo string, id int64) {
	next := maps.Clone(s.Public)
	if next == nil {
		next = map[string]int64{}
	}
	delete(next, strings.ToLower(repo))
	if id != 0 {
		next[strings.ToLower(repo)] = id
	}
	s.Public = next
}

// EndPublic takes back what was allowed for a repo that is private now, so that it
// needs a new word if it becomes public again. It reports whether there was something.
func EndPublic(p Paths, repo string, id int64) (bool, error) {
	s, err := Load(p)
	if err != nil || id == 0 || s.PublicID(repo) != id {
		return false, err
	}
	s.AllowPublic(repo, 0)
	return true, s.savePublic(p)
}
