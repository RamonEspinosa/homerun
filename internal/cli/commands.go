package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"runtime"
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
	"github.com/RamonEspinosa/homerun/internal/runner"
	"github.com/RamonEspinosa/homerun/internal/secret"
	"github.com/RamonEspinosa/homerun/internal/service"
	"github.com/RamonEspinosa/homerun/internal/update"
)

// load reads the settings of a machine that has been set up.
func load(p config.Paths) (config.Settings, error) {
	s, err := config.Load(p)
	if errors.Is(err, fs.ErrNotExist) {
		return s, fmt.Errorf("this machine is not set up yet; run `%s setup`", app.Name)
	}
	return s, err
}

func repoCmd(p config.Paths, u *ui) *cobra.Command {
	cmd := group(&cobra.Command{Use: "repo", Short: "Choose which repos this machine serves"})
	listed := func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
		s, _ := config.Load(p)
		return s.Repos, cobra.ShellCompDirectiveNoFileComp
	}
	var public, yes bool
	add := &cobra.Command{
		Use:   "add [owner/repo | organization]...",
		Short: "Serve more repos; without a name, choose from a list",
		Long: "Serve more repos. Without a name, choose from a list of your private ones.\n\n" +
			"A public repo is refused unless you allow it with --public, also one that becomes\npublic later.\n\n" + publicRisk() +
			"\n\nAdd --public to a repo that is served already to allow it, and --public=false to take\nthat back. It ends by itself if the repo becomes private: public again, it needs a new\nyes. An organization cannot be allowed as a whole; name its repos.",
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := load(p)
			if err != nil {
				return err
			}
			targets, err := targetsOf(args)
			if err != nil {
				return err
			}
			if cmd.Flags().Changed("public") && !public {
				return u.refusePublic(p, s, targets)
			}
			c, err := credential.Load(p)
			if err != nil {
				return err
			}
			api := githubapi.New(c)
			if public && len(args) == 0 {
				return errNameRepo
			}
			if len(args) == 0 {
				if !u.interactive {
					return errors.New("name at least one repo, as owner/repo")
				}
				if targets, err = u.askRepos(cmd.Context(), api); err != nil {
					return err
				}
			}
			if public {
				for _, t := range targets {
					if t.IsOrg() {
						return fmt.Errorf("%s is an organization: name its public repos one by one", t)
					}
					if s.Dispatch == config.DispatchPolling {
						break // the check below refuses it
					}
					id, err := isPublic(cmd.Context(), api, t)
					switch {
					case id != 0:
						if err := u.allowPublic(&s, t, id, yes, "--yes"); err != nil {
							return err
						}
					case err == nil: // else the check below says what is wrong
						// At once: with the service stopped, nobody else would notice.
						if _, err := config.EndPublic(p, t.String(), s.PublicID(t.String())); err != nil {
							return err
						}
						s.AllowPublic(t.String(), 0)
						u.warn("Private", "%s is not public, so there is nothing to allow. If it becomes public, it is refused until you run this again", t)
					}
				}
			}
			if err := u.checkTargets(cmd.Context(), api, targets, s); err != nil {
				return fmt.Errorf("nothing was added: %w", err)
			}
			var added []config.Target
			for _, t := range targets {
				if s.AddRepo(t.String()) {
					added = append(added, t)
				} else if !public {
					u.warn("Unchanged", "%s was listed already", t)
				}
			}
			if err := config.Save(p, s); err != nil {
				return err
			}
			if len(added) > 0 {
				u.say("")
				u.sendJobs(added, s.Label)
			}
			return nil
		},
	}
	add.Flags().BoolVar(&public, "public", false, "allow a public repo, after a warning; --public=false takes that back")
	add.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask about a public repo")
	cmd.AddCommand(add,
		&cobra.Command{
			Use:               "remove owner/repo...",
			Aliases:           []string{"rm"},
			Short:             "Stop serving repos; their running jobs finish first",
			Args:              cobra.MinimumNArgs(1),
			ValidArgsFunction: listed,
			RunE: func(cmd *cobra.Command, args []string) error {
				s, err := load(p)
				if err != nil {
					return err
				}
				targets, err := targetsOf(args)
				if err != nil {
					return err
				}
				var names []string
				for _, t := range targets {
					name := s.RemoveRepo(t.String())
					if name == "" {
						return fmt.Errorf("%s is not listed; see `%s repo list`", t, app.Name)
					}
					names = append(names, name)
				}
				if err := config.Save(p, s); err != nil {
					return err
				}
				for _, name := range names {
					u.ok("Removed", "%s", name)
				}
				// A running service cleans up at GitHub by itself. Otherwise do it here.
				c, err := credential.Load(p)
				if err != nil {
					return nil
				}
				for _, name := range names {
					notes, err := service.Unregister(cmd.Context(), p, s, c, name)
					for _, n := range notes {
						u.warn("GitHub", "%s", n)
					}
					if errors.Is(err, service.ErrRunning) {
						return nil
					} else if err != nil {
						u.warn("GitHub", "could not remove this machine's registration yet; the service will retry: %v", err)
					}
				}
				return nil
			},
		},
		&cobra.Command{
			Use: "list", Aliases: []string{"ls"}, Short: "List the repos this machine serves", Args: cobra.NoArgs,
			RunE: func(*cobra.Command, []string) error {
				s, err := load(p)
				if err != nil {
					return err
				}
				for _, r := range s.Repos {
					if s.PublicID(r) != 0 {
						r += "  (public repo allowed)"
					}
					u.say("%s", r)
				}
				return nil
			},
		},
	)
	return cmd
}

func configCmd(p config.Paths, u *ui) *cobra.Command {
	var help strings.Builder
	for _, k := range config.Keys {
		fmt.Fprintf(&help, "  %-14s %s\n", k.Name, k.Help)
	}
	return &cobra.Command{
		Use:   "config [setting [value]]",
		Short: "Show or change settings",
		Long: "Show all settings, show one, or change one. Changes apply within seconds and do not\ninterrupt running jobs.\n\nSettings:\n" +
			strings.TrimRight(help.String(), "\n"),
		Example: fmt.Sprintf("  %[1]s config\n  %[1]s config max_jobs 2\n  %[1]s config max_jobs auto", app.Name),
		Args:    cobra.MaximumNArgs(2),
		ValidArgsFunction: func(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
			var out []string
			switch {
			case len(args) == 0:
				for _, k := range config.Keys {
					out = append(out, k.Name+"\t"+k.Help)
				}
			case len(args) == 1 && args[0] == "max_jobs":
				out = []string{"auto"}
			case len(args) == 1 && args[0] == "prestart":
				out = []string{config.PrestartAuto, config.PrestartOff}
			case len(args) == 1 && args[0] == "cache":
				out = []string{config.CacheAuto, config.CacheOff}
			case len(args) == 1 && args[0] == "dispatch":
				out = []string{config.DispatchScaleSet, config.DispatchPolling}
			case len(args) == 1 && (args[0] == "updates" || args[0] == "runner_updates"):
				out = []string{config.UpdatesAuto, config.UpdatesOff}
			}
			return out, cobra.ShellCompDirectiveNoFileComp
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := load(p)
			if err != nil {
				return err
			}
			switch len(args) {
			case 0:
				for _, k := range config.Keys {
					v, _ := s.Get(k.Name)
					u.say("%-14s %-16s %s", k.Name, v, u.dim(k.Help))
				}
			case 1:
				v, err := s.Get(args[0])
				if err != nil {
					return err
				}
				u.say("%s", v)
			case 2:
				oldLabel := s.Label
				if err := s.Set(args[0], args[1]); err != nil {
					return err
				}
				size := args[0] == "job_cpus" || args[0] == "job_memory_mb"
				var hw config.Hardware
				if size {
					if hw, err = config.DetectHardware(); err != nil {
						return err
					}
					if err := s.Fits(hw, args[0]); err != nil {
						return err
					}
				}
				if s.Dispatch == config.DispatchPolling && args[0] == "dispatch" {
					if err := canPoll(cmd.Context(), p, s); err != nil {
						return fmt.Errorf("nothing was changed: %w", err)
					}
				}
				if err := config.Save(p, s); err != nil {
					return err
				}
				u.ok("Changed", "%s = %s", args[0], args[1])
				if note := s.Capped(); note != "" && args[0] == "max_jobs" {
					u.warn("Jobs", "%s", note)
				}
				if size {
					u.ok("Jobs", "at most %s at once", plural(s.JobLimit(hw), "job"))
				}
				if args[0] == "runner_updates" && !s.KeepsRunner() {
					u.warn("Runner", "GitHub stops giving jobs to a runner about two months after a newer one came out. This machine then takes no jobs until you turn this on again")
				}
				if !strings.EqualFold(oldLabel, s.Label) {
					u.warn("Label", "set the variable CI_RUNNER to %s in your repos. Jobs that already wait for %s will not run on this machine", s.Label, oldLabel)
					for _, name := range s.SizeNames() {
						u.warn("Label", "and %s to %s", config.Variable(name), s.PoolLabel(name))
					}
				}
				if note := s.Uncached(); note != "" && (args[0] == "dispatch" || args[0] == "cache") {
					u.warn("Cache", "%s", note)
				}
			}
			return nil
		},
	}
}

func canPoll(ctx context.Context, p config.Paths, s config.Settings) error {
	c, err := credential.Load(p)
	if err != nil {
		return err
	}
	api := githubapi.New(c)
	targets, err := targetsOf(s.Repos)
	if err != nil {
		return err
	}
	for _, t := range targets {
		if s.PublicID(t.String()) != 0 {
			return &githubapi.PublicError{Target: t.String(), Polling: true}
		}
	}
	for _, t := range targets {
		if t.IsOrg() {
			return fmt.Errorf("polling works for single repos only, and %s is an organization", t)
		}
		if err := api.CheckActions(ctx, t); err != nil {
			return fmt.Errorf("%s: %w. Add it to the token on GitHub, or run `%s login` with a new one", t, err, app.Name)
		}
	}
	return nil
}

func statusCmd(p config.Paths, u *ui) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show what this machine is doing",
		Long:  "Show what this machine is doing. The exit code is 0 only when it can take jobs.",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			set, err := load(p)
			if err != nil {
				return err
			}
			st, running, err := service.ReadStatus(p)
			if err != nil {
				return err
			}
			noteStorage(&st, backend.Storage())
			healthy := running && st.CanTakeJobs()
			if asJSON {
				updates, err := update.Read(p)
				if err != nil {
					return err
				}
				raw, err := json.MarshalIndent(struct {
					Running bool   `json:"running"`
					Healthy bool   `json:"healthy"`
					Label   string `json:"label"`
					service.Status
					Updates   update.State   `json:"updates"`
					Runner    ghrunner.State `json:"runner"`
					RootParts string         `json:"root_parts,omitempty"` // why to run setup
				}{running, healthy, set.Label, st, updates, ghrunner.Open(ghrunner.Dir(p)).Read(), rootParts(p)}, "", "  ")
				if err != nil {
					return err
				}
				u.say("%s", raw)
			} else {
				printStatus(u, set, st, running)
				u.printUpdates(p, set)
			}
			if !healthy {
				return errSilent
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

// noteStorage is for a service that has not noticed yet that its drive is gone, or
// hangs because of it.
func noteStorage(st *service.Status, err error) {
	if err != nil && st.JobsOff == "" {
		st.JobsOff = err.Error()
	}
}

func printStatus(u *ui, set config.Settings, st service.Status, running bool) {
	if !running {
		u.fail("Service", "not running. Run `%s setup` to install or repair it", app.Name)
		for _, r := range set.Repos {
			u.say("    %s", r)
		}
		return
	}
	u.ok("Service", "running, version %s", st.Version)
	// It writes at least once a minute.
	if old := time.Since(st.Updated); !st.Updated.IsZero() && old > 5*time.Minute {
		u.warn("Service", "no news for %s, so what follows may be old. It has just started, or waits for a disk that does not answer", old.Round(time.Minute))
	}
	if st.Problem != "" {
		u.fail("Settings", "%s", st.Problem)
	}
	if st.JobsOff != "" {
		u.fail("Isolation", "%s", st.JobsOff)
	} else {
		u.ok("Isolation", "%s", st.Isolation)
	}
	labels := "label " + set.Label
	if all := set.Labels(); len(all) > 1 {
		labels = "labels " + and(all)
	}
	u.ok("Jobs", "%d of %d slots in use; %s", len(st.Runners), st.Limit, labels)
	if note := set.Capped(); note != "" {
		u.warn("Jobs", "%s", note)
	}
	if note := set.Counted(); note != "" {
		u.warn("Jobs", "%s", note)
	}
	if st.Saving {
		u.ok("Cache", "being saved for the next job")
	}
	for _, text := range st.Refused {
		u.warn("Cache", "%s", text)
	}
	if st.TokenRefused {
		u.fail("Token", "GitHub no longer accepts it, probably because it has expired or was deleted.\n    No new jobs come until you make a new one: run `%s login`", app.Name)
	} else if note := expiryNote(st.TokenExpires); note != "" {
		u.warn("Token", "%s", note)
	}
	printPing(u, st)
	if len(st.Targets) > 0 {
		u.say("")
	}
	for _, t := range st.Targets {
		if st.TokenRefused { // said once, above; without a token, nothing else about it is sure
			u.warn("Repo", "%s: waits for the new token", t.Name)
			continue
		}
		if t.Problem != "" {
			u.fail("Repo", "%s\n%s", t.Name, indent(t.Problem))
			continue
		}
		text := t.State
		if t.State == "listening" {
			text = fmt.Sprintf("%d running, %d starting", t.Running, t.Waiting)
		}
		if t.Public {
			text += "; allowed to be public, so strangers can send jobs"
		}
		u.ok("Repo", "%s: %s", t.Name, text)
	}
	if len(st.Runners) > 0 {
		u.say("")
	}
	for _, r := range st.Runners {
		u.say("    %s  %s, %s", r.Target, r.State, time.Since(r.Since).Round(time.Second))
	}
	for _, h := range st.Hints {
		u.warn("Hint", "%s", h)
	}
	printEndings(u, st.Endings)
}

// testNetworkFlag is on the commands that start VMs, and in no settings file:
// the test network must never be on by accident.
func testNetworkFlag(cmd *cobra.Command, repos *[]string) *cobra.Command {
	cmd.Flags().StringArrayVar(repos, "unsafe-test-network", nil,
		"TESTING ONLY: use a network that needs no root, for this `owner/repo` and no other")
	return cmd
}

func testCmd(p config.Paths, u *ui) *cobra.Command {
	var testRepos []string
	var vmOnly bool
	cmd := testNetworkFlag(&cobra.Command{
		Use:   "test",
		Short: "Check that this machine can run jobs safely",
		Long: `Check the credential, every repo, and that a job could not reach this machine or
the home network. Then run a small test job of our own in a VM; it does not come
from GitHub. No job runs unless a job is kept away from the home network.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !vmOnly {
				return check(cmd.Context(), p, u, testRepos...)
			}
			s, err := load(p)
			if err != nil {
				return err
			}
			if err := checkVM(cmd.Context(), p, u, s, testRepos...); !errors.Is(err, errNoRunner) {
				return err
			}
			return nil // the network block works, so it stays, and the service tries again
		},
	}, &testRepos)
	cmd.Flags().BoolVar(&vmOnly, "vm-only", false, "") // for setup, which has checked GitHub before
	_ = cmd.Flags().MarkHidden("vm-only")
	return cmd
}

// check prints every result and returns errSilent if one failed.
func check(ctx context.Context, p config.Paths, u *ui, testRepos ...string) error {
	s, err := load(p)
	if err != nil {
		return err
	}
	var failed error
	c, err := credential.Load(p)
	if err != nil {
		u.fail("GitHub", "%v", err)
		failed = errSilent
	} else {
		targets, err := targetsOf(s.Repos)
		if err != nil {
			return err
		}
		if u.checkTargets(ctx, githubapi.New(c), targets, s) != nil {
			failed = errSilent
		}
	}
	if checkVM(ctx, p, u, s, testRepos...) != nil {
		failed = errSilent
	}
	return failed
}

// errNoRunner means that all works, but GitHub's runner could not be had for an image
// without one.
var errNoRunner = errors.New("GitHub's runner is not here yet")

// lacksRunner reports whether no job can start for that reason.
func lacksRunner(p config.Paths) bool {
	m, err := image.Peek(image.Dir(p))
	if err != nil || m.Runner == nil {
		return false
	}
	store := ghrunner.Open(ghrunner.Dir(p))
	r := store.Read().Good
	return r == nil || store.Usable(r) != nil
}

// checkVM is the part of check that needs a VM and not GitHub's API.
func checkVM(ctx context.Context, p config.Paths, u *ui, s config.Settings, testRepos ...string) error {
	b := backend.New(backend.Options{Paths: p, Log: slog.New(slog.DiscardHandler), Notice: u.notice, TestRepos: testRepos})
	defer b.Close()
	lacks := lacksRunner(p)
	if lacks {
		u.say("GitHub's runner is not in the VM image, so this gets it from GitHub, about 140 MB, and tries it.")
	}
	late := runner.Gate(ctx, b)
	if late != nil && !errors.Is(late, runner.ErrUnprepared) {
		u.fail("Isolation", "%v", late)
		return errSilent
	}
	u.ok("Isolation", "%s: jobs cannot reach this machine or the home network", b.Name())
	if late != nil {
		u.fail("Runner", "%v. The service tries again by itself, and starts no job before", late)
	} else if r := ghrunner.Open(ghrunner.Dir(p)).Read().Good; lacks && r != nil {
		u.ok("Runner", "GitHub's runner %s is here, was checked, and starts in a VM", r.Version)
	}
	if err := backend.Room(p); err != nil {
		u.fail("Disk", "no job can start: %v", err)
		return errSilent
	}
	if t, ok := b.(interface {
		TestJob(ctx context.Context, cpus, memoryMB int) error
	}); ok {
		if err := t.TestJob(ctx, s.JobCPUs, s.JobMemoryMB); err != nil {
			u.fail("Test job", "a job of our own did not work in a VM: %v", err)
			return errSilent
		}
		u.ok("Test job", "a VM of a job's size reached the internet, built an image and ran a container")
	}
	if late != nil {
		return errNoRunner
	}
	return nil
}

func uninstallCmd(p config.Paths, u *ui) *cobra.Command {
	var yes, force, dryRun bool
	cmd := &cobra.Command{
		Use:   "uninstall",
		Short: "Remove everything from this machine and from GitHub",
		Long: `Stop and remove the boot service, the network block, this machine's registrations
at GitHub, the settings, the stored credential and the program. The source folder
stays.

With --force, jobs that still run are ended. Their workflow runs are then
cancelled at GitHub if the credential has the permission "Actions: read and
write". GitHub cancels whole runs, including their jobs on other machines.
Without the permission, you get links to cancel them yourself.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if dryRun {
				return u.previewSystem(p, true)
			}
			if err := notRoot(); err != nil {
				return err
			}
			st, running, err := service.ReadStatus(p)
			if err != nil && !force {
				return err
			}
			if running && !force {
				jobs, err := jobsNow(p, st, running)
				if err != nil {
					return fmt.Errorf("%w. Add --force to go on and end what runs", err)
				}
				if jobs > 0 {
					return fmt.Errorf("%s in use. Wait, or add --force to end the jobs", plural(jobs, "slot"))
				}
			}
			if left, err := backend.Leftovers(p); !force && (err != nil || !running && len(left) > 0) {
				return errors.Join(fmt.Errorf("%s may still be running. Start the service and wait, or add --force to end the jobs", plural(len(left), "job")), err)
			}
			if !yes {
				detail := "Settings and the stored credential are deleted."
				if force {
					detail += "\nJobs that still run are ended. GitHub cancels their whole runs, including their jobs on other machines."
				}
				if err := u.confirm("Remove "+app.Name+" from this machine?", detail, "--yes"); err != nil {
					return err
				}
			}
			in, err := installation(p)
			if err != nil {
				return err
			}
			// The service first: it would register everything again.
			others := in.Others()
			if others {
				if running {
					return errors.New("the service is running in another terminal; stop it first")
				}
				u.warn("System", "the boot service and network block belong to an installation with other folders, so they and the program stay")
			} else if in.Installed() {
				if runtime.GOOS == "darwin" {
					err = undo(in)
				} else {
					u.say("Removing the boot service and the network block needs sudo.")
					err = passthrough("sudo", append([]string{in.Binary, "system", "remove"}, systemArgs(in)...)...)
				}
				if err != nil {
					return fmt.Errorf("the system part was not removed: %w", err)
				}
				u.ok("System", "boot service and network block removed")
			} else if running {
				return errors.New("the service is running in another terminal; stop it first")
			}
			// Then its VMs, which outlive it. Not before this point: until here, the
			// uninstall could still fail and leave the jobs running.
			if force {
				u.cancelInterrupted(cmd.Context(), p)
				// Without this, the rest would fail one by one, and --force would
				// then delete the credential that is needed to try again.
				if cmd.Context().Err() != nil {
					return fmt.Errorf("stopped before everything was removed. Run `%s uninstall --force` again to finish", app.Name)
				}
			}
			if err := backend.Remove(cmd.Context(), p); err != nil {
				return fmt.Errorf("the job VMs were not removed: %w", err)
			}
			notes, err := unregisterAll(cmd.Context(), p)
			for _, n := range notes {
				u.warn("GitHub", "%s", n)
			}
			if err != nil {
				if !force {
					return fmt.Errorf("this machine is still registered with GitHub. Run `%s login` if the credential expired and try again, or add --force to leave it: %w", app.Name, err)
				}
				u.warn("GitHub", "left registered: %v", err)
			} else if len(notes) == 0 {
				u.ok("GitHub", "no registrations left")
			}
			c, credErr := credential.Load(p)
			if err := deleteSettings(p); err != nil {
				return err
			}
			u.ok("Settings", "removed")
			if others {
				err = in.ForgetTools()
			} else if err = in.Forget(); err == nil {
				u.ok("Program", "removed %s", in.Binary)
			}
			if credErr == nil { // also after an error: the next try does not find it
				u.say("%s", stillWorks(c))
			}
			return err
		},
	}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "show every change to the system, and change nothing")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask")
	cmd.Flags().BoolVar(&force, "force", false, "go on despite running jobs or an unreachable GitHub")
	return cmd
}

// stillWorks says what an uninstall cannot take back.
func stillWorks(c credential.Credential) string {
	if c.IsApp() {
		return "The GitHub App and its key still work. If nothing else uses them, delete the app: https://github.com/settings/apps, or in the settings of the organization that owns it"
	}
	return "The token still works at GitHub. If nothing else uses it, delete it: https://github.com/settings/personal-access-tokens (a classic one: https://github.com/settings/tokens)"
}

// deleteSettings deletes what the commands and the service keep in their folders,
// and the folders if nothing else is in them.
func deleteSettings(p config.Paths) error {
	if err := errors.Join(credential.Delete(p), credential.Delete(updateLogin(p)), update.Forget(p)); err != nil {
		return err
	}
	_ = os.Remove(updateLogin(p).ConfigDir)
	if err := config.SavePingURL(p, secret.Value{}); err != nil {
		return err
	}
	if err := os.Remove(p.PublicFile()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Remove(p.SettingsFile()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := service.Forget(p); err != nil {
		return err
	}
	_ = os.Remove(p.ConfigDir) // only if nothing else is in it
	return nil
}

func unregisterAll(ctx context.Context, p config.Paths) (notes []string, err error) {
	left, err := service.Registered(p)
	if err != nil || len(left) == 0 {
		return nil, err
	}
	s, err := load(p)
	if err != nil {
		return nil, err
	}
	c, err := credential.Load(p)
	if err != nil {
		return nil, err
	}
	return service.Unregister(ctx, p, s, c, "")
}

func serviceCmd(p config.Paths) *cobra.Command {
	var testRepos []string
	return testNetworkFlag(&cobra.Command{
		Use:    "service",
		Short:  "Run the job service in the foreground; the boot service does this",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			log := slog.New(slog.NewTextHandler(os.Stderr, nil))
			if len(testRepos) > 0 {
				log.Warn("TEST NETWORK: weaker than the real one, and only for the repos named", "repos", testRepos)
			}
			up, err := updater(p)
			if err != nil {
				return err
			}
			// Opening the backend also opens the caches, which have one owner.
			open := func() runner.Backend {
				return backend.New(backend.Options{Paths: p, Log: log, TestRepos: testRepos, Service: true, GitHub: func() (*githubapi.Client, error) {
					c, err := credential.Load(p)
					return githubapi.New(c), err
				}})
			}
			return service.Run(cmd.Context(), p, open, log, service.Options{Online: service.Online, Updates: up})
		},
	}, &testRepos)
}

// Replaced in tests, which must not reach this machine's own caches.
var hasCaches, clearCaches = backend.HasCaches, backend.ClearCaches

func cacheCmd(p config.Paths, u *ui) *cobra.Command {
	cmd := group(&cobra.Command{Use: "cache", Short: "Manage what jobs keep for later ones"})
	var all bool
	clear := &cobra.Command{
		Use:   "clear [owner/repo...]",
		Short: "Delete the caches of repos, so that their next jobs start from nothing",
		Long: "Delete the caches of repos: Docker layers, packages and tools of earlier jobs.\n" +
			"Do this when a cache may contain something bad. Running jobs go on, but nothing of theirs is kept.",
		RunE: func(cmd *cobra.Command, args []string) error {
			if all == (len(args) > 0) {
				return errors.New("name the repos as owner/repo, or use --all")
			}
			// Broken settings must not keep anyone from getting rid of a bad cache.
			set, broken := config.LoadOrDefault(p)
			listed := func(repo string) bool {
				owner, _, _ := strings.Cut(repo, "/")
				return repo == "" || set.HasRepo(repo) || set.HasRepo(owner)
			}
			repos := []string{""}
			if !all {
				targets, err := targetsOf(args)
				if err != nil {
					return err
				}
				repos = nil
				for _, t := range targets {
					if t.IsOrg() {
						return fmt.Errorf("%s is an organization; name its repos one by one, or use --all", t)
					}
					repos = append(repos, t.String())
				}
			}
			var failed error
			for _, r := range repos {
				name := r
				if name == "" {
					name = "all repos"
				}
				found := hasCaches(p, r)
				done, err := clearCaches(p, r) // also if none was found: a job may leave one right now
				if err != nil {
					return err
				}
				if !found && r != "" && broken != nil {
					u.fail("Not found", "%s has no cache here, so nothing was deleted. Whether this machine serves it is unknown: %v", name, broken)
					failed = errSilent
				} else if !found && !listed(r) {
					u.fail("Not found", "%s has no cache here and is not served by this machine, so nothing was deleted. Is the name right?", name)
					failed = errSilent
				} else if !found {
					u.ok("Cleared", "%s: there was no cache", name)
				} else if done {
					u.ok("Cleared", "%s", name)
				} else {
					u.ok("Cleared", "%s, as soon as the service runs; no job gets the old cache", name)
				}
			}
			return failed
		},
	}
	clear.Flags().BoolVar(&all, "all", false, "clear the caches of all repos")
	cmd.AddCommand(clear)
	return cmd
}
