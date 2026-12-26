package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"charm.land/huh/v2"
	"github.com/spf13/cobra"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/credential"
	"github.com/RamonEspinosa/homerun/internal/githubapi"
	"github.com/RamonEspinosa/homerun/internal/release"
)

// credentialFlags are the unattended answers to the credential questions.
type credentialFlags struct {
	tokenFile  string
	tokenStdin bool
	appID      string
	appInstall int64
	appKey     string
}

func (f *credentialFlags) register(cmd *cobra.Command) {
	fs := cmd.Flags()
	fs.StringVar(&f.tokenFile, "token-file", "", "use the token in this file; it is read in place, never copied")
	fs.BoolVar(&f.tokenStdin, "token-stdin", false, "read the token from standard input")
	fs.StringVar(&f.appID, "app-client-id", "", "use a GitHub App: its client ID")
	fs.Int64Var(&f.appInstall, "app-installation-id", 0, "the GitHub App's installation ID")
	fs.StringVar(&f.appKey, "app-key-file", "", "the GitHub App's private key file; it is copied")
	cmd.MarkFlagsMutuallyExclusive("token-file", "token-stdin", "app-client-id")
	cmd.MarkFlagsRequiredTogether("app-client-id", "app-installation-id", "app-key-file")
	_ = cmd.MarkFlagFilename("token-file")
	_ = cmd.MarkFlagFilename("app-key-file")
}

func (f *credentialFlags) given() bool { return f.tokenFile != "" || f.tokenStdin || f.appID != "" }

// chosen is a credential that is not stored yet.
type chosen struct {
	credential.Credential
	save func() error
}

// read reads the credential that the flags name.
func (f *credentialFlags) read(p config.Paths, in io.Reader) (chosen, error) {
	var c credential.Credential
	var err error
	switch {
	case f.tokenFile != "":
		c.Token, err = credential.ReadTokenFile(f.tokenFile)
		return chosen{c, func() error { return credential.UseTokenFile(p, f.tokenFile) }}, err
	case f.tokenStdin:
		var raw []byte
		if raw, err = io.ReadAll(io.LimitReader(in, 64<<10)); err == nil {
			c.Token, err = credential.ParseToken(string(raw))
		}
	default:
		c.ClientID, c.InstallationID = f.appID, f.appInstall
		c.PrivateKey, err = credential.ReadKeyFile(f.appKey)
	}
	return chosen{c, func() error { return credential.Save(p, c) }}, err
}

// updatesNeedToken reports whether the token for jobs should also cover the repo that
// updates come from: only if that is private and has the same owner, because a token
// covers one owner. A public one needs no permission, and the token could then
// change its settings.
func updatesNeedToken(ctx context.Context, targets []config.Target) bool {
	owner, _, _ := strings.Cut(app.Project(), "/")
	return release.Closed() == nil && len(targets) > 0 && strings.EqualFold(targets[0].Owner, owner) &&
		githubapi.Hidden(ctx, app.Project())
}

// askCredential guides a person to a new credential.
func (u *ui) askCredential(ctx context.Context, p config.Paths, targets []config.Target) (chosen, error) {
	if !u.interactive {
		return chosen{}, errors.New("no GitHub credential given; add --token-file FILE, --token-stdin or the --app-... flags")
	}
	kind := "token"
	err := ask(huh.NewSelect[string]().Title("How should this machine sign in to GitHub?").Options(
		huh.NewOption("With a token (simplest)", "token"),
		huh.NewOption("As a GitHub App you created (best for organizations)", "app"),
	).Value(&kind))
	if err != nil {
		return chosen{}, err
	}
	if kind == "app" {
		return u.askApp(p)
	}
	more := "pick the repos\nthis machine should serve."
	files := updatesNeedToken(ctx, targets)
	if files {
		more = "pick the repos\nthis machine should serve, and also " + app.Project() + ", where its updates come from."
	}
	return u.askToken(p, githubapi.TokenLink(targets, files), more)
}

func (u *ui) askToken(p config.Paths, link, which string) (chosen, error) {
	if !u.interactive {
		return chosen{}, errors.New("no GitHub credential given; add --token-file FILE or --token-stdin")
	}
	u.say("")
	u.say("Create a token here. The permissions are filled in already:")
	u.say("")
	u.say("  %s", link)
	u.say("")
	u.say("Under \"Repository access\" choose \"Only select repositories\" and %s", which)
	u.say("Then generate the token and paste it below.")
	u.say("")
	var text string
	err := ask(huh.NewInput().Title("Token").Description("It is not shown, and is stored only on this machine.").
		EchoMode(huh.EchoModeNone).Value(&text).
		Validate(func(s string) error { _, err := credential.ParseToken(s); return err }))
	if err != nil {
		return chosen{}, err
	}
	t, err := credential.ParseToken(text)
	c := credential.Credential{Token: t}
	return chosen{c, func() error { return credential.Save(p, c) }}, err
}

func (u *ui) askApp(p config.Paths) (chosen, error) {
	u.say("")
	u.say("The App needs these repository permissions: Administration (read and write) and")
	u.say("Actions (read). For a whole organization, also the organization permission")
	u.say("Self-hosted runners (read and write). Webhooks can be off.")
	if release.Closed() == nil {
		u.say("If %s, where updates come from, is private: for these,", app.Project())
		u.say("also give it Contents (read) and install it there.")
	}
	u.say("Create one at https://github.com/settings/apps/new, then install it on the repos.")
	u.say("")
	var id, install, file string
	filled := func(s string) error {
		if strings.TrimSpace(s) == "" {
			return errors.New("this is needed")
		}
		return nil
	}
	err := ask(
		huh.NewInput().Title("Client ID").Description("On the App's settings page.").Value(&id).Validate(filled),
		huh.NewInput().Title("Installation ID").Description("The number at the end of the installation's web address.").Value(&install).
			Validate(func(s string) error {
				if n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64); err != nil || n < 1 {
					return errors.New("this is a number")
				}
				return nil
			}),
		huh.NewInput().Title("Private key file").Description("The file GitHub let you download. It is copied, so you can delete it afterwards.").Value(&file).Validate(filled),
	)
	if err != nil {
		return chosen{}, err
	}
	n, _ := strconv.ParseInt(strings.TrimSpace(install), 10, 64)
	f := credentialFlags{appID: strings.TrimSpace(id), appInstall: n, appKey: strings.TrimSpace(file)}
	return f.read(p, nil)
}

// checkTargets prints one line per target and fails if any cannot be served.
func (u *ui) checkTargets(ctx context.Context, api *githubapi.Client, targets []config.Target, s config.Settings) error {
	polling := s.Dispatch == config.DispatchPolling
	var bad []string
	limited := false
	for _, t := range targets {
		err := api.CheckPrivate(ctx, t)
		is := new(githubapi.PublicError)
		public := errors.As(err, &is) && !is.Group && is.ID != 0 && is.ID == s.PublicID(t.String()) && !polling
		if errors.As(err, &is) && !is.Group && polling {
			err = &githubapi.PublicError{Target: t.String(), Polling: true}
		}
		if public || err == nil {
			err = api.CheckRunners(ctx, t)
		}
		if err != nil {
			u.fail("Repo", "%s\n%s", t, indent(err.Error()))
			bad = append(bad, t.String())
			continue
		}
		err = api.CheckActions(ctx, t)
		switch {
		case errors.Is(err, githubapi.ErrNoActions) && polling:
			u.fail("Repo", "%s: %v, which dispatch=polling needs", t, err)
			bad = append(bad, t.String())
			continue
		case errors.Is(err, githubapi.ErrNoActions):
			limited = true
		case err != nil:
			return err
		}
		if public {
			u.ok("Repo", "%s, public: strangers can send jobs", t)
			if note := api.ApprovalNote(ctx, t); note != "" {
				u.warn("Approval", "%s", note)
			}
			continue
		}
		u.ok("Repo", "%s", t)
	}
	if limited {
		u.warn("Permissions", "%v. Jobs run without it, but %s cannot notice jobs that GitHub leaves behind, nor use dispatch=polling. Add it to the token on GitHub when convenient", githubapi.ErrNoActions, app.Name)
	}
	if end := api.TokenExpires(); !end.IsZero() {
		u.ok("Token", "valid until %s", end.Local().Format("2 January 2006"))
	}
	if len(bad) > 0 {
		return fmt.Errorf("cannot serve %s; see above", strings.Join(bad, ", "))
	}
	return nil
}

func targetsOf(names []string) ([]config.Target, error) {
	var out []config.Target
	for _, n := range names {
		t, err := config.ParseTarget(n)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

func loginCmd(p config.Paths, u *ui) *cobra.Command {
	var f credentialFlags
	var updates bool
	cmd := &cobra.Command{
		Use:   "login",
		Short: "Renew or switch the GitHub credential",
		Long: `Renew or switch the GitHub credential: a token or a GitHub App.

The new credential is tried on every listed repo before it replaces the old one.
Running jobs are not interrupted.

With --updates, the credential is used only to download new versions, and needs only
"Contents: read" on the repo they come from. Without one, the usual credential is used.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := notRoot(); err != nil {
				return err
			}
			if updates {
				return u.loginUpdates(cmd, p, &f)
			}
			s, err := config.LoadOrDefault(p)
			if err != nil {
				return err
			}
			targets, err := targetsOf(s.Repos)
			if err != nil {
				return err
			}
			var c chosen
			if f.given() {
				c, err = f.read(p, cmd.InOrStdin())
			} else {
				c, err = u.askCredential(cmd.Context(), p, targets)
			}
			if err != nil {
				return err
			}
			api := githubapi.New(c.Credential)
			if len(targets) == 0 {
				if _, err := api.ListRepos(cmd.Context()); err != nil {
					return fmt.Errorf("the credential does not work, so it was not saved: %w", err)
				}
			}
			if err := u.checkTargets(cmd.Context(), api, targets, s); err != nil {
				return fmt.Errorf("the credential was not saved: %w", err)
			}
			if err := c.save(); err != nil {
				return err
			}
			u.ok("Credential", "saved (%s)", c.Kind())
			u.checkReleases(cmd.Context(), p)
			return nil
		},
	}
	f.register(cmd)
	cmd.Flags().BoolVar(&updates, "updates", false, "store a credential that is only for downloading updates")
	return cmd
}

func expiryNote(t time.Time) string {
	if left := time.Until(t); !t.IsZero() && left < 14*24*time.Hour {
		if left < 0 {
			return fmt.Sprintf("the GitHub token has expired; run `%s login`", app.Name)
		}
		return fmt.Sprintf("the GitHub token expires in %s; run `%s login`", plural(int(left.Hours()/24), "day"), app.Name)
	}
	return ""
}
