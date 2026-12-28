package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/backend"
	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/credential"
	"github.com/RamonEspinosa/homerun/internal/ghrunner"
	"github.com/RamonEspinosa/homerun/internal/githubapi"
	"github.com/RamonEspinosa/homerun/internal/image"
	"github.com/RamonEspinosa/homerun/internal/release"
	"github.com/RamonEspinosa/homerun/internal/service"
	"github.com/RamonEspinosa/homerun/internal/system"
	"github.com/RamonEspinosa/homerun/internal/update"
)

// updateLogin is where a credential only for updates is kept, if there is one.
// Without it, the machine's own credential is used.
func updateLogin(p config.Paths) config.Paths {
	return config.Paths{ConfigDir: filepath.Join(p.ConfigDir, "updates"), StateDir: p.StateDir}
}

func releases(p config.Paths) (release.Source, error) {
	c, err := credential.Load(updateLogin(p))
	if errors.Is(err, credential.ErrNone) {
		c, err = credential.Load(p)
	}
	if err != nil && !errors.Is(err, credential.ErrNone) {
		return release.Source{}, err
	}
	// The updates of a public repo must not end with the credential, or be missing
	// where there is none: what makes them right is the signature.
	api := githubapi.New(c)
	api.Public = true
	return releasesWith(api)
}

func releasesWith(api *githubapi.Client) (release.Source, error) {
	repo, err := config.ParseTarget(app.Project())
	return release.Source{API: api, Repo: repo}, err
}

func updater(p config.Paths) (*update.Updater, error) {
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	return &update.Updater{Paths: p, Exe: exe, Source: func() (release.Source, error) { return releases(p) }}, err
}

// Replaced in tests.
var runningJobs = backend.Running

// jobsNow counts the slots in use. The service's status alone would not do: it
// names no job while the network block fails its first check, or if the file was
// damaged, and jobs from before go on all the same.
func jobsNow(p config.Paths, st service.Status, running bool) (int, error) {
	alive, err := runningJobs(p)
	if err != nil {
		return 0, fmt.Errorf("cannot tell whether a job is running: %w", err)
	}
	if !running {
		return len(alive), nil
	}
	return max(len(alive), len(st.Runners)), nil
}

// aboutCmd is how an installed version examines a newer one before it switches.
func aboutCmd(p config.Paths, u *ui) *cobra.Command {
	return &cobra.Command{
		Use: "about", Short: "Describe this version for an update", Hidden: true, Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			// Everything that the service does before it can take itself back.
			if _, err := config.LoadOrDefault(p); err != nil {
				return err
			}
			if _, err := updater(p); err != nil {
				return err
			}
			backend.New(backend.Options{Paths: p, Log: slog.New(slog.DiscardHandler)}).Close()
			raw, err := json.Marshal(update.About{Version: app.Version, Contract: image.OldestContract, Newest: image.Contract, Root: system.NeedsRoot()})
			if err == nil {
				u.say("%s", raw)
			}
			return err
		},
	}
}

func updateCmd(p config.Paths, u *ui) *cobra.Command {
	var source, yes bool
	cmd := &cobra.Command{
		Use:   "update",
		Short: "Update " + app.Name + " now; running jobs continue",
		Long: `Install the newest published version of ` + app.Name + ` and of the VM image, if
its maintainer has signed them. This also happens by itself, unless the setting
"updates" is off. GitHub's runner is kept current apart from this; see the setting
"runner_updates".

Running jobs are never interrupted: new ones wait at GitHub until the running ones
are done and the new version has shown that it works. If it does not, the version
before is put back. A version that changes the parts installed for root is only
installed by this command, which then asks for sudo.

If no VM image is published for this kind of machine, build one with image/build.sh.
For a Mac nothing is published: use --source, and setup --refresh-images.

With --source, this gets the newest source and builds it here. No signature protects
that.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := notRoot(); err != nil {
				return err
			}
			// Once releases are on, only a person may choose what no signature protects.
			if source || release.Open == "" && !update.Tracks() {
				return u.updateFromSource(cmd.Context(), p)
			}
			return u.update(cmd.Context(), p, yes)
		},
	}
	cmd.Flags().BoolVar(&source, "source", false, "get the newest source instead and build it here")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask before a change that needs sudo")
	return cmd
}

func (u *ui) update(ctx context.Context, p config.Paths, yes bool) error {
	x, err := updater(p)
	if err != nil {
		return err
	}
	st, err := update.Read(p)
	if err != nil {
		return err
	}
	set, err := load(p)
	if err != nil {
		return err
	}
	status, running, err := service.ReadStatus(p)
	if err != nil {
		return err
	}
	if st.Trial != nil {
		if running {
			return fmt.Errorf("%s is being tried right now; see `%s status`", st.Trial.What(), app.Name)
		}
		if !st.Trial.Untried() {
			// Such as one that crashes, while systemd waits to start it again. The
			// version before must stay until the service has decided.
			return fmt.Errorf("%s has not shown yet that it works, and the service, which decides that, is not running right now. Wait a minute and look at `%s status`; if the service stays off, `%s setup` repairs it", st.Trial.What(), app.Name, app.Name)
		}
		if err := x.Confirm(); err != nil { // nothing runs that could judge it
			return err
		}
	}
	st, err = x.Look(ctx, true)
	switch {
	case release.Open != "" && (errors.Is(err, release.ErrNone) || errors.Is(err, release.ErrNoAccess) || errors.Is(err, release.ErrClosed)):
		return fmt.Errorf("%w. `%s update --source` builds the newest source instead, which no signature protects", err, app.Name)
	case errors.Is(err, release.ErrClosed):
		if app.SourceDir != "" && app.Built == "main" {
			u.warn("Releases", "%v", err)
			return u.updateFromSource(ctx, p)
		}
		return err
	case err != nil:
		return err
	case st.Program == nil && st.Image == nil && !update.Tracks():
		u.warn("Program", "%s was built from source that is not published, so no release replaces it. `%s update --source` builds the newest source, which no signature protects", app.Version, app.Name)
		return nil
	case st.Program == nil && st.Image == nil:
		u.ok("Up to date", "%s", versions(p))
		return nil
	}
	if st.Program != nil {
		u.say("Downloading %s %s", app.Name, st.Program.Version)
		if err := x.GetProgram(ctx); err != nil {
			return err
		}
		if st, err = update.Read(p); err != nil {
			return err
		}
	}
	jobs, err := jobsNow(p, status, running)
	if err != nil {
		return err
	}
	if st.Image != nil && !st.Image.Ready && st.Usable() {
		if update.Room(p, jobs) {
			if err := u.download(ctx, x, st.Image.Version); err != nil {
				return err
			}
			if st, err = update.Read(p); err != nil {
				return err
			}
		} else {
			u.warn("VM image", "%s is downloaded when no job runs, because running jobs may need the disk space", st.Image.Version)
		}
	}
	root := st.Program != nil && st.Program.Ready && st.Program.Root != ""
	if root {
		return u.updateRoot(p, x, st, set, jobs, yes)
	}
	if program, img := x.Ready(st, false); !program && !img && !x.WantsRunner(st) && !(st.Image != nil && !st.Image.Ready && st.Usable()) {
		return fmt.Errorf("the published versions do not fit together on this machine, so nothing was installed. What runs now is %s", versions(p))
	}
	if running {
		if err := x.Request(); err != nil {
			return err
		}
		u.say("The service switches as soon as no job runs, and then checks the new version.")
		return u.follow(ctx, p)
	}
	if program, img := x.Ready(st, false); !program && !img && x.WantsRunner(st) {
		u.warn("VM image", "%s is here, but GitHub's runner for it is not. The service gets that, and is not running: `%s setup` repairs it", st.Image.Version, app.Name)
		return errSilent
	}
	if left, err := service.Stopped(p, func() error { return x.Switch(ctx, true, false) }); err != nil {
		return err
	} else if left {
		return errors.New("the service was started meanwhile; run this again")
	}
	u.ok("Installed", "the newest version. It is tried when the service starts")
	return nil
}

// updateRoot installs a version that also changes what root has installed. Only
// a person can do that.
func (u *ui) updateRoot(p config.Paths, x *update.Updater, st update.State, set config.Settings, jobs int, yes bool) error {
	u.say("")
	u.say("%s %s also changes the parts that run as root: %s.", app.Name, st.Program.Version, st.Program.Root)
	u.say("It was built from commit %s of %s.", short(st.Program.Commit), app.Project())
	u.say("sudo then runs this new version, so go on only if you expect it. `%s setup --dry-run`", app.Name)
	u.say("shows every change once it is installed.")
	u.say("")
	saved := func(s service.Status) error {
		if !s.Saving {
			return nil
		}
		return errors.New("the cache of the last job is still being saved, and a restart would drop it. Run this again in a minute")
	}
	busy := func(jobs int) error {
		if jobs == 0 {
			return nil
		}
		return fmt.Errorf("%s in use. Run this again when no job runs", plural(jobs, "slot"))
	}
	if err := busy(jobs); err != nil {
		return err
	}
	if !yes {
		if err := u.confirm("Install it now?", "sudo asks for your password.", "--yes"); err != nil {
			return err
		}
	}
	// A job may have come while the question waited. After the switch none starts
	// until setup is done, because the installed root parts do not fit any more.
	status, running, err := service.ReadStatus(p)
	if err != nil {
		return err
	}
	if jobs, err = jobsNow(p, status, running); err != nil {
		return err
	}
	if err := busy(jobs); err != nil {
		return err
	}
	if running {
		if err := saved(status); err != nil {
			return err
		}
	}
	if err := x.Switch(context.Background(), false, true); err != nil {
		return err
	}
	if err := passthrough(x.Exe, "setup"); err != nil {
		if st, e := update.Read(p); e != nil || st.Trial == nil {
			return errors.Join(err, e)
		}
		if e := x.Back("its setup did not finish", false); e != nil {
			return errors.Join(err, e)
		}
		return errors.New("the version before was put back. If jobs stay off, run `" + app.Name + " setup`")
	}
	return nil
}

func short(commit string) string { return commit[:min(12, len(commit))] }

// follow shows what the service does with the update.
func (u *ui) follow(ctx context.Context, p config.Paths) error {
	x := &update.Updater{Paths: p}
	began, told := time.Now(), ""
	tell := func(s string) {
		if s != told {
			u.say("%s", s)
			told = s
		}
	}
	for {
		st, err := update.Read(p)
		if err != nil {
			return err
		}
		status, running, _ := service.ReadStatus(p)
		switch {
		case st.Trial != nil:
			tell("Trying " + st.Trial.What())
		case !st.Now && st.At.After(began.Add(-time.Minute)) && strings.HasPrefix(st.Last, "updated"):
			u.ok("Update", "%s", st.Last)
			return nil
		case !st.Now:
			why := st.Problem
			if why == "" {
				why = st.Last
			}
			u.fail("Update", "%s", why)
			if strings.Contains(st.Last, "taken back") {
				u.awaitService(ctx, p, st.At)
			}
			return errSilent
		case st.Problem != "":
			u.fail("Update", "%s", st.Problem)
			return errSilent
		case x.WantsRunner(st):
			tell("Waiting for GitHub's runner, which the new VM image needs. Jobs go on meanwhile")
		case running && len(status.Runners) == 0 && status.Saving:
			tell("Waiting until the cache of the last job is saved")
		case running && len(status.Runners) > 0:
			tell(fmt.Sprintf("Waiting for %s. You can stop watching with Ctrl+C; the update goes on", plural(len(status.Runners), "running job")))
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Second):
		}
		if !u.interactive && time.Since(began) > 30*time.Minute {
			u.warn("Update", "still waiting; `%s status` shows how it went", app.Name)
			return nil
		}
	}
}

// awaitService waits until the version before runs again: systemd takes some
// seconds, in which `status` would advise to repair the installation.
func (u *ui) awaitService(ctx context.Context, p config.Paths, since time.Time) {
	for began := time.Now(); time.Since(began) < 30*time.Second; {
		if status, running, err := service.ReadStatus(p); err == nil && running && status.Updated.After(since) {
			u.ok("Service", "runs again, version %s", status.Version)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(200 * time.Millisecond):
		}
	}
	u.warn("Service", "it has not started again yet; look at `%s status`", app.Name)
}

func (u *ui) download(ctx context.Context, x *update.Updater, version string) error {
	shown := -1
	err := x.GetImage(ctx, func(done, total int64) {
		percent := int(done * 100 / max(total, 1))
		if shown < 0 {
			u.say("Downloading VM image %s, %d MB", version, total>>20)
		}
		if u.interactive && percent != shown {
			fmt.Fprintf(u.out, "\r  %d%%", percent)
		}
		shown = percent
	})
	if u.interactive && shown >= 0 {
		u.say("")
	}
	return err
}

// How long a restart may take before `update` stops waiting for it, and how long of
// that nothing may run at all. Variables for tests.
var restartTime, restartGap = 2 * time.Minute, 30 * time.Second

// awaitRestart waits until a service that started after that time has checked the
// network block. Before, `test` and jobs would meet a half-started one.
func (u *ui) awaitRestart(ctx context.Context, p config.Paths, after time.Time) {
	u.say("Waiting until the service runs the new version. Ctrl+C stops only the waiting")
	began, seen := time.Now(), time.Now()
	for time.Since(began) < restartTime && time.Since(seen) < restartGap {
		st, running, err := service.ReadStatus(p)
		if running {
			seen = time.Now()
		}
		if err == nil && running && st.Started.After(after) && !st.Starting {
			if st.JobsOff != "" {
				u.warn("Service", "runs version %s, but %s", st.Version, st.JobsOff)
			} else {
				u.ok("Service", "runs version %s", st.Version)
			}
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(200 * time.Millisecond):
		}
	}
	u.warn("Service", "the new version is not ready yet; look at `%s status`", app.Name)
}

func (u *ui) updateFromSource(ctx context.Context, p config.Paths) error {
	install := filepath.Join(app.SourceDir, "install")
	if _, err := os.Stat(install); app.SourceDir == "" || err != nil {
		return fmt.Errorf("the source folder this program was built from is gone; clone the repo again and run ./install")
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	u.say("Getting the newest version into %s", app.SourceDir)
	if err := passthrough("git", "-C", app.SourceDir, "pull", "--ff-only"); err != nil {
		return fmt.Errorf("could not get the newest version; nothing was changed: %w", err)
	}
	// Replacing the file is enough: a running service notices, exits and
	// is started again with the new version.
	if err := os.Setenv(app.Env("BIN_DIR"), filepath.Dir(exe)); err != nil {
		return err
	}
	if err := os.Setenv("INSTALL_QUIET", "1"); err != nil {
		return err
	}
	began := time.Now()
	if err := passthrough(install, "--source"); err != nil {
		return fmt.Errorf("the new version could not be built, so the old one stays: %w", err)
	}
	if _, running, _ := service.ReadStatus(p); running {
		u.awaitRestart(ctx, p, replaced(exe, began))
	}
	return nil
}

// replaced is when the program file became the new version, and not before since. A
// service that happened to restart while the new one was built still runs the old one.
func replaced(exe string, since time.Time) time.Time {
	if info, err := os.Stat(exe); err == nil && info.ModTime().After(since) {
		return info.ModTime()
	}
	return since
}

// versions names what is installed.
func versions(p config.Paths) string {
	s := app.Name + " " + app.Version
	if m, err := image.Peek(image.Dir(p)); err == nil {
		version, _ := ghrunner.Open(ghrunner.Dir(p)).Read().Best(m.RunnerVersion)
		s += fmt.Sprintf(", VM image %s, GitHub's runner %s", m.ImageVersion, cmp.Or(version, "not here yet"))
	}
	return s
}

// GitHub stops giving jobs to a runner 63 days after a newer one came out. If nothing
// replaces the one in an image, the image should be replaced before it is this old.
const oldImage = 45 * 24 * time.Hour

// quietRunner is how long GitHub may not have been asked for a newer runner, or that may
// not have come into use, before it is worth a note: long before a runner is refused.
const quietRunner = 14 * 24 * time.Hour

// printRunner says whether GitHub's runner is kept current, and warns only if that
// will stop jobs one day.
func (u *ui) printRunner(p config.Paths, set config.Settings) {
	m, err := image.Peek(image.Dir(p))
	if err != nil {
		return // status says so elsewhere
	}
	age := time.Duration(0)
	if made := m.Made(); !made.IsZero() {
		age = time.Since(made)
	}
	if set.Mac != nil {
		if age > oldImage {
			u.warn("Runner", "the VM image is %d days old. GitHub stops giving jobs to its runner when that is too old", int(age.Hours()/24))
		}
		return
	}
	st := ghrunner.Open(ghrunner.Dir(p)).Read()
	version, _ := st.Best(m.RunnerVersion)
	const soon = "GitHub stops giving jobs to a runner about two months after a newer one came out"
	switch {
	case version == "" && m.Runner != nil:
		why := cmp.Or(st.Problem, "the service gets it from GitHub")
		u.warn("Runner", "GitHub's runner is not here yet, so no job starts: %s. The service tries again by itself", why)
	case !set.KeepsRunner():
		u.warn("Runner", "GitHub's runner stays at %s, because runner_updates is off. %s", version, soon)
	case st.Unable == m.ImageVersion:
		if age > oldImage {
			u.warn("Runner", "this VM image is from before runners could be replaced, and %d days old. %s. Build one more image: image/build.sh in the folder you cloned, then `%s setup`. After that, the runner stays current by itself",
				int(age.Hours()/24), soon, app.Name)
		}
	case time.Since(later(st.Checked, m.Made())) > quietRunner:
		why := st.Problem
		if why == "" {
			why = "the service has not done so yet, or cannot write that down"
		}
		u.warn("Runner", "whether GitHub has a newer runner than %s was not asked since %s: %s. %s", version, later(st.Checked, m.Made()).Local().Format("2 January 2006"), why, soon)
	case !st.Behind.IsZero() && time.Since(st.Behind) > quietRunner:
		newest := ""
		if st.Newest != nil {
			newest = " " + st.Newest.Version
		}
		why := st.Waits
		if st.Problem != "" {
			why = strings.TrimPrefix(why+"; "+st.Problem, "; ")
		}
		u.warn("Runner", "GitHub's newer runner%s could not replace %s since %s: %s. %s", newest, version, st.Behind.Local().Format("2 January 2006"), why, soon)
	case st.Refused != "" && !ghrunner.Newer(version, st.Refused):
		next := "It fetches a newer one as soon as GitHub has it"
		if st.Next != nil {
			next = fmt.Sprintf("Version %s is here and gets jobs in turns with it, until one passes", st.Next.Version)
		}
		u.warn("Runner", "GitHub refuses its runner %s as too old, so jobs wait. %s", version, next)
	default:
		text := fmt.Sprintf("GitHub's runner %s, kept current by itself", version)
		if n := st.Next; n != nil && n.New(time.Now(), ghrunner.Rest) {
			text = fmt.Sprintf("GitHub's runner %s. Version %s is new and gets one job at a time, until one passes with it", version, n.Version)
		} else if n != nil {
			text = fmt.Sprintf("GitHub's runner %s. Version %s is newer, but no job passed with it. It is tried again on %s, or sooner if %s brings nothing either",
				version, n.Version, n.Rests.Local().Format("2 January"), version)
		} else if !st.Behind.IsZero() && st.Newest != nil {
			text = fmt.Sprintf("GitHub's runner %s. Version %s is newer and not ready yet: %s", version, st.Newest.Version, cmp.Or(st.Waits, "it is being made"))
		}
		if !st.Checked.IsZero() {
			text += ", last checked " + st.Checked.Local().Format("2 January 15:04")
		}
		if st.Problem != "" {
			text += "\n" + indent(st.Problem+". It is tried again by itself")
		}
		u.ok("Runner", "%s", text)
	}
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func (u *ui) printUpdates(p config.Paths, set config.Settings) {
	st, err := update.Read(p)
	if err != nil {
		u.warn("Updates", "%v", err)
		return
	}
	images := "image/build.sh for a new VM image"
	if runtime.GOOS == "darwin" {
		images = fmt.Sprintf("`%s setup --refresh-images` for new VM images", app.Name)
	}
	text := "automatic"
	switch {
	case release.Closed() != nil:
		text = fmt.Sprintf("off, whatever the setting says: %v.\n%s", release.Closed(),
			indent(fmt.Sprintf("Run `%s update` now and then, which builds the newest source, and %s", app.Name, images)))
	case set.Updates == config.UpdatesOff:
		text = fmt.Sprintf("off; `%s update` gets a newer version", app.Name)
	case !update.Tracks():
		text = "automatic for the VM image only: this program was built from source that is not published"
	}
	if !st.Checked.IsZero() {
		text += ", last checked " + st.Checked.Local().Format("2 January 15:04")
	}
	u.ok("Updates", "%s\n%s", text, indent(versions(p)))
	if st.Trial != nil {
		u.warn("Updates", "trying %s; jobs start when it has passed its check", st.Trial.What())
	}
	soon := "is installed when no job runs"
	if set.Updates == config.UpdatesOff && !st.Now {
		soon = fmt.Sprintf("is available; `%s update` installs it", app.Name)
	}
	if n := st.Program; n != nil {
		switch {
		case n.Root != "":
			u.warn("Updates", "%s %s waits for you, because it changes the parts that run as root: %s.\n%s", app.Name, n.Version, n.Root,
				indent(fmt.Sprintf("That never happens by itself. Run `%s update`, which asks for sudo.", app.Name)))
		case n.Ready:
			u.ok("Updates", "%s %s %s", app.Name, n.Version, soon)
		}
	}
	if n := st.Image; n != nil {
		m, _, _ := n.Mine()
		if st.Waits(m) {
			soon = "waits, because it needs a newer version of " + app.Name
		} else if x := (&update.Updater{Paths: p}); x.WantsRunner(st) && (set.Updates != config.UpdatesOff || st.Now) {
			soon = "waits for GitHub's runner, which the service gets for it. Jobs go on with the present one"
		}
		u.ok("Updates", "VM image %s %s", n.Version, soon)
	}
	if st.Problem != "" && st.Harmless {
		u.ok("Updates", "nothing newer to install, and jobs do not need it: %s", st.Problem)
	} else if st.Problem != "" {
		u.warn("Updates", "%s", st.Problem)
	}
	if strings.Contains(st.Last, "taken back") || strings.Contains(st.Last, "was not installed") {
		u.warn("Updates", "%s, %s. It is not tried again by itself; `%s update` does", st.At.Local().Format("2 January 15:04"), st.Last, app.Name)
	}
	u.printRunner(p, set)
	if text := rootParts(p); text != "" {
		u.warn("Root parts", "%s", text)
	}
}

var unfixed = system.Unfixed // tests replace it

// rootParts says why setup should bring the parts installed for root up to date, or "".
func rootParts(p config.Paths) string {
	if why := unfixed(); why != "" {
		return fmt.Sprintf("%s. Run `%s setup`, which brings them up to date and asks for sudo", why, app.Name)
	}
	if in, err := installation(p); err == nil && runtime.GOOS == "linux" && in.Installed() && system.NeedsRoot() == "" && in.Pending() {
		return fmt.Sprintf("they are from another version than this program. That works, but `%s setup` brings them up to date and asks for sudo", app.Name)
	}
	return ""
}

// getImage installs the image: a named one, else one that was built here, unless
// something newer is installed already, else the published one.
func (u *ui) getImage(ctx context.Context, p config.Paths, named string) (bool, error) {
	if named != "" || runtime.GOOS != "linux" {
		return u.installImage(p, named)
	}
	from, err := image.BuildDir()
	if err != nil {
		return false, err
	}
	built, noBuild := image.Peek(from)
	have, noImage := image.Open(image.Dir(p))
	if noBuild == nil && (noImage != nil || !image.Newer(have.ImageVersion, built.ImageVersion)) {
		return u.installImage(p, "")
	}
	if release.Closed() != nil {
		if noBuild == nil { // it is older than what is installed
			u.ok("VM image", "version %s is installed", have.ImageVersion)
			return true, nil
		}
		return u.installImage(p, "")
	}
	x, err := updater(p)
	if err != nil {
		return false, err
	}
	if noImage != nil {
		// What is there cannot be used, so its version means nothing.
		if err := update.Files(p, func() error { return image.Uninstall(image.Dir(p)) }); err != nil {
			return false, err
		}
	}
	st, err := x.Look(ctx, noImage != nil)
	if err == nil && st.Image != nil && st.Usable() {
		if err = u.download(ctx, x, st.Image.Version); err == nil {
			if st, err = update.Read(p); err != nil {
				return false, err
			}
			if noImage == nil && x.WantsRunner(st) {
				// What works stays until the service has all that the new one needs.
				if err := x.Request(); err != nil {
					return false, err
				}
				u.ok("VM image", "version %s is installed. %s is here, and replaces it once the service has GitHub's runner for it", have.ImageVersion, st.Image.Version)
				return true, nil
			}
			var img image.Image
			if img, err = x.TakeImage(); err == nil {
				u.ok("VM image", "version %s downloaded and checked", img.ImageVersion)
				return true, nil
			}
		}
	}
	if noImage == nil {
		if err != nil {
			u.warn("VM image", "no newer one was looked for or installed: %v", err)
		}
		u.ok("VM image", "version %s is installed", have.ImageVersion)
		return true, nil
	}
	if err == nil {
		err = fmt.Errorf("no published image fits this machine and this version of %s", app.Name)
	}
	u.warn("VM image", "it could not be downloaded: %v", err)
	return u.installImage(p, "")
}

// checkReleases tells whether a new credential can also get updates.
func (u *ui) checkReleases(ctx context.Context, p config.Paths) {
	if release.Closed() != nil {
		return
	}
	if src, err := releases(p); err == nil {
		if _, err := src.Index(ctx); errors.Is(err, release.ErrNoAccess) {
			u.warn("Updates", "%v. Jobs run without that, but this machine cannot get the VM image or updates", err)
		}
	}
}

// loginUpdates stores a credential that is used for updates only.
func (u *ui) loginUpdates(cmd *cobra.Command, p config.Paths, f *credentialFlags) error {
	if err := release.Closed(); err != nil {
		return fmt.Errorf("no credential for updates is needed: %w", err)
	}
	at := updateLogin(p)
	var c chosen
	var err error
	if f.given() {
		c, err = f.read(at, cmd.InOrStdin())
	} else {
		c, err = u.askToken(at, githubapi.UpdateTokenLink(), "pick "+app.Project()+", and nothing else.")
	}
	if err != nil {
		return err
	}
	src, err := releasesWith(githubapi.New(c.Credential))
	if err != nil {
		return err
	}
	if _, err := src.Index(cmd.Context()); err != nil && !errors.Is(err, release.ErrNone) && !errors.Is(err, release.ErrUntrusted) {
		return fmt.Errorf("the credential was not saved: %w", err)
	}
	if err := c.save(); err != nil {
		return err
	}
	u.ok("Credential", "saved for updates (%s)", c.Kind())
	return nil
}

// cutRun is a workflow run with a job on this machine.
type cutRun struct {
	target config.Target
	id     int64
}

func (r cutRun) String() string {
	return runLink(r.target.String(), r.id)
}

// interrupted lists the runs whose jobs this machine is running, as GitHub sees
// it. unknown means that there may be more.
func interrupted(ctx context.Context, api *githubapi.Client, s config.Settings, targets []string) (runs []cutRun, unknown bool) {
	for _, name := range targets {
		t, err := config.ParseID(name)
		if err != nil || t.IsOrg() {
			unknown = true
			continue
		}
		jobs, err := api.ActiveJobs(ctx, t)
		unknown = unknown || err != nil
		for _, j := range jobs {
			// The rest of the name has no dash. With one, the runner belongs to a
			// machine whose name only begins like this one's.
			rest, ours := strings.CutPrefix(j.Runner, s.PoolName(t.Pool)+"-")
			r := cutRun{config.Target{Owner: t.Owner, Repo: t.Repo}, j.Run}
			if ours && !strings.Contains(rest, "-") && j.Status == "in_progress" && !slices.Contains(runs, r) {
				runs = append(runs, r)
			}
		}
	}
	return runs, unknown
}

// askTime limits all questions about interrupted runs together: the jobs go on
// until then, without the service.
var askTime = time.Minute

// cancelInterrupted cancels the runs whose jobs are about to be ended here:
// GitHub would go on showing them as running. What it cannot cancel, it names.
func (u *ui) cancelInterrupted(ctx context.Context, p config.Paths) {
	const unasked = "GitHub could not be asked about everything this machine was running. If a run hangs there, cancel it"
	targets, err := service.Registered(p)
	if err == nil && len(targets) == 0 {
		return
	}
	s, err2 := config.Load(p)
	c, err3 := credential.Load(p)
	if errors.Join(err, err2, err3) != nil {
		u.warn("Jobs", unasked)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, askTime)
	defer cancel()
	api := githubapi.New(c)
	runs, unknown := interrupted(ctx, api, s, targets)
	var cancelled, left []string
	var why error
	for _, r := range runs {
		err := api.CancelRun(ctx, r.target, r.id)
		var refused *githubapi.Error
		limited := errors.As(err, &refused) && refused.Wait > 0 // also a 403
		switch code := githubapi.StatusOf(err); {
		case err == nil:
			cancelled = append(cancelled, r.String())
			continue
		case code == http.StatusForbidden && !limited || code == http.StatusNotFound:
			err = errors.New(`the credential lacks the permission "Actions: read and write"`)
		}
		left, why = append(left, r.String()), err
	}
	if len(cancelled) > 0 {
		u.ok("Jobs", "GitHub was asked to cancel these runs, which can take it some minutes:\n%s", indent(strings.Join(cancelled, "\n")))
	}
	if len(left) > 0 {
		u.warn("Jobs", "these runs were interrupted but not cancelled: %v. GitHub may go on showing them as running. Cancel them there:\n%s", why, indent(strings.Join(left, "\n")))
	}
	if unknown {
		u.warn("Jobs", unasked)
	}
}
