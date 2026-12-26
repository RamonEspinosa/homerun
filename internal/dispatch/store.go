package dispatch

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
)

// Store remembers what this machine left at GitHub, so that a restart or an
// uninstall can clean it up. It holds no secrets.
type Store struct {
	// Damaged is where a file that could not be read was put aside, if it was.
	Damaged string

	path  string
	write func(path string, v any) error // config.WriteJSON, but for tests

	saving sync.Mutex // held during a change, which can take long on a busy disk
	mu     sync.Mutex // guards data, and is never held during a write
	data   storeData  // as last saved
}

type storeData struct {
	Targets []string                `json:"targets"`
	Runners map[string]RunnerRecord `json:"runners"`
	Endings []Ending                `json:"endings,omitempty"`
}

type RunnerRecord struct {
	Target string `json:"target"`
	ID     int64  `json:"id"`
	// Public means that strangers could send its job, which then ends sooner, counted
	// from Since.
	Public bool      `json:"public,omitempty"`
	Since  time.Time `json:"since,omitzero"`
}

func OpenStore(path string) (*Store, error) {
	s := &Store{path: path, write: config.WriteJSON}
	raw, err := os.ReadFile(path)
	if err == nil && json.Unmarshal(raw, &s.data) != nil {
		// Worn SD cards do this. Going on without it is safe: listed repos sign up
		// again under the same names, and find the runners left at GitHub.
		s.data, s.Damaged = storeData{}, path+".damaged"
		err = os.Rename(path, s.Damaged)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("cannot read %s: %w", path, err)
	}
	if s.data.Runners == nil {
		s.data.Runners = map[string]RunnerRecord{}
	}
	return s, nil
}

// change saves a changed copy. Readers go on with the old data meanwhile, and
// for good if saving fails, so that a second try saves again.
func (s *Store) change(f func(*storeData)) error {
	s.saving.Lock()
	defer s.saving.Unlock()
	next := storeData{Targets: s.Targets(), Runners: s.Runners(), Endings: s.Endings()}
	f(&next)
	if err := s.write(s.path, next); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data = next
	return nil
}

func (s *Store) AddTarget(name string) error {
	if slices.Contains(s.Targets(), name) {
		return nil
	}
	return s.change(func(d *storeData) { d.Targets = append(d.Targets, name) })
}

// RemoveTarget also forgets its runners: they went with the registration.
func (s *Store) RemoveTarget(name string) error {
	return s.change(func(d *storeData) {
		d.Targets = slices.DeleteFunc(d.Targets, func(t string) bool { return strings.EqualFold(t, name) })
		maps.DeleteFunc(d.Runners, func(_ string, r RunnerRecord) bool { return strings.EqualFold(r.Target, name) })
	})
}

func (s *Store) Targets() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.data.Targets)
}

// SetEndings saves what latest returns once it is this change's turn, so that a
// slow disk cannot bring back an older list.
func (s *Store) SetEndings(latest func() []Ending) error {
	return s.change(func(d *storeData) { d.Endings = latest() })
}

func (s *Store) Endings() []Ending {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.data.Endings)
}

func (s *Store) AddRunner(name string, r RunnerRecord) error {
	return s.change(func(d *storeData) { d.Runners[name] = r })
}

func (s *Store) RemoveRunner(name string) error {
	return s.change(func(d *storeData) { delete(d.Runners, name) })
}

func (s *Store) Runner(name string) (RunnerRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.data.Runners[name]
	return r, ok
}

// HasRunners reports whether runners of a target are recorded.
func (s *Store) HasRunners(target string) bool {
	for _, r := range s.Runners() {
		if strings.EqualFold(r.Target, target) {
			return true
		}
	}
	return false
}

func (s *Store) Runners() map[string]RunnerRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.data.Runners)
}
