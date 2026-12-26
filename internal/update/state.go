package update

import (
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/image"
	"github.com/RamonEspinosa/homerun/internal/release"
)

// State is what is known about updates, in a file that the service and the
// commands share.
type State struct {
	Checked time.Time `json:"checked,omitzero"`
	// Problem says why the last look, download or switch failed.
	Problem string `json:"problem,omitempty"`
	// Harmless means that Problem only is a lack of news: jobs run on without.
	Harmless bool `json:"harmless,omitempty"`
	// List is the newest list of releases that this machine has taken.
	List *List `json:"list,omitempty"`
	// Program and Image are newer versions, until they are installed.
	Program *NextProgram `json:"program,omitempty"`
	Image   *NextImage   `json:"image,omitempty"`
	// Now means that a person asked for them, so automatic updates may be off.
	Now   bool   `json:"now,omitempty"`
	Trial *Trial `json:"trial,omitempty"`
	// Refused holds versions that did not work here, and why. Only a person can
	// have them tried again.
	Refused map[string]string `json:"refused,omitempty"`
	// Later is before when nothing is switched to without a person: see Postpone.
	Later time.Time `json:"later,omitzero"`
	// Known holds what each published version was when it was first seen.
	Known map[string]string `json:"known,omitempty"`
	Last  string            `json:"last,omitempty"` // how the last switch went
	At    time.Time         `json:"at,omitzero"`    // and when
}

// List identifies a list of releases.
type List struct {
	Number int64  `json:"number"`
	Sum    string `json:"sum"`
	Signer string `json:"signer"`
	// Expires, in Unix seconds, is until when its versions may be installed. It is
	// zero if a version before this field took the list, until the next look.
	Expires int64 `json:"expires,omitempty"`
}

type NextProgram struct {
	release.Program
	Ready bool `json:"ready"` // downloaded, and tried by About
	// Root says why the version needs changes that only root can make. It then
	// waits for a person.
	Root string `json:"root,omitempty"`
	// Contract and Newest are the oldest and the newest VM contract that it can use.
	Contract int `json:"contract"`
	Newest   int `json:"newest_contract,omitempty"`
}

// takes reports whether it can start VMs from an image.
func (p *NextProgram) takes(m image.Manifest) bool {
	return p.Contract <= m.Contract && m.Contract <= max(p.Contract, p.Newest)
}

// Waits reports whether an image has to wait for a program that is not here yet, or that
// only a person can install.
func (s State) Waits(m image.Manifest) bool {
	p := s.Program
	return !image.Speaks(m.Contract) && (p == nil || !p.Ready || p.Root != "" || !p.takes(m))
}

type NextImage struct {
	release.Image
	Ready bool `json:"ready"`
}

// Trial is a switch whose result has to prove itself.
type Trial struct {
	Phase   string `json:"phase"`
	Program string `json:"program,omitempty"` // the version tried
	Image   string `json:"image,omitempty"`
	From    string `json:"from"` // the program's version before
	Starts  int    `json:"starts"`
	// Off means that no job could run before the switch either, or that something
	// else was wrong, so that the same afterwards says nothing against the new
	// version.
	Off bool `json:"off,omitempty"`
}

// The phases of a Trial. Files are moved in the first and the last.
const (
	switching = "switching"
	trying    = "trying"
	undoing   = "undoing"
)

func stateFile(p config.Paths) string { return filepath.Join(p.StateDir, "update.json") }

// listFile keeps State.List a second time, in another folder, so that a machine
// that loses its state does not take an old list again.
func listFile(p config.Paths) string { return filepath.Join(p.ConfigDir, "last-list.json") }

func dir(p config.Paths) string { return filepath.Join(p.StateDir, "updates") }

// Read returns the current state. A damaged file counts as none: everything in
// it can be found out again, except for a trial. What came from a signer that this
// program does not trust, or does not trust any more, is left out.
func Read(p config.Paths) (State, error) {
	raw, err := os.ReadFile(stateFile(p))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return State{}, err
	}
	var s State
	if json.Unmarshal(raw, &s) != nil {
		s = State{}
	}
	if s.List == nil || !release.Trusted(s.List.Signer) {
		s.List, s.Program, s.Image, s.Known = nil, nil, nil, nil
	}
	var kept List
	if raw, err := os.ReadFile(listFile(p)); err == nil && json.Unmarshal(raw, &kept) == nil &&
		release.Trusted(kept.Signer) && (s.List == nil || kept.Number > s.List.Number) {
		s.List = &kept
		s.Program, s.Image = nil, nil // they are from an older list, which may name what was withdrawn since
	}
	// Newer lists may be kept from this machine, so what waits is not installed any
	// more. The next look finds it again if it is still current.
	if s.List != nil && s.List.Expires != 0 && time.Now().Unix() >= s.List.Expires {
		s.Program, s.Image, s.Now = nil, nil, false
	}
	return s, nil
}

// change edits the state. The service and a command may do so at the same time.
func change(p config.Paths, f func(*State)) error {
	l, err := lock(p, "state.lock", 0)
	if err != nil {
		return err
	}
	defer l.Close()
	s, err := Read(p)
	if err != nil {
		return err
	}
	s.Refused, s.Known = maps.Clone(s.Refused), maps.Clone(s.Known)
	if s.Refused == nil {
		s.Refused = map[string]string{}
	}
	if s.Known == nil {
		s.Known = map[string]string{}
	}
	before := s.List
	f(&s)
	if l := s.List; l != nil && (before == nil || *before != *l) {
		if err := config.WriteJSON(listFile(p), l); err != nil {
			return err
		}
	}
	return config.WriteJSON(stateFile(p), s)
}

// ErrBusy means that another process is working on an update.
var ErrBusy = errors.New("another update is going on")

// lock is held until the file is closed, or the process ends.
func lock(p config.Paths, name string, how int) (*os.File, error) {
	if err := os.MkdirAll(dir(p), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir(p), name), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|how); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrBusy
		}
		return nil, err
	}
	return f, nil
}

// Files runs f while no update moves the image or the program.
func Files(p config.Paths, f func() error) error {
	l, err := lock(p, "files.lock", syscall.LOCK_NB)
	if err != nil {
		return err
	}
	defer l.Close()
	return f()
}

// Forget deletes everything about updates, for uninstall.
func Forget(p config.Paths) error {
	return errors.Join(os.RemoveAll(dir(p)), os.RemoveAll(stateFile(p)), os.RemoveAll(listFile(p)))
}
