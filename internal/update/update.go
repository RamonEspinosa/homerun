// Package update replaces this program and the VM image by newer releases.
//
// The order is: find, download and check, wait until no job runs, switch, and
// prove. The version before is kept until the new one has started, read the
// settings and passed the network check in a VM; otherwise it is put back.
//
// Nothing here has or asks for root's rights. A version that needs changes to the
// parts installed for root says so (About) and waits for a person. See
// docs/updates.md.
package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/disk"
	"github.com/RamonEspinosa/homerun/internal/ghrunner"
	"github.com/RamonEspinosa/homerun/internal/image"
	"github.com/RamonEspinosa/homerun/internal/release"
)

// maxStarts is how often a new version may start without proving itself. More
// often than a crash needs it, because power cuts count, too.
const maxStarts = 3

// maxJump is how far the number of a list may be above the last one. Without it, a
// stolen signer could use up all numbers at once, and the owner's next list would
// look old for ever. release/sign.sh has the same limit.
const maxJump = 1000

// firstNumber stands for the last number on a machine that remembers none. After
// lists of a stolen signer had to be overtaken, raise it to the last number of the
// owner, or a new machine would refuse the next list. release/sign.sh has it, too.
var firstNumber int64 = 0

// usesImage is false on a Mac, whose VMs come from other images. Tests set it.
var usesImage = runtime.GOOS == "linux"

// Updater works on one installation.
type Updater struct {
	Paths config.Paths
	// Exe is the installed program. Its root part lies next to it.
	Exe string
	// Source finds the releases with the current credential.
	Source func() (release.Source, error)
	// Ask runs a downloaded program's About; tests replace it.
	Ask func(ctx context.Context, exe string) (About, error)
}

// About is what a program says about itself, with `about`. That it can say so
// also shows that it starts on this machine and can read the settings.
type About struct {
	Version string `json:"version"`
	// Contract is the oldest version of the VM contract that it can use, and Newest the
	// newest one. Programs up to v0.2.0 know only the first field, and take a program
	// only if that is the version of the image they have.
	Contract int `json:"contract"`
	Newest   int `json:"newest_contract,omitempty"`
	// Root says why it cannot work with the parts installed for root here.
	Root string `json:"root,omitempty"`
}

// errSlow says nothing against the version: a worn SD card can stand still for
// over a minute.
var errSlow = errors.New("the new version did not answer in time")

func ask(ctx context.Context, exe string) (a About, err error) {
	ctx, cancel := context.WithTimeoutCause(ctx, 5*time.Minute, errSlow)
	defer cancel()
	var stderr strings.Builder
	cmd := exec.CommandContext(ctx, exe, "about")
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err == nil {
		err = json.Unmarshal(out, &a)
	}
	if err != nil && context.Cause(ctx) == errSlow {
		return a, errSlow
	}
	if err != nil {
		return a, fmt.Errorf("the new version does not run here: %w: %.300s", err, strings.TrimSpace(stderr.String()))
	}
	return a, nil
}

func (u *Updater) about(ctx context.Context, exe string) (About, error) {
	if u.Ask != nil {
		return u.Ask(ctx, exe)
	}
	return ask(ctx, exe)
}

func (u *Updater) next(part string) string { return filepath.Join(dir(u.Paths), "next", part) }
func (u *Updater) prev(part string) string { return filepath.Join(dir(u.Paths), "previous", part) }

// programs are the files of the program, with the one that starts last.
func (u *Updater) programs() []string {
	if runtime.GOOS == "linux" {
		return []string{app.Name + "-root", app.Name}
	}
	return []string{app.Name}
}

func (u *Updater) installed(name string) string { return u.Exe + strings.TrimPrefix(name, app.Name) }

func key(what, version string) string { return what + " " + version }

// Tracks reports whether releases may replace this program without being asked.
func Tracks() bool { return app.Built == "release" || app.Built == "main" }

// Look asks what is current and notes what is newer than what is installed.
// byHand also takes versions that failed here before.
func (u *Updater) Look(ctx context.Context, byHand bool) (State, error) {
	if err := release.Closed(); err != nil {
		return State{}, err
	}
	err := u.look(ctx, byHand)
	if err != nil {
		if e := change(u.Paths, func(s *State) { s.Problem, s.Harmless = err.Error(), harmless(err) }); e != nil {
			err = errors.Join(err, e)
		}
	}
	s, e := Read(u.Paths)
	return s, errors.Join(err, e)
}

// harmless tells a lack of news from something that a person should look into: nothing
// is published, or not any more, or it cannot be reached now.
func harmless(err error) bool {
	var net *url.Error
	return errors.Is(err, release.ErrNone) || errors.Is(err, release.ErrExpired) || errors.Is(err, release.ErrNoAccess) || errors.As(err, &net)
}

func (u *Updater) look(ctx context.Context, byHand bool) error {
	src, err := u.Source()
	if err != nil {
		return err
	}
	x, err := src.Index(ctx)
	if err != nil {
		return err
	}
	var changed error
	here := false // whether anything is published for this kind of machine
	err = change(u.Paths, func(s *State) {
		last := firstNumber // also when this program does not trust the last signer any more
		if s.List != nil {
			last = max(last, s.List.Number)
		}
		if x.Number-last > maxJump {
			changed = fmt.Errorf("%w: it has number %d, which is more than %d above the last one here, %d. No honest list jumps that far, so its signer may be stolen", release.ErrUntrusted, x.Number, maxJump, last)
			return
		}
		if l := s.List; l != nil && (x.Number < l.Number || x.Number == l.Number && x.Sum != l.Sum) {
			changed = fmt.Errorf("%w: it has number %d, and this machine has already seen another one with number %d. Somebody may have put an old one back. Find out who changed %s", release.ErrUntrusted, x.Number, l.Number, release.IndexPath)
			return
		}
		s.List = &List{Number: x.Number, Sum: x.Sum, Signer: x.Signer, Expires: x.Expires}
		known := func(k string, v any) bool {
			print := release.Fingerprint(v)
			if old, ok := s.Known[k]; ok && old != print {
				changed = fmt.Errorf("%w: %s is not what it was when this machine first saw it. A published version never changes, so nothing was installed. Find out who changed %s", release.ErrChanged, k, release.IndexPath)
				return false
			}
			s.Known[k] = print
			return true
		}
		wanted := func(k string) bool {
			if byHand {
				delete(s.Refused, k)
			}
			_, no := s.Refused[k]
			return !no
		}
		s.Checked, s.Problem = time.Now(), ""
		old := *s
		s.Program, s.Image = nil, nil
		if p := x.Program; p != nil {
			mine, ok := p.Mine()
			here = here || ok
			one := *p
			one.Files = map[string]map[string]release.File{release.Platform(): mine}
			k := key("program", p.Version)
			if ok && known(k, one) && Tracks() && p.Version != app.Version && time.Unix(p.Time, 0).After(app.Committed()) && wanted(k) {
				s.Program = &NextProgram{Program: one}
				if o := old.Program; o != nil && release.Fingerprint(o.Program) == release.Fingerprint(one) {
					s.Program = o
				}
			}
		}
		if i := x.Image; i != nil && usesImage {
			_, _, ok := i.Mine()
			here = here || ok
			one := *i
			one.Manifests = map[string]json.RawMessage{image.Arch(): i.Manifests[image.Arch()]}
			k := key("image", i.Version)
			have, err := image.Peek(image.Dir(u.Paths))
			if ok && known(k, one) && (err != nil || image.Newer(i.Version, have.ImageVersion)) && wanted(k) {
				s.Image = &NextImage{Image: one}
				if o := old.Image; o != nil && release.Fingerprint(o.Image) == release.Fingerprint(one) {
					s.Image = o
				}
			}
		}
		if s.Program == nil && s.Image == nil {
			s.Now = false
		}
	})
	if byHand && !here && changed == nil && err == nil { // "up to date" would be wrong
		err = fmt.Errorf("%w for %s in %s", release.ErrNone, release.Platform(), src.Repo)
	}
	return errors.Join(changed, err)
}

// noted keeps the reason of a failure for `status`.
func (u *Updater) noted(err error) error {
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, ErrBusy) {
		_ = change(u.Paths, func(s *State) { s.Problem, s.Harmless = err.Error(), harmless(err) })
	}
	return err
}

// GetProgram downloads the newer program and asks it about itself.
func (u *Updater) GetProgram(ctx context.Context) error {
	return u.noted(Files(u.Paths, func() error {
		s, err := Read(u.Paths)
		if err != nil || s.Program == nil {
			return err
		}
		p := s.Program
		if !p.Ready {
			src, err := u.Source()
			if err != nil {
				return err
			}
			files, _ := p.Mine()
			for _, name := range u.programs() {
				if err := src.Fetch(ctx, p.Tag, files[name], u.next(name), nil); err != nil {
					return err
				}
				if err := os.Chmod(u.next(name), 0o755); err != nil {
					return err
				}
			}
		}
		a, err := u.about(ctx, u.next(app.Name))
		if err == nil && a.Version != p.Version {
			// Once installed, it would look older than the index says, for ever.
			err = fmt.Errorf("the program published as %s says that it is %s", p.Version, a.Version)
		}
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, errSlow) {
				_ = change(u.Paths, func(s *State) {
					s.Program, s.Refused[key("program", p.Version)] = nil, err.Error()
				})
			}
			return err
		}
		return change(u.Paths, func(s *State) {
			if s.Program != nil && s.Program.Version == p.Version {
				s.Program.Ready, s.Program.Root, s.Program.Contract, s.Program.Newest = true, a.Root, a.Contract, a.Newest
			}
		})
	}))
}

// GetImage downloads the newer image, unless neither this program nor the next
// one could use it.
func (u *Updater) GetImage(ctx context.Context, progress func(done, total int64)) error {
	return u.noted(Files(u.Paths, func() error {
		s, err := Read(u.Paths)
		if err != nil || s.Image == nil || s.Image.Ready {
			return err
		}
		if !s.Usable() {
			return fmt.Errorf("the VM image %s needs a newer version of %s", s.Image.Version, app.Name)
		}
		src, err := u.Source()
		if err != nil {
			return err
		}
		m, files, _ := s.Image.Mine()
		var before, total int64
		for _, f := range files {
			total += f.Size
		}
		for _, name := range []string{"vmlinux", "rootfs.img"} {
			err := src.Fetch(ctx, s.Image.Tag, files[name], filepath.Join(u.next("image"), name), func(n int64) {
				if progress != nil {
					progress(before+n, total)
				}
			})
			if err != nil {
				return err
			}
			before += files[name].Size
		}
		if err := config.WriteFile(filepath.Join(u.next("image"), "manifest.json"), s.Image.Manifests[image.Arch()]); err != nil {
			return err
		}
		return change(u.Paths, func(s *State) {
			if s.Image != nil && s.Image.Version == m.ImageVersion {
				s.Image.Ready = true
			}
		})
	}))
}

// Room reports whether an image can be downloaded without taking disk space that
// running jobs count on: each may fill up its scratch disk (16 GB) and its cache
// disk (20 GB), and the disk guard ends one when space runs out. A job that starts
// later sees what is left.
func Room(p config.Paths, jobs int) bool {
	free, err := disk.FreeMB(p.StateDir)
	return jobs == 0 || err == nil && enough(free, jobs)
}

func enough(freeMB, jobs int) bool { return freeMB > disk.KeepMB+1024+jobs*(36<<10) }

// Missing is how many MB of the newer image are not downloaded yet.
func (u *Updater) Missing(s State) int {
	if s.Image == nil || s.Image.Ready {
		return 0
	}
	_, files, _ := s.Image.Mine()
	var n int64
	for name, f := range files {
		n += f.Size
		for _, end := range []string{"", ".part"} { // the space of a part is reserved
			if i, err := os.Stat(filepath.Join(u.next("image"), name) + end); err == nil {
				n -= disk.Allocated(i)
			}
		}
	}
	return int(max(0, n)>>20) + 1
}

// Usable reports whether this program, or the next one, can start VMs from the
// newer image.
func (s State) Usable() bool {
	if s.Image == nil {
		return false
	}
	m, _, _ := s.Image.Mine()
	return image.Speaks(m.Contract) || s.Program != nil && s.Program.Ready && s.Program.takes(m)
}

// lacksRunner reports whether no job could start with an image that is not installed yet:
// it has no runner of GitHub inside, and none is here for it.
func (u *Updater) lacksRunner(m image.Manifest) bool {
	return m.Runner != nil && !ghrunner.Open(ghrunner.Dir(u.Paths)).Ready(*m.Runner)
}

// WantsRunner reports whether the newer image is here and only waits for its runner.
func (u *Updater) WantsRunner(s State) bool {
	if s.Image == nil || !s.Image.Ready {
		return false
	}
	m, _, _ := s.Image.Mine()
	return image.Speaks(m.Contract) && u.lacksRunner(m)
}

// GetRunner lets get have the runner for the newer image, whose folder it is told. Jobs
// go on with the present image meanwhile. If get gives up, that version of the image is
// not tried again by itself.
func (u *Updater) GetRunner(get func(dir string) (giveUp bool, err error)) error {
	return u.noted(Files(u.Paths, func() error {
		s, err := Read(u.Paths)
		if err != nil || !u.WantsRunner(s) {
			return err
		}
		giveUp, err := get(u.next("image"))
		if err == nil {
			return nil
		}
		err = fmt.Errorf("VM image %s waits for GitHub's runner, and jobs go on with the one before: %w", s.Image.Version, err)
		if !giveUp {
			return err
		}
		// A look may have found another version meanwhile, which is not to blame.
		tried, other := s.Image.Version, false
		failed := change(u.Paths, func(s *State) {
			s.Last, s.At = "VM image "+tried+" was not installed: "+err.Error(), time.Now()
			s.Refused[key("image", tried)] = err.Error()
			if other = s.Image != nil && s.Image.Version != tried; !other {
				s.Image, s.Now = nil, false
			}
		})
		if failed == nil && !other {
			failed = os.RemoveAll(u.next("image"))
		}
		return errors.Join(err, failed)
	}))
}

// Ready returns what can be switched to now, together. root allows a program
// that needs changes by root. An image has to wait until its runner is here.
func (u *Updater) Ready(s State, root bool) (program, img bool) {
	p := s.Program != nil && s.Program.Ready && (s.Program.Root == "" || root)
	i := s.Image != nil && s.Image.Ready
	have, err := image.Peek(image.Dir(u.Paths))
	var next image.Manifest
	if i {
		next, _, _ = s.Image.Mine()
		i = !u.lacksRunner(next)
	}
	switch {
	case p && i && s.Program.takes(next):
		return true, true
	case p && (err != nil || s.Program.takes(have)):
		return true, false
	case i && image.Speaks(next.Contract):
		return false, true
	}
	return false, false
}

// TakeImage installs a downloaded image at once, for setup, which tests it
// itself and then has no jobs to lose.
func (u *Updater) TakeImage() (image.Image, error) {
	var img image.Image
	err := Files(u.Paths, func() (err error) {
		if img, _, err = image.Install(u.next("image"), image.Dir(u.Paths)); err != nil {
			return err
		}
		return errors.Join(change(u.Paths, func(s *State) { s.Image = nil }), os.RemoveAll(u.next("image")))
	})
	return img, err
}

// Switch puts the new versions in place, for a trial. The service must restart
// right after it, and no job may be running.
func (u *Updater) Switch(ctx context.Context, off, root bool) error {
	if err := release.Closed(); err != nil {
		return err
	}
	return u.noted(Files(u.Paths, func() error {
		s, err := Read(u.Paths)
		if err != nil {
			return err
		}
		if s.Trial != nil {
			return errors.New("the last update is still being tried")
		}
		program, img := u.Ready(s, root)
		if !program && !img {
			return errors.New("there is nothing to switch to")
		}
		t := &Trial{Phase: switching, From: app.Version, Off: off}
		if program {
			// The files were in the account's own folder since they were checked, and
			// the installed root part may have changed.
			files, _ := s.Program.Mine()
			for _, name := range u.programs() {
				if err := image.Check(u.next(name), files[name].File); err != nil {
					_ = change(u.Paths, func(s *State) {
						if s.Program != nil { // else its list has just expired
							s.Program.Ready = false
						}
					})
					return err
				}
			}
			a, err := u.about(ctx, u.next(app.Name))
			if err != nil {
				return err
			}
			if a.Root != "" && !root {
				return change(u.Paths, func(s *State) {
					if s.Program != nil {
						s.Program.Root = a.Root
					}
				})
			}
			t.Program = s.Program.Version
		}
		if img {
			if _, err := image.Open(u.next("image")); err != nil {
				_ = change(u.Paths, func(s *State) {
					if s.Image != nil {
						s.Image.Ready = false
					}
				})
				return err
			}
			t.Image = s.Image.Version
		}
		// First keep what is there, then note the switch, then move files.
		if err := errors.Join(os.RemoveAll(u.prev("")), os.MkdirAll(u.prev(""), 0o700)); err != nil {
			return err
		}
		if program {
			for _, name := range u.programs() {
				if err := replace(u.installed(name), u.prev(name)); err != nil && !(name != app.Name && errors.Is(err, fs.ErrNotExist)) {
					return err
				}
			}
		}
		if err := change(u.Paths, func(s *State) { s.Trial = t }); err != nil {
			return err
		}
		if err := u.move(t); err != nil {
			return errors.Join(err, u.back("", false))
		}
		return change(u.Paths, func(s *State) {
			s.Trial.Phase = trying
			if program {
				s.Program = nil
			}
			if img {
				s.Image = nil
			}
			s.Now = false
		})
	}))
}

func (u *Updater) move(t *Trial) error {
	if t.Image != "" {
		have := image.Dir(u.Paths)
		if err := rename(have, u.prev("image")); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err := rename(u.next("image"), have); err != nil {
			return err
		}
	}
	if t.Program != "" {
		for _, name := range u.programs() {
			if err := replace(u.next(name), u.installed(name)); err != nil {
				return err
			}
		}
	}
	return nil
}

// Begin is called when the service starts, before anything else. If it returns
// true, it has put the version before back, and the service must restart.
func (u *Updater) Begin() (restart bool, err error) {
	s, err := Read(u.Paths)
	if err != nil || s.Trial == nil {
		return false, err
	}
	switch s.Trial.Phase {
	case switching: // cut short: neither version is to blame
		return true, u.Back("", false)
	case undoing:
		return true, u.Back("", true)
	}
	if s.Trial.Starts >= maxStarts {
		return true, u.Back(fmt.Sprintf("it started %d times and never got as far as being ready for jobs", s.Trial.Starts), true)
	}
	return false, change(u.Paths, func(s *State) { s.Trial.Starts++ })
}

// Confirm ends the trial: the new versions work.
func (u *Updater) Confirm() error {
	return Files(u.Paths, func() error {
		err := change(u.Paths, func(s *State) {
			if t := s.Trial; t != nil {
				s.Last, s.At, s.Trial, s.Problem = "updated to "+t.What(), time.Now(), nil, ""
			}
		})
		return errors.Join(err, os.RemoveAll(u.prev("")))
	})
}

// What names the versions tried.
func (t Trial) What() string {
	var all []string
	if t.Program != "" {
		all = append(all, app.Name+" "+t.Program)
	}
	if t.Image != "" {
		all = append(all, "VM image "+t.Image)
	}
	return strings.Join(all, " and ")
}

// Untried reports that the service has not started with the new versions yet.
func (t Trial) Untried() bool { return t.Phase == trying && t.Starts == 0 }

// Back puts the versions before back. blame keeps the new ones from being tried
// again.
func (u *Updater) Back(why string, blame bool) error {
	return Files(u.Paths, func() error { return u.back(why, blame) })
}

// back can be repeated: a power cut may end it anywhere.
func (u *Updater) back(why string, blame bool) error {
	var t Trial
	err := change(u.Paths, func(s *State) {
		if s.Trial == nil {
			return
		}
		s.Trial.Phase, t = undoing, *s.Trial
		if blame && why != "" {
			s.Last, s.At = t.What()+" was taken back: "+why, time.Now()
			if t.Program != "" {
				s.Refused[key("program", t.Program)] = why
			}
			if t.Image != "" {
				s.Refused[key("image", t.Image)] = why
			}
		}
	})
	if err != nil {
		return err
	}
	if t.Program != "" {
		for _, name := range u.programs() {
			if err := replace(u.prev(name), u.installed(name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	if _, err := os.Stat(u.prev("image")); err == nil {
		// The failed one goes back to where it came from: a trial that was only cut
		// short can then be repeated without another download.
		have := image.Dir(u.Paths)
		if _, err := os.Stat(have); err == nil {
			if err := errors.Join(os.RemoveAll(u.next("image")), rename(have, u.next("image"))); err != nil {
				return err
			}
		}
		if err := rename(u.prev("image"), have); err != nil {
			return err
		}
	}
	if blame {
		if err := os.RemoveAll(u.next("")); err != nil {
			return err
		}
	}
	if err := change(u.Paths, func(s *State) {
		s.Trial, s.Now = nil, false
		if blame {
			s.Program, s.Image = nil, nil
		}
	}); err != nil {
		return err
	}
	return os.RemoveAll(u.prev(""))
}

// Tidy removes what is left of versions that are not wanted any more, and
// repairs an image installation that was cut short.
func (u *Updater) Tidy() error {
	return Files(u.Paths, func() error {
		s, err := Read(u.Paths)
		if err != nil || s.Trial != nil {
			return err
		}
		errs := []error{image.Repair(image.Dir(u.Paths)), os.RemoveAll(u.prev(""))}
		if s.Program == nil {
			for _, name := range u.programs() {
				errs = append(errs, os.RemoveAll(u.next(name)), os.RemoveAll(u.next(name)+".part"))
			}
		}
		if s.Image == nil {
			errs = append(errs, os.RemoveAll(u.next("image")))
		}
		return errors.Join(errs...)
	})
}

// replace copies a file over another in one step. The old one stays intact for
// whoever has it open or linked.
func replace(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.CreateTemp(filepath.Dir(to), "."+filepath.Base(to)+".new-*")
	if err != nil {
		return err
	}
	defer os.Remove(out.Name())
	_, err = io.Copy(out, in)
	if err := errors.Join(err, out.Chmod(0o755), out.Sync(), out.Close()); err != nil {
		return err
	}
	return rename(out.Name(), to)
}

// rename is on the disk when it returns.
func rename(from, to string) error {
	if err := os.Rename(from, to); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(to))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// Request asks a running service to switch soon, although updates may be off.
func (u *Updater) Request() error {
	return change(u.Paths, func(s *State) { s.Now, s.Problem = true, "" })
}
