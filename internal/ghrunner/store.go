package ghrunner

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/image"
)

// Runner is a runner on a disk of its own.
type Runner struct {
	Version string     `json:"version"`
	Disk    image.File `json:"disk"`
	Turns
}

// State is what is known, in a file that the service writes and `status` reads.
type State struct {
	// Good is one with which a job has passed, or the first one of an image without a
	// runner, which was tried in a VM of ours. Next works in a VM of ours, and still has
	// to show that. Good stays until then.
	Good *Runner `json:"good,omitempty"`
	Next *Runner `json:"next,omitempty"`
	// Ahead is for an image that is not installed yet: AheadFor is the checksum of the
	// runner that it names. It was tried in a VM of that image.
	Ahead    *Runner `json:"ahead,omitempty"`
	AheadFor string  `json:"ahead_for,omitempty"`
	// Bad holds versions that did not work here, and until when they are left alone.
	Bad map[string]time.Time `json:"bad,omitempty"`
	// Refused is a version that GitHub turned away as too old.
	Refused string `json:"refused,omitempty"`
	// Withdrawn is a version that was in use here until GitHub took it back. The next one
	// is then fetched without waiting.
	Withdrawn string `json:"withdrawn,omitempty"`
	// Behind is since when a newer version should have been in use, and Waits why it is not.
	Behind time.Time `json:"behind,omitzero"`
	Waits  string    `json:"waits,omitempty"`
	// Checked is when GitHub last said what is newest, Tried when it was last asked.
	Checked time.Time `json:"checked,omitzero"`
	Tried   time.Time `json:"tried,omitzero"`
	Newest  *Release  `json:"newest,omitempty"`
	// Problem says why the last try to look, or to get a newer one, failed.
	Problem string `json:"problem,omitempty"`
	// Unable names an image that cannot take another runner than its own.
	Unable string `json:"unable,omitempty"`
}

// Store keeps the disks of the runners that its state names. Whoever makes one holds Lock: that is
// the service, and `setup` or `test` if an image without a runner needs its first one.
type Store struct {
	dir string
	mu  sync.Mutex
	// unsaved is the state while it cannot be written, such as with a full disk.
	unsaved *State
}

// Dir is where the runners of an installation are.
func Dir(p config.Paths) string { return filepath.Join(p.StateDir, "runner") }

// Open returns the store in a folder, which need not exist.
func Open(dir string) *Store { return &Store{dir: dir} }

func (s *Store) file() string { return filepath.Join(s.dir, "state.json") }

// Read returns the state. A damaged file counts as none: all of it can be found again.
func (s *Store) Read() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.read()
}

func (s *Store) read() State {
	if s.unsaved != nil {
		return s.unsaved.clone()
	}
	var st State
	if raw, err := os.ReadFile(s.file()); err == nil && json.Unmarshal(raw, &st) != nil {
		st = State{}
	}
	for _, r := range []**Runner{&st.Good, &st.Next, &st.Ahead} {
		if *r != nil && !versionRE.MatchString((*r).Version) { // it names a folder
			*r = nil
		}
	}
	return st
}

// Change edits the state, and then deletes the disks that it does not name any more.
// VMs that use one of those keep it.
func (s *Store) Change(f func(*State)) error {
	_, err := s.change(nil, f)
	return err
}

// Making is where a new disk is made and tried. Nothing in the state names it, so no
// change deletes it. Only who holds Lock may use it.
func (s *Store) Making() string { return filepath.Join(s.dir, makingDir, "runner.img") }

// Clean deletes what is left of a disk that was being made, such as after a crash.
func (s *Store) Clean() error { return os.RemoveAll(filepath.Join(s.dir, makingDir)) }

// Adopt gives the disk in Making its place, together with the change that names it. It
// returns false if nothing was changed, because the disk is not there or not right.
func (s *Store) Adopt(r Runner, f func(*State)) (ok bool, err error) {
	return s.change(func(st *State) error {
		if err := image.Check(s.Making(), r.Disk); err != nil {
			return err
		}
		to := filepath.Dir(s.Path(r.Version))
		if err := os.RemoveAll(to); err != nil {
			return err
		}
		if err := os.Rename(filepath.Dir(s.Making()), to); err != nil {
			return err
		}
		for _, have := range []*Runner{st.Good, st.Next, st.Ahead} {
			if have != nil && have.Version == r.Version { // it has this disk now
				have.Disk = r.Disk
			}
		}
		return nil
	}, f)
}

func (s *Store) change(before func(*State) error, f func(*State)) (ok bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Held for a moment only. Without it, as with a full disk, the change still counts here.
	if unlock, err := s.lock(context.Background(), changeFile); err == nil {
		defer unlock()
	}
	st := s.read()
	if before != nil {
		if err := before(&st); err != nil {
			return false, err
		}
	}
	f(&st)
	for v, until := range st.Bad {
		if time.Now().After(until) {
			delete(st.Bad, v)
		}
	}
	if err := config.WriteJSON(s.file(), st); err != nil {
		s.unsaved = &st
		return true, err
	}
	s.unsaved = nil
	entries, err := os.ReadDir(s.dir)
	for _, e := range entries {
		named := false
		for _, r := range []*Runner{st.Good, st.Next, st.Ahead} {
			named = named || r != nil && r.Version == e.Name()
		}
		if e.IsDir() && !named && versionRE.MatchString(e.Name()) {
			err = errors.Join(err, os.RemoveAll(filepath.Join(s.dir, e.Name())))
		}
	}
	return true, err
}

// Ready reports whether an image that names this runner can take jobs at once: any
// runner that works will do, or the one that was got for it.
func (s *Store) Ready(first image.Runner) bool {
	st := s.Read()
	return st.Good != nil && s.Usable(st.Good) == nil || s.Fits(st, first)
}

// Fits reports whether Ahead is here for that runner.
func (s *Store) Fits(st State, first image.Runner) bool {
	return st.Ahead != nil && st.AheadFor == first.SHA256 && s.Usable(st.Ahead) == nil
}

func (st State) clone() State {
	var out State
	raw, err := json.Marshal(st)
	if err == nil {
		err = json.Unmarshal(raw, &out)
	}
	if err != nil {
		return st // it was made from such a file
	}
	return out
}

// Path is where the disk of a version belongs. The file's own name is always the same,
// because a network may keep one copy per name on another drive.
func (s *Store) Path(version string) string { return filepath.Join(s.dir, version, "runner.img") }

// Temp is a file for what is on its way. One left by a crash is overwritten.
func (s *Store) Temp(name string) (string, error) {
	return filepath.Join(s.dir, name), os.MkdirAll(s.dir, 0o700)
}

// Usable reports why the disk of a runner cannot be used, or nil.
func (s *Store) Usable(r *Runner) error { return image.Check(s.Path(r.Version), r.Disk) }

// Best is the version that jobs get, given the image's own, and its disk; nil means the
// one in the image. If that is "", there is none, and jobs have to wait.
func (st State) Best(own string) (string, *Runner) {
	if st.Good != nil && Newer(st.Good.Version, own) {
		return st.Good.Version, st.Good
	}
	return own, nil
}

// Uninstall deletes the store, and nothing else in its folder.
func Uninstall(dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	for _, e := range entries {
		if e.Name() == "state.json" || strings.HasPrefix(e.Name(), ArchiveFile) || e.Name() == lockFile || e.Name() == makingDir || e.Name() == changeFile || versionRE.MatchString(e.Name()) {
			err = errors.Join(err, os.RemoveAll(filepath.Join(dir, e.Name())))
		}
	}
	_ = os.Remove(dir)
	return err
}

// ArchiveFile is the name of the download in Temp. A part of one has a longer name.
const ArchiveFile = "download.tar.gz"

const lockFile, changeFile = ".lock", ".change.lock"

const makingDir = ".making"

// Lock waits until nobody else makes a runner for this store.
func (s *Store) Lock(ctx context.Context) (unlock func(), err error) { return s.lock(ctx, lockFile) }

func (s *Store) lock(ctx context.Context, name string) (unlock func(), err error) {
	path, err := s.Temp(name)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			return nil, errors.Join(err, f.Close())
		}
		select {
		case <-ctx.Done():
			return nil, errors.Join(ctx.Err(), f.Close())
		case <-time.After(20 * time.Millisecond):
		}
	}
}
