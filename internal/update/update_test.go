package update

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/disk"
	"github.com/RamonEspinosa/homerun/internal/ghrunner"
	"github.com/RamonEspinosa/homerun/internal/image"
	"github.com/RamonEspinosa/homerun/internal/release"
	"github.com/RamonEspinosa/homerun/internal/release/fake"
)

var ctx = context.Background()

type rig struct {
	*testing.T
	*Updater
	srv  *fake.Server
	root string // what the new version says about root
	fail error  // the new version does not start
}

// machine has version old of the program, and no image.
func machine(t *testing.T) *rig {
	version, built, at := app.Version, app.Built, app.CommitTime
	app.Version, app.Built, app.CommitTime = "v1", "release", "1000"
	uses := usesImage
	usesImage = true
	t.Cleanup(func() { app.Version, app.Built, app.CommitTime, usesImage = version, built, at, uses })
	d := t.TempDir()
	r := &rig{T: t, srv: fake.New(t)}
	r.Updater = &Updater{
		Paths:  config.Paths{ConfigDir: filepath.Join(d, "c"), StateDir: filepath.Join(d, "s")},
		Exe:    filepath.Join(d, "bin", app.Name),
		Source: func() (release.Source, error) { return r.srv.Source(), nil },
		Ask: func(_ context.Context, exe string) (About, error) {
			raw, _ := os.ReadFile(exe)
			version := strings.TrimPrefix(string(raw), app.Name+" ")
			return About{Version: version, Contract: image.OldestContract, Newest: image.Contract, Root: r.root}, r.fail
		},
	}
	_ = os.MkdirAll(filepath.Dir(r.Exe), 0o700)
	for _, name := range r.programs() {
		_ = os.WriteFile(r.installed(name), []byte(name+" v1"), 0o755)
	}
	return r
}

func (r *rig) program(version string, at int64) *release.Program {
	files := map[string][]byte{}
	for _, name := range r.programs() {
		files[name] = []byte(name + " " + version)
	}
	return r.srv.Program(version, time.Unix(at, 0), files)
}

func (r *rig) do(what string, err error) {
	r.Helper()
	if err != nil {
		r.Fatalf("%s: %v", what, err)
	}
}

func (r *rig) state() State {
	r.Helper()
	s, err := Read(r.Paths)
	r.do("state", err)
	return s
}

// get does everything up to the switch.
func (r *rig) get() State {
	r.Helper()
	_, err := r.Look(ctx, false)
	r.do("look", err)
	r.do("program", r.GetProgram(ctx))
	r.do("image", r.GetImage(ctx, nil))
	return r.state()
}

// has checks what is installed.
func (r *rig) has(program, img string) {
	r.Helper()
	for _, name := range r.programs() {
		if raw, _ := os.ReadFile(r.installed(name)); string(raw) != name+" "+program {
			r.Errorf("%s is %q, not %s", name, raw, program)
		}
	}
	have, err := image.Open(image.Dir(r.Paths))
	if img == "" && err != nil {
		return
	}
	if err != nil || have.ImageVersion != img {
		r.Errorf("the image is %q (%v), not %s", have.ImageVersion, err, img)
	}
}

func TestUpdateAndConfirm(t *testing.T) {
	r := machine(t)
	r.srv.Publish(release.Index{Image: r.srv.Image("2027.01.01", image.OldestContract, []byte("one"))})
	r.get()
	_, err := r.TakeImage()
	r.do("first image", err)
	r.has("v1", "2027.01.01")
	if s := r.get(); s.Program != nil || s.Image != nil || s.Checked.IsZero() {
		t.Errorf("nothing is newer: %+v", s)
	}
	// A running VM has its own link to the image.
	vm := filepath.Join(t.TempDir(), "rootfs.img")
	r.do("link", os.Link(filepath.Join(image.Dir(r.Paths), "rootfs.img"), vm))

	r.srv.Publish(release.Index{Program: r.program("v2", 2000), Image: r.srv.Image("2027.02.01", image.OldestContract, []byte("two"))})
	s := r.get()
	if p, i := r.Ready(s, false); !p || !i {
		t.Fatalf("not ready: %+v", s)
	}
	r.has("v1", "2027.01.01")
	r.do("switch", r.Switch(ctx, false, false))
	r.has("v2", "2027.02.01")
	if raw, _ := os.ReadFile(vm); string(raw) != "one" {
		t.Errorf("a running VM's disk changed: %q", raw)
	}
	if err := r.Switch(ctx, false, false); err == nil {
		t.Error("a second switch during the trial")
	}
	again, err := r.Begin()
	if again || err != nil || r.state().Trial.Starts != 1 {
		t.Errorf("%v %v %+v", again, err, r.state().Trial)
	}
	r.do("confirm", r.Confirm())
	r.do("tidy", r.Tidy())
	r.has("v2", "2027.02.01")
	if s := r.state(); s.Trial != nil || !strings.Contains(s.Last, "updated to homerun v2 and VM image 2027.02.01") {
		t.Errorf("%+v", s)
	}
	for _, left := range []string{r.prev(""), r.next("image")} {
		if _, err := os.Stat(left); err == nil {
			t.Errorf("%s is still there", left)
		}
	}
}

func TestVersionThatNeverWorksIsTakenBack(t *testing.T) {
	r := machine(t)
	r.srv.Publish(release.Index{Image: r.srv.Image("2027.01.01", image.OldestContract, []byte("one"))})
	r.get()
	_, _ = r.TakeImage()
	r.srv.Publish(release.Index{Program: r.program("v2", 2000), Image: r.srv.Image("2027.02.01", image.OldestContract, []byte("two"))})
	r.get()
	r.do("switch", r.Switch(ctx, false, false))
	for i := range maxStarts {
		if back, err := r.Begin(); back || err != nil {
			t.Fatalf("start %d: %v %v", i, back, err)
		}
	}
	if back, err := r.Begin(); !back || err != nil {
		t.Fatalf("it started too often: %v %v", back, err)
	}
	r.has("v1", "2027.01.01")
	s := r.get()
	if s.Program != nil || s.Image != nil || len(s.Refused) != 2 || !strings.Contains(s.Last, "taken back") {
		t.Errorf("it would be tried again: %+v", s)
	}
	if s, err := r.Look(ctx, true); err != nil || s.Program == nil || s.Image == nil {
		t.Errorf("a person cannot have it tried again: %+v %v", s, err)
	}
	// The next version is not refused.
	r.srv.Publish(release.Index{Program: r.program("v3", 3000)})
	if s := r.get(); s.Program == nil || s.Program.Version != "v3" {
		t.Errorf("%+v", s.Program)
	}
}

// A power cut can end a switch, or taking it back, after any step.
func TestPowerCutDuringASwitch(t *testing.T) {
	steps := []string{"noted", "image moved away", "image in place", "one program"}
	for n, name := range steps {
		t.Run(name, func(t *testing.T) {
			r := machine(t)
			r.srv.Publish(release.Index{Image: r.srv.Image("2027.01.01", image.OldestContract, []byte("one"))})
			r.get()
			_, _ = r.TakeImage()
			r.srv.Publish(release.Index{Program: r.program("v2", 2000), Image: r.srv.Image("2027.02.01", image.OldestContract, []byte("two"))})
			r.get()
			// As Switch does it.
			_ = os.MkdirAll(r.prev(""), 0o700)
			for _, name := range r.programs() {
				r.do("keep", replace(r.installed(name), r.prev(name)))
			}
			r.do("note", change(r.Paths, func(s *State) {
				s.Trial = &Trial{Phase: switching, Program: "v2", Image: "2027.02.01"}
			}))
			if n >= 1 {
				r.do("away", os.Rename(image.Dir(r.Paths), r.prev("image")))
			}
			if n >= 2 {
				r.do("in place", os.Rename(r.next("image"), image.Dir(r.Paths)))
			}
			if n >= 3 {
				r.do("program", replace(r.next(r.programs()[0]), r.installed(r.programs()[0])))
			}
			if back, err := r.Begin(); !back || err != nil {
				t.Fatal(back, err)
			}
			r.has("v1", "2027.01.01")
			// Nobody is to blame, and nothing has to be downloaded again.
			s := r.state()
			if p, i := r.Ready(s, false); !p || !i || len(s.Refused) > 0 {
				t.Fatalf("%+v", s)
			}
			r.do("switch", r.Switch(ctx, false, false))
			r.has("v2", "2027.02.01")
			// The same for taking it back.
			r.do("note", change(r.Paths, func(s *State) { s.Trial.Phase = undoing }))
			if n >= 1 {
				r.do("away", os.Rename(image.Dir(r.Paths), r.next("image")))
			}
			if n >= 2 {
				r.do("in place", os.Rename(r.prev("image"), image.Dir(r.Paths)))
			}
			if back, err := r.Begin(); !back || err != nil {
				t.Fatal(back, err)
			}
			r.has("v1", "2027.01.01")
		})
	}
}

func TestRootPartWaitsForAPerson(t *testing.T) {
	r := machine(t)
	r.root = "it needs version 2 of the root helper"
	r.srv.Publish(release.Index{Program: r.program("v2", 2000), Image: r.srv.Image("2027.02.01", image.OldestContract, []byte("two"))})
	s := r.get()
	if p, i := r.Ready(s, false); p || !i {
		t.Errorf("program %v, image %v", p, i)
	}
	r.do("switch", r.Switch(ctx, false, false))
	r.has("v1", "2027.02.01") // the runner stays current meanwhile
	r.do("confirm", r.Confirm())
	if s := r.state(); s.Program == nil || s.Program.Root != r.root {
		t.Errorf("%+v", s.Program)
	}
	r.do("by hand", r.Switch(ctx, false, true))
	r.has("v2", "2027.02.01")
}

// What root has installed can change between the download and the switch.
func TestRootPartIsAskedAboutAgain(t *testing.T) {
	r := machine(t)
	r.srv.Publish(release.Index{Program: r.program("v2", 2000)})
	r.get()
	r.root = "another helper is installed now"
	r.do("switch", r.Switch(ctx, false, false))
	r.has("v1", "")
	if s := r.state(); s.Trial != nil || s.Program.Root != r.root {
		t.Errorf("%+v", s)
	}
}

func TestVersionThatDoesNotRunHereIsNotInstalled(t *testing.T) {
	r := machine(t)
	r.fail = errors.New("exec format error")
	r.srv.Publish(release.Index{Program: r.program("v2", 2000)})
	_, _ = r.Look(ctx, false)
	if err := r.GetProgram(ctx); err == nil {
		t.Fatal("no error")
	}
	if s := r.state(); s.Program != nil || len(s.Refused) != 1 || !strings.Contains(s.Problem, "exec format") {
		t.Errorf("%+v", s)
	}
	r.has("v1", "")
}

func TestPublishedVersionsMustNotChange(t *testing.T) {
	r := machine(t)
	r.srv.Publish(release.Index{Image: r.srv.Image("2027.01.01", image.OldestContract, []byte("one"))})
	_, err := r.Look(ctx, false)
	r.do("look", err)
	r.srv.Publish(release.Index{Image: r.srv.Image("2027.01.01", image.OldestContract, []byte("bad"))})
	s, err := r.Look(ctx, false)
	if !errors.Is(err, release.ErrChanged) || s.Image != nil || !strings.Contains(s.Problem, "image 2027.01.01 is not what it was") {
		t.Errorf("%v %+v", err, s)
	}
}

func TestOnlyNewerVersionsAreTaken(t *testing.T) {
	r := machine(t)
	r.srv.Publish(release.Index{Program: r.program("v0", 999)})
	if s := r.get(); s.Program != nil {
		t.Error("an older program was taken")
	}
	r.srv.Publish(release.Index{Program: r.program("v2", 2000)})
	app.Built = ""
	if s := r.get(); s.Program != nil {
		t.Error("somebody's own build would be replaced")
	}
}

func TestAMacTakesNoImage(t *testing.T) {
	r := machine(t)
	usesImage = false
	r.srv.Publish(release.Index{Image: r.srv.Image("2027.01.01", image.OldestContract, []byte("one"))})
	if s := r.get(); s.Image != nil {
		t.Errorf("%+v", s.Image)
	}
}

// The owner may publish the program alone from some day on.
func TestAListWithoutAnImageKeepsTheInstalledOne(t *testing.T) {
	r := machine(t)
	r.srv.Publish(release.Index{Program: r.program("v2", 2000), Image: r.srv.Image("2027.01.01", image.OldestContract, []byte("one"))})
	r.get()
	r.do("switch", r.Switch(ctx, false, false))
	r.has("v2", "2027.01.01")
	app.Version, app.CommitTime = "v2", "2000"
	r.do("confirm", r.Confirm())
	r.srv.Publish(release.Index{Program: r.program("v3", 3000)})
	s := r.get()
	if s.Problem != "" || s.Image != nil || s.Program == nil || s.Program.Version != "v3" || s.List.Number != 2 {
		t.Errorf("%+v", s)
	}
	r.do("switch", r.Switch(ctx, false, false))
	r.has("v3", "2027.01.01")
}

// As on a Mac while only Linux programs are published.
func TestNothingForThisMachineIsNotUpToDate(t *testing.T) {
	r := machine(t)
	usesImage = false
	p := r.program("v2", 2000)
	p.Files = map[string]map[string]release.File{"plan9-mips": p.Files[release.Platform()]}
	r.srv.Publish(release.Index{Program: p, Image: r.srv.Image("2027.01.01", image.OldestContract, []byte("one"))})
	if s, err := r.Look(ctx, true); !errors.Is(err, release.ErrNone) || s.Program != nil || s.Image != nil {
		t.Errorf("%v, %+v", err, s)
	}
	if _, err := r.Look(ctx, false); err != nil {
		t.Error("the service complains, too:", err)
	}
	usesImage = true // a Linux machine that has at least an image
	if s, err := r.Look(ctx, true); err != nil || s.Image == nil {
		t.Errorf("%v, %+v", err, s)
	}
}

// A list has one version of the image, for the kinds of machines that it names. A machine
// takes the one of its own kind, and keeps its image, such as one that was built on it,
// as long as there is none.
func TestAListForSeveralKindsOfMachines(t *testing.T) {
	r := machine(t)
	both := []string{fake.Other(), image.Arch()}
	other := both[:1]
	list := func(arches []string, version string) release.Index {
		return release.Index{Program: r.program("v1", 1000), Image: r.srv.ImageFor(arches, version, image.OldestContract, []byte("disk "+version))}
	}
	installed := func(version string) {
		t.Helper()
		if have, err := image.Open(image.Dir(r.Paths)); err != nil || have.ImageVersion != version || have.Arch != image.Arch() {
			t.Errorf("%s for %s, not %s: %v", have.ImageVersion, have.Arch, version, err)
		}
	}
	nothing := func(why string) {
		t.Helper()
		if s, err := r.Look(ctx, true); err != nil || s.Image != nil || s.Problem != "" {
			t.Errorf("%s: %v %+v", why, err, s)
		}
		r.do(why, r.GetImage(ctx, nil))
	}

	own := t.TempDir() // as image/build.sh leaves it
	built := fake.New(t).Image("2027.01.01", image.OldestContract, []byte("own disk"))
	for name, raw := range map[string][]byte{"manifest.json": built.Manifests[image.Arch()], "vmlinux": []byte("kernel 2027.01.01"), "rootfs.img": []byte("own disk")} {
		r.do(name, os.WriteFile(filepath.Join(own, name), raw, 0o600))
	}
	_, _, err := image.Install(own, image.Dir(r.Paths))
	r.do("own build", err)

	r.srv.Publish(list(other, "2027.02.01"))
	nothing("a newer one for other machines")
	r.srv.Publish(list(both, "2027.01.01"))
	nothing("the version that was built here")
	installed("2027.01.01")

	r.srv.Publish(list(both, "2027.03.01"))
	if s, err := r.Look(ctx, false); err != nil || s.Image == nil || len(s.Image.Manifests) != 1 {
		t.Fatalf("%v %+v", err, s)
	}
	r.do("image", r.GetImage(ctx, nil))
	_, err = r.TakeImage()
	r.do("install", err)
	installed("2027.03.01")
	if raw, _ := os.ReadFile(filepath.Join(image.Dir(r.Paths), "rootfs.img")); string(raw) != "disk 2027.03.01" {
		t.Errorf("installed: %q", raw)
	}
	for _, asked := range r.srv.Requests {
		if strings.Contains(asked, fake.Other()) {
			t.Errorf("it downloaded %s", asked)
		}
	}

	// One that is downloaded is not installed once the list has none for this machine.
	r.srv.Publish(list(both, "2027.04.01"))
	_, err = r.Look(ctx, false)
	r.do("look", err)
	r.do("image", r.GetImage(ctx, nil))
	r.srv.Publish(list(other, "2027.05.01"))
	nothing("its kind left out")
	r.do("tidy", r.Tidy())
	if _, img := r.Ready(r.state(), true); img {
		t.Error("it would install one that is not on the list any more")
	}
	installed("2027.03.01")
	r.srv.Publish(list(both, "2027.06.01"))
	if s, err := r.Look(ctx, false); err != nil || s.Image == nil || s.Image.Version != "2027.06.01" {
		t.Errorf("back on the list: %v %+v", err, s)
	}
}

// An image for a later contract waits for the program that understands it.
func TestImageAndProgramMustFit(t *testing.T) {
	r := machine(t)
	r.srv.Publish(release.Index{Image: r.srv.Image("2027.01.01", image.Contract+1, []byte("later"))})
	_, err := r.Look(ctx, false)
	r.do("look", err)
	if err := r.GetImage(ctx, nil); err == nil || len(r.srv.Requests) > 0 {
		t.Errorf("an unusable image was downloaded: %v", err)
	}
	if p, i := r.Ready(r.state(), false); p || i {
		t.Error("an unusable image would be installed")
	}
}

// A machine that built its image keeps the first contract, and still gets new programs,
// also from a program that knows only one number.
func TestAnOlderImageDoesNotKeepAProgramAway(t *testing.T) {
	old := image.Manifest{Contract: image.OldestContract}
	for _, c := range []struct {
		p    NextProgram
		m    image.Manifest
		want bool
	}{
		{NextProgram{Contract: 1, Newest: 2}, old, true},
		{NextProgram{Contract: 1, Newest: 2}, image.Manifest{Contract: 2}, true},
		{NextProgram{Contract: 1, Newest: 2}, image.Manifest{Contract: 3}, false},
		{NextProgram{Contract: 1}, old, true}, // up to v0.2.0
		{NextProgram{Contract: 1}, image.Manifest{Contract: 2}, false},
		{NextProgram{Contract: 2, Newest: 3}, old, false},
	} {
		if got := c.p.takes(c.m); got != c.want {
			t.Errorf("%d to %d, image %d: %v", c.p.Contract, c.p.Newest, c.m.Contract, got)
		}
	}
	r := machine(t)
	r.srv.Publish(release.Index{Image: r.srv.Image("2027.01.01", image.OldestContract, []byte("one"))})
	r.get()
	if err := r.GetImage(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := r.TakeImage(); err != nil {
		t.Fatal(err)
	}
	r.srv.Publish(release.Index{Program: r.program("v2", 2000)})
	r.get()
	if p, i := r.Ready(r.state(), false); !p || i {
		t.Error("the program is not installed beside an older image", p, i)
	}
}

// An image that names a runner replaces another one only when that is here. The program
// does not wait for it.
func TestAnImageIsNotInstalledBeforeItsRunner(t *testing.T) {
	r := machine(t)
	r.srv.Publish(release.Index{Program: r.program("v2", 2000), Image: r.srv.Image("2027.02.01", image.Contract, []byte("two"))})
	r.get()
	r.do("image", r.GetImage(ctx, nil))
	if p, i := r.Ready(r.state(), false); !p || i || !r.WantsRunner(r.state()) {
		t.Error("ready without its runner:", p, i)
	}
	offline := errors.New("503")
	if err := r.GetRunner(func(string) (bool, error) { return false, offline }); !errors.Is(err, offline) {
		t.Error(err)
	}
	if s := r.state(); s.Image == nil || !s.Image.Ready || !strings.Contains(s.Problem, "waits for GitHub's runner") {
		t.Errorf("%+v", s)
	}
	n := len(r.srv.Requests)
	r.do("tidy", r.Tidy())
	r.do("runner", r.GetRunner(func(dir string) (bool, error) {
		img, err := image.Open(dir)
		if err != nil {
			return false, err
		}
		store := ghrunner.Open(ghrunner.Dir(r.Paths))
		_ = os.MkdirAll(filepath.Dir(store.Making()), 0o700)
		_ = os.WriteFile(store.Making(), []byte("disk"), 0o600)
		disk, _ := image.Sum(store.Making())
		made := ghrunner.Runner{Version: img.Runner.Version, Disk: disk}
		_, err = store.Adopt(made, func(s *ghrunner.State) { s.Ahead, s.AheadFor = &made, img.Runner.SHA256 })
		return false, err
	}))
	if p, i := r.Ready(r.state(), false); !p || !i || r.WantsRunner(r.state()) || len(r.srv.Requests) != n {
		t.Error("its runner is here:", p, i, r.srv.Requests[n:])
	}

	// One that can never work is given up, until a person asks.
	r = machine(t)
	r.srv.Publish(release.Index{Image: r.srv.Image("2027.02.01", image.Contract, []byte("two"))})
	r.get()
	r.do("image", r.GetImage(ctx, nil))
	_ = r.GetRunner(func(string) (bool, error) { return true, errors.New("it does not start") })
	r.get()
	if s := r.state(); s.Image != nil || !strings.Contains(s.Last, "2027.02.01 was not installed") {
		t.Errorf("%+v", s)
	}
	if _, err := os.Stat(r.next("image")); err == nil {
		t.Error("its files are still there")
	}
	if s, err := r.Look(ctx, true); err != nil || s.Image == nil {
		t.Errorf("a person cannot have it tried again: %v %+v", err, s)
	}
}

// A look can find the next version while the runner of this one is tried.
func TestOnlyTheTriedImageIsGivenUp(t *testing.T) {
	r := machine(t)
	r.srv.Publish(release.Index{Image: r.srv.Image("2027.02.01", image.Contract, []byte("two"))})
	r.get()
	r.do("image", r.GetImage(ctx, nil))
	_ = r.GetRunner(func(string) (bool, error) {
		r.srv.Publish(release.Index{Image: r.srv.Image("2027.03.01", image.Contract, []byte("three"))})
		_, err := r.Look(ctx, false)
		r.do("look", err)
		r.do("request", r.Request())
		return true, errors.New("it does not start")
	})
	s := r.state()
	if s.Image == nil || s.Image.Version != "2027.03.01" || !s.Now || !strings.Contains(s.Last, "2027.02.01 was not installed") {
		t.Errorf("%+v", s)
	}
	if len(s.Refused) != 1 || s.Refused[key("image", "2027.02.01")] == "" {
		t.Errorf("refused: %v", s.Refused)
	}
	r.do("the next one", r.GetImage(ctx, nil))
	if _, err := image.Open(r.next("image")); err != nil {
		t.Error(err)
	}
}

func TestDamagedDownloadIsNotInstalled(t *testing.T) {
	r := machine(t)
	r.srv.Publish(release.Index{Program: r.program("v2", 2000)})
	r.get()
	_ = os.WriteFile(r.next(app.Name), []byte("something else"), 0o755)
	if err := r.Switch(ctx, false, false); err == nil {
		t.Error("no error")
	}
	r.has("v1", "")
	if s := r.state(); s.Trial != nil || s.Program.Ready {
		t.Errorf("%+v", s)
	}
}

func TestDamagedStateCountsAsNone(t *testing.T) {
	r := machine(t)
	_ = os.MkdirAll(r.Paths.StateDir, 0o700)
	_ = os.WriteFile(stateFile(r.Paths), nil, 0o600)
	if back, err := r.Begin(); back || err != nil {
		t.Error(back, err)
	}
	r.do("change", change(r.Paths, func(s *State) { s.Now = true }))
}

// Such as one published under the wrong name. Installed, it would be replaced by
// itself again and again.
func TestProgramWithAnotherVersionIsNotInstalled(t *testing.T) {
	r := machine(t)
	p := r.program("v2", 2000)
	p.Version = "v3"
	r.srv.Publish(release.Index{Program: p})
	_, _ = r.Look(ctx, false)
	if err := r.GetProgram(ctx); err == nil || !strings.Contains(err.Error(), "published as v3 says that it is v2") {
		t.Error(err)
	}
	if s := r.state(); s.Program != nil || len(s.Refused) != 1 {
		t.Errorf("%+v", s)
	}
}

func TestSlowMachineDoesNotCountAgainstAVersion(t *testing.T) {
	r := machine(t)
	r.fail = errSlow
	r.srv.Publish(release.Index{Program: r.program("v2", 2000)})
	_, _ = r.Look(ctx, false)
	if err := r.GetProgram(ctx); err == nil {
		t.Error("no error")
	}
	if s := r.state(); s.Program == nil || s.Program.Ready || len(s.Refused) != 0 || s.Problem == "" {
		t.Errorf("%+v", s)
	}
	r.fail = nil
	r.do("again", r.GetProgram(ctx))
	if s := r.state(); !s.Program.Ready {
		t.Errorf("%+v", s.Program)
	}
}

func TestNothingIsTakenWhileReleasesAreUnsigned(t *testing.T) {
	releases := fake.New(t)
	release.Open = "" // its cleanup puts it back
	asked := false
	x := &Updater{Paths: config.Paths{StateDir: t.TempDir()}, Source: func() (release.Source, error) { asked = true; return releases.Source(), nil }}
	if _, err := x.Look(t.Context(), true); !errors.Is(err, release.ErrClosed) || asked {
		t.Error("a look:", err, asked)
	}
	if err := x.Switch(t.Context(), false, true); !errors.Is(err, release.ErrClosed) {
		t.Error("a switch:", err)
	}
}

// The image must not take what running jobs may still write.
func TestRoomCountsTheDisksOfRunningJobs(t *testing.T) {
	const scratch, cache = 16 << 10, 20 << 10
	for _, c := range []struct {
		free, jobs int
		want       bool
	}{
		{disk.KeepMB + 2048 + scratch, 1, false}, // the cache disk is missing
		{disk.KeepMB + 2048 + scratch + cache, 1, true},
		{disk.KeepMB + 2048 + scratch + cache, 2, false},
		{disk.KeepMB + 2048 + 2*(scratch+cache), 2, true},
	} {
		if got := enough(c.free, c.jobs); got != c.want {
			t.Errorf("%d MB free with %d jobs: %v", c.free, c.jobs, got)
		}
	}
}

// Someone who can push may keep newer lists away. What waits here must not be
// installed for ever then, because a newer list may have withdrawn it.
func TestNothingIsInstalledAfterItsListExpired(t *testing.T) {
	r := machine(t)
	list := release.Index{Number: 1, Program: r.program("v2", 2000), Image: r.srv.Image("2027.02.01", image.OldestContract, []byte("two"))}
	r.srv.Publish(list)
	s := r.get()
	if p, i := r.Ready(s, false); !p || !i || s.List.Expires <= time.Now().Unix() {
		t.Fatalf("not ready: %+v", s.List)
	}
	set := func(expires int64) {
		r.do("change", change(r.Paths, func(s *State) { s.List.Expires = expires }))
	}
	// A state file from before this field: it waits on, until the next look knows more.
	set(0)
	if p, i := r.Ready(r.state(), false); !p || !i {
		t.Error("an update that waited before the program was updated is stuck")
	}
	set(time.Now().Unix() - 1)
	s = r.state()
	if p, i := r.Ready(s, false); p || i || r.Missing(s) != 0 {
		t.Errorf("still waits: %+v", s)
	}
	if err := r.Switch(ctx, false, false); err == nil {
		t.Error("installed after the list expired")
	}
	r.has("v1", "")
	if r.state().List.Number != 1 {
		t.Error("the machine forgot which list it has seen")
	}
	// A new list with the same versions brings them back.
	list.Number = 2
	r.srv.Publish(list)
	r.get()
	r.do("switch", r.Switch(ctx, false, false))
	r.has("v2", "2027.02.01")
}

func TestANewerListWithdrawsAVersion(t *testing.T) {
	r := machine(t)
	r.srv.Publish(release.Index{Program: r.program("v2", 2000)})
	before := r.get()
	r.srv.Publish(release.Index{Image: r.srv.Image("2027.02.01", image.OldestContract, []byte("two"))})
	if s, err := r.Look(ctx, false); err != nil || s.Program != nil {
		t.Errorf("%v %+v", err, s.Program)
	}
	// The state file is from an old backup, but the other note of the list is not.
	r.do("old state", config.WriteJSON(stateFile(r.Paths), before))
	if p, _ := r.Ready(r.state(), false); p {
		t.Error("a version of an older list still waits")
	}
}
