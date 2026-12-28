//go:build linux

package cli

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/credential"
	"github.com/RamonEspinosa/homerun/internal/dispatch"
	"github.com/RamonEspinosa/homerun/internal/ghrunner"
	"github.com/RamonEspinosa/homerun/internal/githubapi"
	"github.com/RamonEspinosa/homerun/internal/image"
	"github.com/RamonEspinosa/homerun/internal/release"
	"github.com/RamonEspinosa/homerun/internal/release/fake"
	"github.com/RamonEspinosa/homerun/internal/secret"
	"github.com/RamonEspinosa/homerun/internal/service"
	"github.com/RamonEspinosa/homerun/internal/update"
)

// published is a machine that is signed in where releases come from.
func published(t *testing.T) (machine, *fake.Server) {
	m, srv := fresh(t), fake.New(t)
	githubapi.DefaultBase = srv.URL // fresh puts it back
	repo, built := app.Repo, app.Built
	app.Repo, app.Built = "o/project", "release"
	t.Cleanup(func() { app.Repo, app.Built = repo, built })
	if err := errors.Join(config.Save(m.paths, config.Defaults()),
		credential.Save(m.paths, credential.Credential{Token: secret.New(fake.Token)})); err != nil {
		t.Fatal(err)
	}
	return m, srv
}

func (m machine) getImage() (string, bool) {
	m.Helper()
	var out bytes.Buffer
	ok, err := (&ui{out: &out}).getImage(context.Background(), m.paths, "")
	if err != nil {
		m.Fatal(err)
	}
	return out.String(), ok
}

func TestSetupDownloadsTheImage(t *testing.T) {
	m, srv := published(t)
	srv.NoFiles = true
	out, ok := m.getImage()
	if ok {
		t.Error("there is no image, but setup would go on")
	}
	m.want(out, "Contents: read")
	m.want(out, "image/build.sh")

	srv.Set(func(s *fake.Server) { s.NoFiles = false })
	srv.Publish(release.Index{Image: srv.Image("2027.01.01", image.OldestContract, []byte("disk"))})
	out, ok = m.getImage()
	m.want(out, "version 2027.01.01 downloaded and checked")
	if img, err := image.Open(image.Dir(m.paths)); !ok || err != nil || img.RunnerVersion != "2.1" {
		t.Error(img, err)
	}
	n := len(srv.Requests)
	if out, ok = m.getImage(); !ok || len(srv.Requests) != n {
		t.Error("downloaded again")
	}
	m.want(out, "version 2027.01.01 is installed")

	// GitHub is down: what is there goes on working.
	srv.Set(func(s *fake.Server) { s.Hidden = true })
	if out, ok = m.getImage(); !ok {
		t.Error("setup stopped although an image is installed")
	}
	m.want(out, "is installed")
}

// A first setup, from the first command to the installed image, without a build. This
// machine's own credential does not reach the releases, so there is one for updates.
func TestFirstSetupInstallsThePublishedImage(t *testing.T) {
	m := fresh(t)
	jobs, err := url.Parse(githubapi.DefaultBase) // fresh puts it back
	if err != nil {
		t.Fatal(err)
	}
	srv := fake.New(t)
	releases, _ := url.Parse(srv.URL)
	both := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		to := jobs
		if strings.HasPrefix(r.URL.Path, "/repos/o/project") {
			to = releases
		}
		httputil.NewSingleHostReverseProxy(to).ServeHTTP(w, r)
	}))
	t.Cleanup(both.Close)
	githubapi.DefaultBase = both.URL
	repo, built := app.Repo, app.Built
	app.Repo, app.Built = "o/project", "release"
	t.Cleanup(func() { app.Repo, app.Built = repo, built })
	if err := credential.Save(updateLogin(m.paths), credential.Credential{Token: secret.New(fake.Token)}); err != nil {
		t.Fatal(err)
	}
	setup := []string{"setup", "--no-system", "--token-file", m.file, "--repo", "o/private"}

	// As long as no image is on the list, setup names the local build.
	srv.Publish(release.Index{Program: srv.Program("v2", time.Unix(2000, 0), map[string][]byte{app.Name: []byte("v2"), app.Name + "-root": []byte("v2")})})
	out, _ := m.run("", setup...)
	m.want(out, "no published image fits this machine")
	m.want(out, "image/build.sh")
	if _, err := os.Stat(image.Dir(m.paths)); err == nil {
		t.Error("something was installed")
	}

	srv.Publish(release.Index{Image: srv.Image("2027.01.01", image.OldestContract, []byte("disk"))})
	out, _ = m.run("", setup...)
	m.want(out, "version 2027.01.01 downloaded and checked")
	if strings.Contains(out, "image/build.sh") {
		t.Error("it still asks for a build:", out)
	}
	if img, err := image.Open(image.Dir(m.paths)); err != nil || img.ImageVersion != "2027.01.01" {
		t.Error(img, err)
	}
	if from, _ := image.BuildDir(); func() bool { _, err := os.Stat(from); return err == nil }() {
		t.Error("there is a local build")
	}
}

// Whatever is wrong with a published image, a first setup installs nothing of it.
func TestSetupRefusesAWrongImage(t *testing.T) {
	const version = "2027.01.01"
	asset := "rootfs-" + image.Arch() + ".img"
	for name, c := range map[string]struct {
		spoil func(*fake.Server)
		want  string
	}{
		"another disk of the same size": {func(s *fake.Server) { s.Put("image-"+version, asset, []byte("dusk")) }, "differs from the checksum"},
		"the same, and GitHub names no digest": {func(s *fake.Server) {
			s.Put("image-"+version, asset, []byte("dusk"))
			s.Set(func(s *fake.Server) { s.NoDigest = true })
		}, "differs from the checksum"},
		"another kernel": {func(s *fake.Server) { s.Put("image-"+version, "vmlinux-"+image.Arch(), []byte("bad")) }, "differs from the checksum"},
		"a list that was changed": {func(s *fake.Server) {
			index, signature := s.Files()
			s.Replace(bytes.Replace(index, []byte(version), []byte("2027.01.02"), 1), signature)
		}, "has signed exactly this list"},
		"somebody else's signature": {func(s *fake.Server) {
			index, _ := s.Files()
			s.Replace(index, fake.NewSigner().Sign(index, release.Namespace))
		}, "has signed exactly this list"},
		"a signature for something else": {func(s *fake.Server) {
			index, _ := s.Files()
			s.Replace(index, fake.Owner().Sign(index, "file"))
		}, "has signed exactly this list"},
		"no signature": {func(s *fake.Server) {
			index, _ := s.Files()
			s.Replace(index, nil)
		}, "it is not signed"},
	} {
		t.Run(name, func(t *testing.T) {
			m, srv := published(t)
			srv.Publish(release.Index{Image: srv.Image(version, image.OldestContract, []byte("disk"))})
			c.spoil(srv)
			out, ok := m.getImage()
			if ok {
				t.Error("setup would go on")
			}
			m.want(out, c.want)
			m.want(out, "image/build.sh")
			if _, err := os.Stat(image.Dir(m.paths)); err == nil {
				t.Error("something was installed")
			}
		})
	}
}

// Whether a machine can download its image or has to build it, the signed list decides.
func TestSetupGoesByTheListForItsKindOfMachine(t *testing.T) {
	m, srv := published(t)
	program := srv.Program("v2", time.Unix(2000, 0), map[string][]byte{app.Name: []byte("v2"), app.Name + "-root": []byte("v2")})
	srv.Publish(release.Index{Program: program, Image: srv.ImageFor([]string{fake.Other()}, "2027.01.01", image.OldestContract, []byte("disk"))})
	out, ok := m.getImage()
	if ok {
		t.Error("setup would go on without an image")
	}
	m.want(out, "no published image fits this machine")
	m.want(out, "image/build.sh")
	srv.Publish(release.Index{Program: program, Image: srv.ImageFor([]string{fake.Other(), image.Arch()}, "2027.02.01", image.OldestContract, []byte("disk"))})
	if out, ok = m.getImage(); !ok {
		t.Error("it was not installed")
	}
	m.want(out, "version 2027.02.01 downloaded and checked")
	// Both texts are for all machines, and must not claim more than the list may say.
	for _, args := range [][]string{{"setup", "--dry-run"}, {"update", "--help"}} {
		out, _ := m.run("", args...)
		if strings.Contains(out, "none is published") || strings.Contains(out, "Intel") {
			t.Errorf("%v: %s", args, out)
		}
	}
}

// buildImage is what image/build.sh would leave.
func (m machine) buildImage(version string) {
	from, _ := image.BuildDir()
	s := fake.New(m)
	i := s.Image(version, image.OldestContract, []byte("own disk"))
	_ = os.MkdirAll(from, 0o700)
	_ = os.WriteFile(filepath.Join(from, "vmlinux"), []byte("kernel "+version), 0o600)
	_ = os.WriteFile(filepath.Join(from, "rootfs.img"), []byte("own disk"), 0o600)
	_ = os.WriteFile(filepath.Join(from, "manifest.json"), i.Manifests[image.Arch()], 0o600)
}

// The published image comes without GitHub's runner. Until that is here, everything says so.
func TestAMissingRunnerIsNamed(t *testing.T) {
	m, srv := published(t)
	srv.Publish(release.Index{Image: srv.Image("2027.01.01", image.Contract, []byte("disk"))})
	m.getImage()
	if !lacksRunner(m.paths) || !strings.Contains(versions(m.paths), "runner not here yet") {
		t.Error("nobody notices:", versions(m.paths))
	}
	m.serve(0)
	if err := config.WriteJSON(filepath.Join(m.paths.StateDir, "status.json"), service.Status{Version: "v1", Updated: time.Now()}); err != nil {
		t.Fatal(err)
	}
	store := ghrunner.Open(ghrunner.Dir(m.paths))
	_ = store.Change(func(s *ghrunner.State) { s.Problem = "its checksum is wrong" })
	out, _ := m.run("", "status")
	m.want(out, "is not here yet, so no job starts: its checksum is wrong")
	disk := store.Path("2.300.0")
	_ = os.MkdirAll(filepath.Dir(disk), 0o700)
	_ = os.WriteFile(disk, []byte("runner"), 0o600)
	here, _ := image.Sum(disk)
	_ = store.Change(func(s *ghrunner.State) {
		s.Problem, s.Good, s.Checked = "", &ghrunner.Runner{Version: "2.300.0", Disk: here}, time.Now()
	})
	out, _ = m.run("", "status")
	m.want(out, "GitHub's runner 2.300.0, kept current by itself")
	if lacksRunner(m.paths) {
		t.Error("it is here")
	}
	_ = os.WriteFile(disk, []byte("damage"), 0o600)
	if !lacksRunner(m.paths) {
		t.Error("a damaged one counts")
	}
}

// Setup puts an image without a runner in the place of one that works only once its
// runner is here. Until then, the service goes on with what is installed.
func TestSetupKeepsAnImageThatWorks(t *testing.T) {
	m, srv := published(t)
	srv.Publish(release.Index{Image: srv.Image("2027.01.01", image.OldestContract, []byte("one"))})
	m.getImage()
	srv.Publish(release.Index{Image: srv.Image("2027.02.01", image.Contract, []byte("two"))})
	out, ok := m.getImage()
	m.want(out, "2027.02.01 is here, and replaces it once")
	if img, err := image.Open(image.Dir(m.paths)); !ok || err != nil || img.ImageVersion != "2027.01.01" {
		t.Error(ok, img, err)
	}
	if s, _ := update.Read(m.paths); s.Image == nil || !s.Image.Ready || !s.Now {
		t.Errorf("the service does not take over: %+v", s)
	}
	m.serve(0)
	out, _ = m.run("", "status")
	m.want(out, "2027.02.01 waits for GitHub's runner")

	// With updates off, the service gets it only if a person asked for it.
	if out, err := m.run("", "config", "updates", "off"); err != nil {
		t.Fatal(out)
	}
	out, _ = m.run("", "status")
	m.want(out, "2027.02.01 waits for GitHub's runner")
	s, _ := update.Read(m.paths)
	s.Now = false
	if err := config.WriteJSON(filepath.Join(m.paths.StateDir, "update.json"), s); err != nil {
		t.Fatal(err)
	}
	out, _ = m.run("", "status")
	m.want(out, "2027.02.01 is available; `homerun update` installs it")
}

func TestOwnBuildIsUsedUnlessItIsOlder(t *testing.T) {
	m, srv := published(t)
	srv.Publish(release.Index{Image: srv.Image("2027.02.01", image.OldestContract, []byte("disk"))})
	m.buildImage("2027.01.01")
	out, _ := m.getImage()
	m.want(out, "version 2027.01.01 installed from")
	if len(srv.Requests) > 0 {
		t.Error("it downloaded one, too")
	}
	x := &update.Updater{Paths: m.paths, Source: func() (release.Source, error) { return srv.Source(), nil }}
	if _, err := x.Look(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if err := x.GetImage(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := x.TakeImage(); err != nil {
		t.Fatal(err)
	}
	// Setup must not go back to the old build.
	out, _ = m.getImage()
	m.want(out, "version 2027.02.01 is installed")
}

func TestSetupKeepsANewerImageWithoutReleases(t *testing.T) {
	m, _ := published(t)
	m.buildImage("2027.02.01")
	m.getImage()
	from, _ := image.BuildDir()
	_ = os.RemoveAll(from) // the installed files are links to these
	m.buildImage("2027.01.01")
	open := release.Open
	release.Open = ""
	t.Cleanup(func() { release.Open = open })
	out, ok := m.getImage()
	m.want(out, "version 2027.02.01 is installed")
	if have, err := image.Peek(image.Dir(m.paths)); !ok || err != nil || have.ImageVersion != "2027.02.01" {
		t.Error(ok, err, have.ImageVersion)
	}
}

func TestStatusTellsAboutUpdates(t *testing.T) {
	m, srv := published(t)
	x := &update.Updater{Paths: m.paths, Source: func() (release.Source, error) { return srv.Source(), nil }}
	srv.Publish(release.Index{})
	seen, err := x.Look(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	st := update.State{List: seen.List, Checked: time.Now(), Last: "homerun v3 was taken back: a hole", At: time.Now(),
		Program: &update.NextProgram{Program: release.Program{Version: "v4"}, Ready: true, Root: "it needs version 2 of the root helper"}}
	if err := config.WriteJSON(filepath.Join(m.paths.StateDir, "update.json"), st); err != nil {
		t.Fatal(err)
	}
	out, _ := m.run("", "status")
	for _, part := range []string{"automatic, last checked", "v4 waits for you", "version 2 of the root helper", "never happens by itself", "asks for sudo", "taken back: a hole"} {
		m.want(out, part)
	}
	if out, err := m.run("", "config", "updates", "off"); err != nil {
		t.Fatal(out)
	}
	out, _ = m.run("", "status")
	m.want(out, "off; `homerun update` gets")
	out, _ = m.run("", "status", "--json")
	var all struct {
		Updates update.State `json:"updates"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSuffix(out, errSilent.Error())), &all); err != nil || all.Updates.Program == nil {
		t.Errorf("%v in %s", err, out)
	}
	defer func(f func() string) { unfixed = f }(unfixed)
	unfixed = func() string { return "a job can do harm" }
	for _, args := range [][]string{{"status"}, {"status", "--json"}} {
		out, _ := m.run("", args...)
		m.want(out, "a job can do harm. Run `homerun setup`")
	}
}

// Once releases are on, `update` builds unsigned source only if a person says so:
// not without a list, which whoever can push could take away, not when the list has
// nothing for this machine, and not for somebody's own build.
func TestUpdateNeverBuildsSourceByItself(t *testing.T) {
	m, srv := published(t)
	app.SourceDir = t.TempDir()
	t.Cleanup(func() { app.SourceDir = "" })
	if err := os.WriteFile(filepath.Join(app.SourceDir, "install"), []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	check := func(what string) string {
		t.Helper()
		for _, built := range []string{"main", "release", ""} {
			app.Built = built
			out, _ := m.run("", "update")
			if strings.Contains(out, "Getting the newest version") || !strings.Contains(out, "update --source") {
				t.Errorf("%s, built %q: %s", what, built, out)
			}
		}
		out, err := m.run("", "update")
		if err == nil {
			t.Errorf("%s: no error: %s", what, out)
		}
		return out
	}
	check("no list")
	p := srv.Program("v2", time.Unix(2000, 0), map[string][]byte{app.Name: []byte("v2")})
	p.Files = map[string]map[string]release.File{"plan9-mips": p.Files[release.Platform()]}
	srv.Publish(release.Index{Program: p})
	m.want(check("nothing for this machine"), "nothing has been published yet for "+release.Platform())
	srv.Set(func(s *fake.Server) { s.Hidden = true })
	check("no access")
	srv.Set(func(s *fake.Server) { s.Hidden = false })
	signers := release.Signers
	release.Signers = "damaged"
	check("no signer")
	release.Signers = signers

	files := map[string][]byte{app.Name: []byte("v2"), app.Name + "-root": []byte("v2")}
	srv.Publish(release.Index{Program: srv.Program("v3", time.Unix(3000, 0), files)})
	app.Built = ""
	if out, err := m.run("", "update"); err != nil || strings.Contains(out, "Getting") || !strings.Contains(out, "update --source") {
		t.Errorf("own build: %v %s", err, out)
	}

	// With --source, and as long as releases are off, it does.
	if out, _ := m.run("", "update", "--source"); !strings.Contains(out, "Getting the newest version") {
		t.Error(out)
	}
	release.Open = "" // published puts it back
	for _, built := range []string{"main", ""} {
		app.Built = built
		if out, _ := m.run("", "update"); !strings.Contains(out, "Getting the newest version") {
			t.Errorf("off, built %q: %s", built, out)
		}
	}
}

func TestAboutIsWhatAnUpdateReads(t *testing.T) {
	m, _ := published(t)
	out, err := m.run("", "about")
	var a update.About
	if e := json.Unmarshal([]byte(out), &a); err != nil || e != nil || a.Contract != image.OldestContract || a.Newest != image.Contract || a.Version != app.Version {
		t.Errorf("%s: %v %v", out, err, e)
	}
	_ = os.WriteFile(m.paths.SettingsFile(), []byte("{"), 0o600)
	if _, err := m.run("", "about"); err == nil {
		t.Error("a version that cannot read the settings would be installed")
	}
}

func TestCredentialForUpdatesOnly(t *testing.T) {
	m, srv := published(t)
	if err := credential.Save(m.paths, credential.Credential{Token: secret.New("other")}); err != nil {
		t.Fatal(err)
	}
	if out, err := m.run("sample-bad", "login", "--updates", "--token-stdin"); err == nil {
		t.Error("a bad one was saved:", out)
	}
	// Not even if the updates would work without it.
	srv.Set(func(s *fake.Server) { s.Public = true })
	srv.Publish(release.Index{})
	if out, err := m.run("sample-bad", "login", "--updates", "--token-stdin"); err == nil {
		t.Error("a bad one was saved for a public repo:", out)
	}
	if src, err := releases(m.paths); err != nil {
		t.Error(err)
	} else if _, err := src.Index(context.Background()); err != nil {
		t.Error("a credential that has ended stops the updates:", err)
	}
	srv.Set(func(s *fake.Server) { s.Public = false })
	if out, err := m.run(fake.Token, "login", "--updates", "--token-stdin"); err != nil {
		t.Fatal(out)
	}
	src, err := releases(m.paths)
	if err != nil {
		t.Fatal(err)
	}
	srv.Publish(release.Index{})
	if _, err := src.Index(context.Background()); err != nil {
		t.Error("updates do not use it:", err)
	}
	if c, _ := credential.Load(m.paths); c.Token.Reveal() != "other" {
		t.Error("it replaced the machine's own")
	}
}

// Uninstalling ends the VMs, and GitHub goes on showing their jobs.
func TestInterruptedRunsAreCancelled(t *testing.T) {
	for _, c := range []struct {
		name  string
		codes map[string]int // of GitHub's answers about cancelling, by run
		want  []string
		not   string
	}{
		{"allowed", nil, []string{"asked to cancel these runs, which can take it some minutes:\n    https://github.com/o/r/actions/runs/12\n    https://github.com/o/r/actions/runs/14"}, "not cancelled"},
		{"read only", map[string]int{"12": 403, "14": 403},
			[]string{`not cancelled: the credential lacks the permission "Actions: read and write"`, "Cancel them there:\n    https://github.com/o/r/actions/runs/12\n    https://github.com/o/r/actions/runs/14"}, "asked to cancel"},
		{"one has ended", map[string]int{"14": 409},
			[]string{"minutes:\n    https://github.com/o/r/actions/runs/12\n", "not cancelled: GitHub answered 409", "there:\n    https://github.com/o/r/actions/runs/14"}, "lacks"},
		{"rate limit", map[string]int{"12": 429, "14": 403},
			[]string{"not cancelled: GitHub answered 403", "there:\n    https://github.com/o/r/actions/runs/12\n    https://github.com/o/r/actions/runs/14"}, "lacks"},
		{"no answer", map[string]int{"list": -1}, []string{"could not be asked about everything"}, "actions/runs"},
		{"list refused", map[string]int{"list": 500}, []string{"could not be asked about everything"}, "actions/runs"},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := fresh(t)
			set := config.Defaults()
			set.AddRepo("o/r")
			set.Mac = config.DefaultMac() // two kinds of jobs, each with runners of its own
			runners := map[string]string{"12": set.ScaleSetName() + "-abc", "13": "GitHub Actions 2",
				"14": set.PoolName(config.PoolMacOS) + "-abc", "15": set.ScaleSetName() + "-2-abc"} // the last is another machine's
			var asked []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				parts := strings.Split(r.URL.Path, "/")
				switch id := parts[len(parts)-2]; {
				case r.Method == http.MethodPost && parts[len(parts)-1] == "cancel":
					asked = append(asked, id)
					if c.name == "rate limit" {
						w.Header().Set("Retry-After", "60")
					}
					w.WriteHeader(cmp.Or(c.codes[id], http.StatusAccepted))
					fmt.Fprint(w, `{}`)
				case r.Method != http.MethodGet:
					t.Error(r.Method, r.URL.Path)
				case c.codes["list"] < 0:
					<-r.Context().Done()
				case c.codes["list"] != 0:
					w.WriteHeader(c.codes["list"])
				case r.URL.Query().Get("status") == "in_progress":
					fmt.Fprint(w, `{"workflow_runs":[{"id":12},{"id":13},{"id":14},{"id":15}]}`)
				case parts[len(parts)-1] == "jobs":
					fmt.Fprintf(w, `{"jobs":[{"id":1,"run_id":%s,"status":"in_progress","runner_name":%q}]}`, id, runners[id])
				default:
					fmt.Fprint(w, `{}`)
				}
			}))
			defer srv.Close()
			githubapi.DefaultBase = srv.URL
			store, err := dispatch.OpenStore(m.paths.StateFile())
			if err := errors.Join(err, store.AddTarget("o/r"), store.AddTarget("o/r@macos"), config.Save(m.paths, set),
				credential.Save(m.paths, credential.Credential{Token: secret.New(good)})); err != nil {
				t.Fatal(err)
			}
			if c.codes["list"] < 0 {
				before := askTime
				askTime = 50 * time.Millisecond
				defer func() { askTime = before }()
			}
			var out bytes.Buffer
			(&ui{out: &out}).cancelInterrupted(context.Background(), m.paths)
			for _, part := range c.want {
				m.want(out.String(), part)
			}
			if strings.Contains(out.String(), c.not) {
				t.Error(out.String())
			}
			if want := "[12 14]"; c.codes["list"] == 0 && fmt.Sprint(asked) != want {
				t.Errorf("cancelled %v, not %s", asked, want)
			}
		})
	}
}

// newVersion is an update of the program that is published for this machine.
func (m machine) newVersion(srv *fake.Server, root string) (*update.Updater, update.State) {
	m.Helper()
	exe := filepath.Join(m.TempDir(), app.Name)
	files := map[string][]byte{app.Name: []byte("v2"), app.Name + "-root": []byte("root v2")}
	for _, f := range []string{exe, exe + "-root"} {
		if err := os.WriteFile(f, []byte("v1"), 0o755); err != nil {
			m.Fatal(err)
		}
	}
	srv.Publish(release.Index{Program: srv.Program("v2", time.Unix(2000, 0), files)})
	x := &update.Updater{Paths: m.paths, Exe: exe, Source: func() (release.Source, error) { return srv.Source(), nil },
		Ask: func(context.Context, string) (update.About, error) {
			return update.About{Version: "v2", Contract: image.OldestContract, Newest: image.Contract, Root: root}, nil
		}}
	_, err := x.Look(context.Background(), true)
	if err := errors.Join(err, x.GetProgram(context.Background())); err != nil {
		m.Fatal(err)
	}
	st, err := update.Read(m.paths)
	if err != nil || st.Program == nil || !st.Program.Ready {
		m.Fatalf("%+v %v", st, err)
	}
	return x, st
}

// serve pretends that the service runs, with jobs.
func (m machine) serve(jobs int) {
	m.Helper()
	st := service.Status{Version: "v1", Updated: time.Now(), Runners: make([]dispatch.RunnerStatus, jobs)}
	if err := config.WriteJSON(filepath.Join(m.paths.StateDir, "status.json"), st); err != nil {
		m.Fatal(err)
	}
	f, err := os.OpenFile(m.paths.LockFile(), os.O_CREATE|os.O_RDWR, 0o600)
	if err == nil {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	}
	if err != nil {
		m.Fatal(err)
	}
	m.Cleanup(func() { f.Close() })
}

// Right after `update`, the old service still stops and the new one checks the network.
// Whoever runs `test` then must not meet either.
func TestUpdateWaitsForTheRestart(t *testing.T) {
	m := fresh(t)
	m.serve(0)
	began := time.Now()
	write := func(st service.Status) {
		if err := config.WriteJSON(filepath.Join(m.paths.StateDir, "status.json"), st); err != nil {
			t.Error(err)
		}
	}
	wait := func() string {
		var out bytes.Buffer
		(&ui{out: &out}).awaitRestart(t.Context(), m.paths, began)
		return out.String()
	}
	gap, limit := restartGap, restartTime
	t.Cleanup(func() { restartGap, restartTime = gap, limit })

	restartTime = 500 * time.Millisecond
	for what, st := range map[string]service.Status{
		"the old one": {Version: "v1", Updated: time.Now().Add(time.Minute), Started: began.Add(-time.Hour)},
		"half ready":  {Version: "v2", Started: began.Add(time.Second), Starting: true, JobsOff: "just started"},
	} {
		write(st)
		if out := wait(); !strings.Contains(out, "not ready yet") || strings.Contains(out, "runs version") {
			t.Errorf("%s: %s", what, out)
		}
	}
	restartTime = time.Minute
	go func() {
		time.Sleep(300 * time.Millisecond)
		write(service.Status{Version: "v2", Started: began.Add(time.Second)})
	}()
	m.want(wait(), "runs version v2")
	write(service.Status{Version: "v2", Started: began.Add(time.Second), JobsOff: "the block is broken"})
	m.want(wait(), "runs version v2, but the block is broken")

	m = fresh(t) // here nothing runs, so nothing will restart
	restartGap = 300 * time.Millisecond
	m.want(wait(), "not ready yet")
}

// No job ran when `update` looked first, and one runs once sudo is agreed to.
func TestJobThatStartsDuringTheQuestionStopsTheUpdate(t *testing.T) {
	m, srv := published(t)
	x, st := m.newVersion(srv, "it needs version 2 of the root helper")
	m.serve(1)
	var out bytes.Buffer
	err := (&ui{out: &out}).updateRoot(m.paths, x, st, config.Defaults(), 0, true)
	if err == nil || !strings.Contains(err.Error(), "1 slot in use") {
		t.Errorf("%v\n%s", err, out.String())
	}
	if raw, _ := os.ReadFile(x.Exe); string(raw) != "v1" {
		t.Errorf("%q was installed beside a running job", raw)
	}
	if s, _ := update.Read(m.paths); s.Trial != nil || s.Program == nil {
		t.Errorf("%+v", s)
	}
}

// While systemd waits to start a crashed version again, nothing runs. `update`
// must not take that for a working version and delete the one before.
func TestUpdateDoesNotAcceptAVersionThatCrashes(t *testing.T) {
	m, srv := published(t)
	x, _ := m.newVersion(srv, "")
	if err := x.Switch(context.Background(), false, false); err != nil {
		t.Fatal(err)
	}
	if _, err := x.Begin(); err != nil { // its first start
		t.Fatal(err)
	}
	if out, err := m.run("", "update"); err == nil || !strings.Contains(out, "has not shown yet that it works") {
		t.Errorf("%v %s", err, out)
	}
	if s, _ := update.Read(m.paths); s.Trial == nil {
		t.Fatal("it counts as working")
	}
	if err := x.Back("it crashed", true); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(x.Exe); string(raw) != "v1" {
		t.Errorf("%q is installed", raw)
	}
}

// An image for a later contract, without a program that can use it: `update`
// would watch a service that never switches.
func TestUpdateDoesNotWaitForWhatCannotBeInstalled(t *testing.T) {
	m, srv := published(t)
	srv.Publish(release.Index{Image: srv.Image("2027.01.01", image.Contract+1, []byte("later"))})
	m.serve(0)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var out bytes.Buffer
	if err := (&ui{out: &out}).update(ctx, m.paths, false); err == nil || !strings.Contains(err.Error(), "do not fit together") {
		t.Errorf("%v\n%s", err, out.String())
	}
	text, _ := m.run("", "status")
	m.want(text, "2027.01.01 waits, because it needs a newer version")
}

func TestStatusDoesNotPromiseUpdatesThatAreOff(t *testing.T) {
	m, srv := published(t)
	m.newVersion(srv, "")
	out, _ := m.run("", "status")
	m.want(out, "v2 is installed when no job runs")
	if out, err := m.run("", "config", "updates", "off"); err != nil {
		t.Fatal(out)
	}
	out, _ = m.run("", "status")
	m.want(out, "v2 is available; `homerun update` installs it")
}

// Until releases are signed, nothing that is published is looked at, and every
// command says so.
func TestUnsignedReleasesAreNotUsed(t *testing.T) {
	m, srv := published(t)
	release.Open = "" // published puts it back
	srv.Publish(release.Index{Program: srv.Program("v2", time.Unix(2000, 0), map[string][]byte{app.Name: []byte("v2"), app.Name + "-root": []byte("v2")}),
		Image: srv.Image("2027.01.01", image.OldestContract, []byte("disk"))})
	out, _ := m.run("", "status")
	m.want(out, "off, whatever the setting says: releases are not signed yet")
	if strings.Contains(out, "automatic") {
		t.Error(out)
	}
	if out, err := m.run("", "update"); err == nil || !strings.Contains(out, "not signed yet") {
		t.Errorf("%v %s", err, out)
	}
	if out, err := m.run(fake.Token, "login", "--updates", "--token-stdin"); err == nil || !strings.Contains(out, "no credential for updates is needed") {
		t.Errorf("%v %s", err, out)
	}
	out, ok := m.getImage()
	if ok {
		t.Error("an image was installed")
	}
	m.want(out, "Build it once: run image/build.sh")
	m.buildImage("2026.12.01")
	if out, ok = m.getImage(); !ok {
		t.Error("an own build is refused:", out)
	}
	if len(srv.Requests) > 0 {
		t.Error("downloaded:", srv.Requests)
	}
	if s, _ := update.Read(m.paths); !s.Checked.IsZero() || s.Program != nil || s.Image != nil {
		t.Errorf("%+v", s)
	}
}

// Root's parts are replaced while the service runs, which then restarts.
func TestUpdateOfRootPartsWaitsForTheCache(t *testing.T) {
	m, srv := published(t)
	x, st := m.newVersion(srv, "it needs version 2 of the root helper")
	m.serve(0)
	if err := config.WriteJSON(filepath.Join(m.paths.StateDir, "status.json"), service.Status{Version: "v1", Saving: true}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err := (&ui{out: &out}).updateRoot(m.paths, x, st, config.Defaults(), 0, true)
	if err == nil || !strings.Contains(err.Error(), "still being saved") {
		t.Errorf("%v\n%s", err, out.String())
	}
	if raw, _ := os.ReadFile(x.Exe); string(raw) != "v1" {
		t.Errorf("%q was installed", raw)
	}
	text, _ := m.run("", "status")
	m.want(text, "being saved for the next job")
}

// The status names no job after a first check that failed, or if the file from
// before a restart was damaged. The VMs themselves count.
func TestAJobThatTheStatusDoesNotKnowIsNotInterrupted(t *testing.T) {
	old := runningJobs
	t.Cleanup(func() { runningJobs = old })
	for name, c := range map[string]struct {
		jobs []string
		err  error
		want string
	}{
		"a job":       {[]string{"m-1"}, nil, "1 slot in use"},
		"cannot tell": {nil, errors.New("unreadable"), "unreadable"},
	} {
		t.Run(name, func(t *testing.T) {
			m, srv := published(t)
			x, st := m.newVersion(srv, "it needs version 2 of the root helper")
			m.serve(0)
			runningJobs = func(config.Paths) ([]string, error) { return c.jobs, c.err }
			var out bytes.Buffer
			err := (&ui{out: &out}).updateRoot(m.paths, x, st, config.Defaults(), 0, true)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("update: %v\n%s", err, out.String())
			}
			if raw, _ := os.ReadFile(x.Exe); string(raw) != "v1" {
				t.Errorf("%q was installed", raw)
			}
			text, err := m.run("", "uninstall") // without --yes, so it never goes on
			if err == nil || !strings.Contains(text, c.want) {
				t.Errorf("uninstall: %v\n%s", err, text)
			}
			if text, _ = m.run("", "uninstall", "--force"); !strings.Contains(text, "--yes") {
				t.Errorf("--force does not help: %s", text)
			}
		})
	}
}

// A machine that had to end a job is healthy again, but says what happened.
func TestStatusSaysWhyJobsEnded(t *testing.T) {
	m := fresh(t)
	if err := config.Save(m.paths, config.Defaults()); err != nil {
		t.Fatal(err)
	}
	m.serve(0)
	st := service.Status{Version: "v1", Updated: time.Now(), Endings: []dispatch.Ending{
		{At: time.Date(2026, 12, 24, 14, 5, 0, 0, time.Local), Repo: "o/r", Job: "test", Run: 7, Reason: dispatch.Reason{Why: "the VM was killed because this machine ran out of memory"}},
		{At: time.Now(), Repo: "o/unsure", Job: "test", Reason: dispatch.Reason{Why: "the disk was full", Killed: time.Now()}},
		{At: time.Now(), Repo: "o/other", Reason: dispatch.Reason{Why: "it ran for more than 24 hours"}},
	}}
	if err := config.WriteJSON(filepath.Join(m.paths.StateDir, "status.json"), st); err != nil {
		t.Fatal(err)
	}
	text, err := m.run("", "status")
	if err != nil {
		t.Errorf("not healthy: %v", err)
	}
	m.want(text, `24 Dec 14:05  o/r, job "test"`)
	m.want(text, "https://github.com/o/r/actions/runs/7")
	m.want(text, "ran out of memory")
	m.want(text, "a job GitHub has not named")
	m.want(text, "probably: the disk was full")
	if strings.Count(text, "probably") != 1 {
		t.Error("a certain reason is shown as unsure")
	}
	if strings.Contains(text, "FAIL") {
		t.Error(text)
	}
	t.Log("\n" + text)
}

// The build takes a while, and the old service may restart meanwhile.
func TestTheWaitBeginsWhenTheProgramIsReplaced(t *testing.T) {
	exe, began := filepath.Join(t.TempDir(), "homerun"), time.Now().Add(-time.Minute)
	if err := os.WriteFile(exe, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	for at, want := range map[time.Time]time.Time{began.Add(30 * time.Second): began.Add(30 * time.Second), began.Add(-time.Hour): began} {
		if err := os.Chtimes(exe, at, at); err != nil {
			t.Fatal(err)
		}
		if got := replaced(exe, began); got.Sub(want).Abs() > time.Millisecond {
			t.Errorf("replaced at %v: waits from %v", at, got)
		}
	}
	if got := replaced(exe+"-gone", began); !got.Equal(began) {
		t.Errorf("without the file: %v", got)
	}
}

// Only a private repo of the same owner belongs in the token for jobs: with a public
// one in it, that token could change the project itself.
func TestTheTokenCoversTheProjectOnlyIfItIsPrivate(t *testing.T) {
	published(t)
	answer := http.StatusNotFound
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/o/project" || r.Header.Get("Authorization") != "" {
			t.Errorf("asked for %s with %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		w.WriteHeader(answer)
	}))
	defer hub.Close()
	githubapi.DefaultBase = hub.URL // published puts it back
	same, other := []config.Target{{Owner: "O", Repo: "app"}}, []config.Target{{Owner: "x", Repo: "app"}}
	if !updatesNeedToken(t.Context(), same) {
		t.Error("a private project of the same owner is left out")
	}
	if updatesNeedToken(t.Context(), other) || updatesNeedToken(t.Context(), nil) {
		t.Error("nobody else can pick that repo")
	}
	for _, answer = range []int{http.StatusOK, http.StatusForbidden, http.StatusInternalServerError} {
		if updatesNeedToken(t.Context(), same) {
			t.Errorf("answer %d: asks for a repo that may be public", answer)
		}
	}
	hub.Close()
	if updatesNeedToken(t.Context(), same) {
		t.Error("without an answer, it asks for a repo that may be public")
	}
}

// A machine that nobody touches stays quiet as long as its jobs are safe.
func TestStatusIsCalmWhileTheRunnerIsCurrent(t *testing.T) {
	m, srv := published(t)
	m.buildImage("2024.01.01") // years old
	m.getImage()
	m.serve(0)
	if err := config.WriteJSON(filepath.Join(m.paths.StateDir, "status.json"), service.Status{Version: "v1", Updated: time.Now()}); err != nil {
		t.Fatal(err)
	}
	store := ghrunner.Open(ghrunner.Dir(m.paths))
	if lacksRunner(m.paths) {
		t.Error("an image that was built here has its runner inside")
	}
	note := func(f func(*ghrunner.State)) {
		t.Helper()
		if err := store.Change(f); err != nil {
			t.Fatal(err)
		}
	}
	note(func(s *ghrunner.State) {
		s.Good, s.Checked = &ghrunner.Runner{Version: "2.400.0"}, time.Now()
		s.Tried = s.Checked
	})
	// The maintainer has gone: the list expired, or there is none.
	srv.Publish(release.Index{Expires: time.Now().Add(-time.Hour).Unix()})
	x := &update.Updater{Paths: m.paths, Source: func() (release.Source, error) { return srv.Source(), nil }}
	if _, err := x.Look(t.Context(), false); !errors.Is(err, release.ErrExpired) {
		t.Fatal(err)
	}
	calm := func(why string) string {
		t.Helper()
		out, err := m.run("", "status")
		if err != nil {
			t.Errorf("%s: not healthy: %v", why, err)
		}
		for _, line := range strings.Split(out, "\n") {
			if strings.Contains(line, "FAIL") || strings.Contains(line, "note ") && !strings.Contains(line, "Root parts") {
				t.Errorf("%s: %s", why, line)
			}
		}
		return out
	}
	out := calm("no releases")
	m.want(out, "GitHub's runner 2.400.0, kept current by itself")
	m.want(out, "jobs do not need it")
	note(func(s *ghrunner.State) { s.Tried, s.Problem = time.Now(), "offline" })
	m.want(calm("offline for a moment"), "It is tried again by itself")

	// These would stop jobs one day.
	for part, f := range map[string]func(){
		"was not asked since": func() { note(func(s *ghrunner.State) { s.Checked = time.Now().Add(-30 * 24 * time.Hour) }) },
		"could not replace 2.400.0": func() {
			note(func(s *ghrunner.State) {
				s.Behind, s.Waits, s.Newest = time.Now().Add(-20*24*time.Hour), "not enough free memory", &ghrunner.Release{Version: "2.401.0"}
			})
		},
		"Build one more image": func() { note(func(s *ghrunner.State) { s.Unable = "2024.01.01" }) },
	} {
		note(func(s *ghrunner.State) { s.Checked, s.Unable, s.Behind = time.Now(), "", time.Time{} })
		f()
		out, _ := m.run("", "status")
		m.want(out, part)
	}
	note(func(s *ghrunner.State) { s.Checked, s.Unable, s.Behind = time.Now(), "", time.Now() })
	m.want(calm("a newer one came yesterday"), "is newer and not ready yet")
	next := &ghrunner.Runner{Version: "2.401.0"}
	for part, f := range map[string]func(*ghrunner.State){
		"gets one job at a time":                      func(s *ghrunner.State) { s.Next = next },
		"no job passed with it. It is tried again on": func(s *ghrunner.State) { n := *next; n.Rests = time.Now().Add(time.Hour); s.Next = &n },
		"2.401.0 is newer and not ready yet: jobs run": func(s *ghrunner.State) {
			s.Waits, s.Newest = "jobs run all the time", &ghrunner.Release{Version: "2.401.0"}
		},
	} {
		note(func(s *ghrunner.State) { s.Next, s.Waits, s.Newest, s.Behind = nil, "", nil, time.Now(); f(s) })
		out := calm(part)
		m.want(out, part)
		if strings.Contains(out, "kept current by itself") {
			t.Errorf("%s: it is not: %s", part, out)
		}
	}
	note(func(s *ghrunner.State) { s.Next, s.Refused = next, "2.400.0" })
	out, _ = m.run("", "status")
	m.want(out, "refuses its runner 2.400.0 as too old, so jobs wait. Version 2.401.0 is here")
	note(func(s *ghrunner.State) { s.Next, s.Refused, s.Behind = nil, "", time.Time{} })
	out, err := m.run("", "config", "runner_updates", "off")
	if err != nil {
		t.Fatal(err)
	}
	m.want(out, "takes no jobs until you turn this on again")
	out, _ = m.run("", "status")
	m.want(out, "because runner_updates is off")
	if _, err := m.run("", "config", "runner_updates", "auto"); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(m.paths.SettingsFile()); strings.Contains(string(raw), "runner_updates") {
		t.Error("the file has a setting that earlier versions refuse, though nobody needs it")
	}
	if _, err := m.run("", "config", "updates", "off"); err != nil {
		t.Fatal(err)
	}
	if s, err := config.Load(m.paths); err != nil || !s.KeepsRunner() {
		t.Error("without updates of the program, the runner is not kept current either", err)
	}
	m.want(calm("updates off"), "kept current by itself")
}
