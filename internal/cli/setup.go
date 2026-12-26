package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"charm.land/huh/v2"
	"github.com/spf13/cobra"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/backend"
	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/credential"
	"github.com/RamonEspinosa/homerun/internal/githubapi"
	"github.com/RamonEspinosa/homerun/internal/image"
	"github.com/RamonEspinosa/homerun/internal/kvm"
	"github.com/RamonEspinosa/homerun/internal/release"
	"github.com/RamonEspinosa/homerun/internal/service"
	"github.com/RamonEspinosa/homerun/internal/system"
)

func setupCmd(p config.Paths, u *ui) *cobra.Command {
	var f credentialFlags
	var repos, public, sets []string
	var noSystem, dryRun bool
	var imageDir, login string
	var refresh bool
	cmd := &cobra.Command{
		Use:   "setup",
		Short: "Set up this machine, or repair and continue an earlier setup",
		Long: `Set up this machine: sign in to GitHub, choose repos, install the VM image, the
network block and the boot service, and test it all in a VM. It asks only for what
it cannot work out. If the test fails, it takes its changes to the system back.

Run it again at any time. It keeps what works and continues where it stopped.
Every question has a flag, so setup can also run unattended.`,
		Example: fmt.Sprintf(`  %[1]s setup
  %[1]s setup --dry-run
  %[1]s setup --repo you/app --repo you/site --token-file ~/token
  %[1]s setup --repo your-org --token-stdin --set max_jobs=4 < token`, app.Name),
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if dryRun {
				return u.previewSystem(p, false)
			}
			if login != "" {
				sets = append(sets, "login="+login)
			}
			return setup(cmd, p, u, &f, repos, public, sets, noSystem, imageDir, refresh)
		},
	}
	f.register(cmd)
	fs := cmd.Flags()
	fs.StringArrayVar(&repos, "repo", nil, "a repo (owner/repo) or organization to serve; repeat for more")
	fs.StringArrayVar(&public, "public-repo", nil, "like --repo, for a public `repo`: strangers can then run code in VMs here; see `repo add --help`")
	fs.StringArrayVar(&sets, "set", nil, "change a setting, as in max_jobs=2; see `config`")
	fs.BoolVar(&dryRun, "dry-run", false, "show every change to the system in full, and change nothing")
	fs.BoolVar(&noSystem, "no-system", false, "skip everything that needs sudo, such as the boot service")
	if runtime.GOOS == "darwin" {
		fs.StringVar(&login, "login", "", "after a restart: automatic (needs FileVault off) or manual")
		fs.BoolVar(&refresh, "refresh-images", false, "make the VM images again, with the newest tools and GitHub runner; once a month")
		return cmd
	}
	fs.StringVar(&imageDir, "image", "", "the `folder` with the VM image to install (default: where image/build.sh leaves it)")
	_ = cmd.MarkFlagDirname("image")
	return cmd
}

func setup(cmd *cobra.Command, p config.Paths, u *ui, f *credentialFlags, repos, public, sets []string, noSystem bool, imageDir string, refresh bool) error {
	ctx := cmd.Context()
	if err := notRoot(); err != nil {
		return err
	}
	s, err := config.LoadOrDefault(p)
	if err != nil {
		return err
	}
	hw, err := config.DetectHardware()
	if err != nil {
		return err
	}
	for _, kv := range sets {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return fmt.Errorf("write --set %s as name=value", kv)
		}
		if err := s.Set(k, v); err != nil {
			return err
		}
		if err := s.Fits(hw, k); err != nil {
			return err
		}
	}
	for _, r := range append(slices.Clone(repos), public...) {
		t, err := config.ParseTarget(r)
		if err != nil {
			return err
		}
		s.AddRepo(t.String())
	}
	targets, err := targetsOf(s.Repos)
	if err != nil {
		return err
	}

	u.say("%s", u.bold("Setting up "+app.Name))
	u.say("")
	u.ok("Machine", "%s: %s at a time", hw, plural(s.JobLimit(hw), "job"))
	if note := s.Capped(); note != "" {
		u.warn("Jobs", "%s", note)
	}
	if note := s.Uncached(); note != "" {
		u.warn("Cache", "%s", note)
	}
	if runtime.GOOS == "linux" {
		u.sleepAdvice(system.WhenLinuxSleeps(system.Ask, os.DirFS("/")))
	}

	// Before the questions and the download: a machine that cannot run VMs should
	// not cost anybody a token and 500 MB first.
	if runtime.GOOS == "linux" && !noSystem {
		if err := suits(); err != nil {
			return err
		}
	}

	// Credential: from flags, else the stored one if it works, else ask.
	var api *githubapi.Client
	if f.given() {
		c, err := f.read(p, cmd.InOrStdin())
		if err != nil {
			return err
		}
		api, err = u.adopt(ctx, c)
		if err != nil {
			return err
		}
	} else if c, err := credential.Load(p); err == nil {
		api = githubapi.New(c)
		if _, err := api.ListRepos(ctx); err == nil {
			u.ok("GitHub", "signed in from before (%s)", c.Kind())
		} else if githubapi.StatusOf(err) == 401 && u.interactive {
			u.fail("GitHub", "the stored credential no longer works, so a new one is needed")
			api = nil
		} else if githubapi.StatusOf(err) == 0 {
			return err
		} else {
			return fmt.Errorf("the stored credential does not work; run `%s login`: %w", app.Name, err)
		}
	} else if !errors.Is(err, credential.ErrNone) && !u.interactive {
		return err
	}
	for api == nil {
		c, err := u.askCredential(ctx, p, targets)
		if err != nil {
			return err
		}
		api, err = u.adopt(ctx, c)
		if githubapi.StatusOf(err) == 401 { // likely a slip while pasting
			u.fail("GitHub", "%v. Try again, or press Ctrl+C to stop", err)
		} else if err != nil {
			return err
		}
	}

	if len(targets) == 0 {
		if targets, err = u.askRepos(ctx, api); err != nil {
			return err
		}
	}
	for _, t := range targets {
		id, err := isPublic(ctx, api, t)
		if id == 0 && err == nil {
			s.AllowPublic(t.String(), 0) // private now, so the word for it has ended
		}
		if id == 0 || id == s.PublicID(t.String()) || s.Dispatch == config.DispatchPolling { // the check below says what is wrong
			continue
		}
		named := slices.ContainsFunc(public, func(r string) bool {
			x, err := config.ParseTarget(r)
			return err == nil && strings.EqualFold(x.String(), t.String())
		})
		if !named && !u.interactive {
			continue // the check below refuses it, and says how to allow it
		}
		if err := u.allowPublic(&s, t, id, named, "--public-repo "+t.String()); err != nil {
			return err
		}
	}
	if err := u.checkTargets(ctx, api, targets, s); err != nil {
		return fmt.Errorf("%w. Fix that and run `%s setup` again; it continues from here", err, app.Name)
	}
	for _, t := range targets {
		s.AddRepo(t.String())
	}
	if err := config.Save(p, s); err != nil {
		return err
	}
	u.ok("Settings", "saved in %s", p.SettingsFile())
	u.checkReleases(ctx, p)

	image, err := u.getImage(ctx, p, imageDir)
	if err != nil {
		return err
	}
	var ready error
	switch {
	case runtime.GOOS == "darwin" && !noSystem:
		ready = u.installMac(ctx, p, &s, refresh)
	case noSystem || runtime.GOOS != "linux":
		if noSystem {
			u.warn("System", "skipped, as asked: %s will not start with the machine", app.Name)
		} else if err := u.installSystem(ctx, p); err != nil {
			return err
		}
		u.testing()
		ready = checkVM(ctx, p, u, s)
	case !image:
		ready = errSilent
	default:
		ready = u.installSystem(ctx, p)
	}
	u.say("")
	if ready == nil && lacksRunner(p) || errors.Is(ready, errNoRunner) {
		u.say("%s: this machine does not run jobs yet, because it could not get GitHub's runner.", u.bold("NOT YET"))
		u.say("The reason is above, at Runner. All else works and stays. While the service runs, it tries")
		u.say("again by itself and then takes jobs; `%s status` shows it.", app.Name)
		return errSilent
	}
	if ready != nil {
		if !errors.Is(ready, errSilent) {
			u.fail("System", "%v", ready)
			u.say("")
		}
		u.say("%s: this machine does not run jobs yet. The reason is above, at FAIL or ✗.", u.bold("FAIL"))
		u.say("Fix it and run `%s setup` again; your answers are saved. Nothing is registered with", app.Name)
		u.say("GitHub until every check passes.")
		if runtime.GOOS == "linux" {
			u.say("What failed VMs printed is in %s.", filepath.Join(p.StateDir, "job-vms", "logs"))
		}
		return errSilent
	}
	u.say("%s: this machine can run jobs. The service repeats the check, then signs up with", u.bold("PASS"))
	u.say("GitHub within about a minute; `%s status` shows it.", app.Name)
	u.say("The test job was our own. The first real job still has to show that GitHub's side works.")
	u.say("")
	u.sendJobs(targets, s.Label)
	for _, name := range s.SizeNames() {
		u.say("")
		u.say("For jobs of the size %s, use this line, and set %s to %s:", name, config.Variable(name), s.PoolLabel(name))
		u.say("")
		u.say("  %s", runsOn(name))
	}
	if s.Mac != nil && len(s.Pools()) > 1 {
		u.say("")
		u.say("For macOS and iOS jobs, use this line, and set CI_RUNNER_MACOS to %s:", s.PoolLabel(config.PoolMacOS))
		u.say("")
		u.say("  runs-on: ${{ vars.CI_RUNNER_MACOS || 'macos-latest' }}")
	}
	return nil
}

// suits says what this machine lacks to run job VMs, all at once. Replaced in tests,
// which also run where there is no KVM.
var suits = func() error { return errors.Join(kvm.Check(), system.CheckPrograms()) }

// sendJobs says what is left to do at GitHub, so that jobs of these repos come here.
func (u *ui) sendJobs(targets []config.Target, label string) {
	u.say("Jobs come here once you do two things. In your workflows, use this line for each job:")
	u.say("")
	u.say("  runs-on: ${{ vars.CI_RUNNER || 'ubuntu-latest' }}")
	u.say("")
	u.say("And set the variable CI_RUNNER to %s, with GitHub's tool gh on any computer:", label)
	u.say("")
	org := false
	for _, t := range targets {
		repo := t.String()
		if t.IsOrg() {
			org = true
			repo += "/REPO"
		}
		u.say("  gh variable set CI_RUNNER --body %s -R %s", label, repo)
	}
	u.say("")
	if org {
		u.say("Put the name of a repo in place of REPO, and repeat that for each one.")
	}
	u.say("Or on GitHub's page of the repo: Settings > Secrets and variables > Actions > Variables.")
	u.say("To go back to GitHub's runners, delete the variable.")
}

// adopt tries a new credential and stores it, so that a later failure in setup
// does not ask for it again.
func (u *ui) adopt(ctx context.Context, c chosen) (*githubapi.Client, error) {
	api := githubapi.New(c.Credential)
	if _, err := api.ListRepos(ctx); err != nil {
		return nil, fmt.Errorf("GitHub does not accept this credential, so it was not saved: %w", err)
	}
	if err := c.save(); err != nil {
		return nil, err
	}
	u.ok("GitHub", "signed in (%s)", c.Kind())
	return api, nil
}

// askRepos offers the private repos the credential covers, or typed entry.
func (u *ui) askRepos(ctx context.Context, api *githubapi.Client) ([]config.Target, error) {
	if !u.interactive {
		return nil, errors.New("no repos given; add --repo owner/repo, once per repo")
	}
	names, err := api.ListRepos(ctx)
	if err != nil {
		return nil, err
	}
	const other = "\x00"
	picked := []string{other}
	if len(names) > 0 {
		picked = nil
		options := huh.NewOptions(names...)
		options = append(options, huh.NewOption("Something else: type it", other))
		err := ask(huh.NewMultiSelect[string]().Title("Which repos should this machine serve?").
			Description("Space selects, Enter confirms, / searches. Only private repos are listed; type a public one.").
			Options(options...).Height(min(len(options)+3, 15)).Value(&picked).
			Validate(func(s []string) error {
				if len(s) == 0 {
					return errors.New("select at least one with the space bar")
				}
				return nil
			}))
		if err != nil {
			return nil, err
		}
	}
	var out []config.Target
	for _, n := range picked {
		if n != other {
			t, err := config.ParseTarget(n)
			if err != nil {
				return nil, err
			}
			out = append(out, t)
			continue
		}
		var typed string
		err := ask(huh.NewInput().Title("Repos or organizations").Description("As owner/repo, or an organization's name. Separate several with spaces.").
			Value(&typed).Validate(func(s string) error {
			if len(strings.Fields(s)) == 0 {
				return errors.New("type at least one")
			}
			_, err := targetsOf(strings.Fields(s))
			return err
		}))
		if err != nil {
			return nil, err
		}
		more, err := targetsOf(strings.Fields(typed))
		if err != nil {
			return nil, err
		}
		out = append(out, more...)
	}
	return out, nil
}

// installImage puts the image that job VMs start from in place. Without one,
// setup changes nothing that needs root.
func (u *ui) installImage(p config.Paths, from string) (ok bool, err error) {
	if runtime.GOOS != "linux" {
		return true, nil
	}
	named := from != ""
	if !named {
		if from, err = image.BuildDir(); err != nil {
			return false, err
		}
	}
	img, changed, err := image.Install(from, image.Dir(p))
	switch {
	case err == nil && changed:
		u.ok("VM image", "version %s installed from %s", img.ImageVersion, from)
		return true, nil
	case err == nil:
		u.ok("VM image", "version %s is installed", img.ImageVersion)
		return true, nil
	case named:
		return false, fmt.Errorf("nothing was installed: %w", err)
	}
	if have, e := image.Open(image.Dir(p)); e == nil {
		if !errors.Is(err, image.ErrNone) {
			u.warn("VM image", "a newer build was not installed: %v", err)
		}
		u.ok("VM image", "version %s is installed", have.ImageVersion)
		return true, nil
	}
	fix := "Fix the download, or build the image: run"
	if release.Closed() != nil {
		fix = "Build it once: run"
	}
	u.fail("VM image", `%v.
Jobs run in virtual machines, which start from this image, so none can run yet.
%s image/build.sh in the folder you cloned. It
takes up to an hour on a Raspberry Pi and needs 7 GB of free disk. Then run `+"`%s setup`"+` again.
If you have a built image elsewhere, name its folder: `+"`%s setup --image FOLDER`", err, fix, app.Name, app.Name)
	return false, nil
}

func (u *ui) testing() {
	u.say("")
	u.say("%s", u.bold("Testing in a VM, which takes a few minutes"))
	u.say("")
}

// previewSystem prints what setup, or uninstall, would do as root.
func (u *ui) previewSystem(p config.Paths, removal bool) error {
	in, err := installation(p)
	if err != nil {
		return err
	}
	steps := in.Steps()
	if removal {
		slices.Reverse(steps)
	}
	u.say("Nothing is changed now.")
	if removal && in.Others() {
		u.say("The boot service and network block belong to an installation with other folders, so they stay.")
		return nil
	}
	if !removal {
		u.say("")
		u.say("%s", u.bold("Without sudo, setup first"))
		u.say("  saves your answers in %s", p.ConfigDir)
		if runtime.GOOS == "darwin" {
			u.say("  puts the VM images in %s, after the first two steps below", backend.TartDir(p))
		} else {
			from := "one built here, or else the published one"
			if runtime.GOARCH != "amd64" {
				from = "the one built here, because none is published for this processor"
			}
			if release.Closed() != nil {
				from = "the one built here"
			}
			u.say("  puts the VM image in %s: %s", image.Dir(p), from)
			u.say("  downloads Firecracker into %s, unless it is there", filepath.Join(p.StateDir, "tools"))
		}
	}
	u.say("")
	u.say("%s", u.bold("With one sudo, it then does this, in this order"))
	for _, s := range steps {
		show := s.Preview
		if removal {
			show = s.UndoPreview
		}
		text := "  nothing: " + s.Missing
		if s.Missing == "" {
			if text = show(); text == "" {
				text = "  nothing to do"
			}
		}
		u.say("")
		u.say("%s", u.bold(s.Name))
		u.say("%s", strings.TrimRight(text, "\n"))
		if !removal && s.Prove && s.Missing == "" {
			u.say("")
			u.say("%s", u.bold("Test"))
			u.say("  as the user %s, not as root: start a VM, try to reach this machine, the home network,", in.User)
			u.say("  Tailscale and IPv6 from it, and run a small job of our own in another VM.")
			u.say("  If anything fails, a first setup takes back everything that it did with sudo.")
		}
	}
	return nil
}

// installSystem does everything outside the user's files, with one sudo, and on
// Linux tests it. It returns nil only if all of that worked.
func (u *ui) installSystem(ctx context.Context, p config.Paths) error {
	in, err := installation(p)
	if err != nil {
		return err
	}
	if runtime.GOOS == "linux" {
		if err := in.FetchTools(ctx); err != nil {
			return err
		}
	}
	if !in.Pending() {
		u.ok("System", "network block and boot service are installed and running")
		s, err := load(p)
		if err != nil {
			return err
		}
		u.testing()
		return checkVM(ctx, p, u, s)
	}
	// Such as one with the network for testing, which must not go on instead of
	// the boot service.
	if _, running, err := service.ReadStatus(p); err != nil {
		return err
	} else if running && !in.Installed() {
		return errors.New("the service is already running in another terminal; stop it there first")
	}
	// No password for something that cannot work.
	if err := backend.Room(p); err != nil {
		return err
	}
	u.say("")
	u.say("The next part changes the system, so sudo may ask for your password. It will:")
	for _, s := range in.Steps() {
		if s.Missing == "" {
			u.say("  - %s", s.Why)
		}
		if s.Prove {
			u.say("  - test in a VM that this works; if not, take everything back")
		}
	}
	u.say("")
	u.say("sudo runs this program, %s, which your account can change.", app.Name+" "+app.Version)
	u.say("It leaves Docker, Tailscale and other firewalls as they are, except for one added rule\nthat lets approved job traffic out. `%s setup --dry-run` shows every detail,\nand `%s uninstall` takes it all back.", app.Name, app.Name)
	u.say("")
	args := append([]string{in.Binary, "system", "install"}, systemArgs(in)...)
	if tty, err := os.Open("/dev/tty"); err != nil {
		args = append([]string{"-n"}, args...) // nobody can type a password: fail instead of waiting
	} else {
		tty.Close()
	}
	if err := passthrough("sudo", args...); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) { // it has said why
			return errSilent
		}
		return fmt.Errorf("sudo is needed, but did not run: %w", err)
	}
	return nil
}

// applyAsRoot is the part behind sudo. Only the test runs as the user.
func (u *ui) applyAsRoot(ctx context.Context, in system.Install) error {
	if os.Geteuid() != 0 {
		return fmt.Errorf("this is a part of `%s setup`, which runs it with sudo", app.Name)
	}
	err := in.Apply(ctx, func(ctx context.Context) error {
		cmd, err := in.AsUser(ctx, "test", "--vm-only")
		if err != nil {
			return err
		}
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		u.testing()
		if err := cmd.Run(); err != nil {
			return errors.New("the test in a VM failed")
		}
		u.say("")
		return nil
	}, func(s system.Step) { u.ok(s.Name, "done: %s", s.Why) })
	if err != nil {
		u.say("")
		u.fail("System", "%v", err)
		return errSilent
	}
	return nil
}

func passthrough(name string, args ...string) error {
	c := exec.Command(name, args...)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	return c.Run()
}

// apply runs steps and reports each.
func (u *ui) apply(steps []system.Step) error {
	for _, s := range steps {
		if s.Missing != "" {
			u.warn(s.Name, "%s", s.Missing)
			continue
		}
		if !s.Ready() {
			if err := s.Do(); err != nil {
				u.fail(s.Name, "%v", err)
				return errSilent
			}
		}
		u.ok(s.Name, "done: %s", s.Why)
	}
	return nil
}

func systemArgs(in system.Install) []string {
	return []string{"--user", in.User, "--home", in.Home, "--uid", fmt.Sprint(in.UID), "--binary", in.Binary,
		"--config-dir", in.Paths.ConfigDir, "--state-dir", in.Paths.StateDir}
}

// systemCmd is what setup and uninstall run through sudo.
func systemCmd(u *ui) *cobra.Command {
	var in system.Install
	cmd := group(&cobra.Command{Use: "system", Short: "System changes; setup and uninstall run this through sudo", Hidden: true})
	fs := cmd.PersistentFlags()
	fs.StringVar(&in.User, "user", "", "")
	fs.StringVar(&in.Home, "home", "", "")
	fs.IntVar(&in.UID, "uid", 0, "")
	fs.StringVar(&in.Binary, "binary", "", "")
	fs.StringVar(&in.Paths.ConfigDir, "config-dir", "", "")
	fs.StringVar(&in.Paths.StateDir, "state-dir", "", "")
	cmd.AddCommand(
		&cobra.Command{Use: "install", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error { return u.applyAsRoot(cmd.Context(), in) }},
		&cobra.Command{Use: "remove", Args: cobra.NoArgs, RunE: func(*cobra.Command, []string) error { return undo(in) }},
		&cobra.Command{Use: "show", Args: cobra.NoArgs, RunE: func(*cobra.Command, []string) error {
			path, content := in.ServiceFile()
			u.say("# %s\n%s", path, content)
			return nil
		}},
	)
	return cmd
}

// undo reverses the steps, last one first. One that fails does not keep the
// others from being reversed.
func undo(in system.Install) error {
	var errs []error
	for _, s := range slices.Backward(in.Steps()) {
		if s.Undo != nil {
			if err := s.Undo(); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", s.Name, err))
			}
		}
	}
	return errors.Join(errs...)
}
