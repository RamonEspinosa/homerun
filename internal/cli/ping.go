package cli

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"charm.land/huh/v2"
	"github.com/spf13/cobra"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/secret"
	"github.com/RamonEspinosa/homerun/internal/service"
)

func pingCmd(p config.Paths, u *ui) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ping",
		Short: "Let a monitoring service alert you when this machine takes no jobs",
		Long: `Call a URL of a monitoring service of your choice every 5 minutes, but only while this
machine can take jobs. The service can then alert you when the calls stop. This is off
until you set a URL. Without a command, say whether it is on.

A call is a plain GET request without any names or details. If it fails, jobs go on.`,
		Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			url, err := config.PingURL(p)
			switch {
			case err != nil:
				return fmt.Errorf("the stored URL cannot be used: %w. Run `%s ping set` again", err, app.Name)
			case url.Empty():
				u.say("off; turn it on with `%s ping set`", app.Name)
			default:
				u.say("on; `%s status` shows whether the last one worked", app.Name)
			}
			return nil
		},
	}
	var stdin bool
	set := &cobra.Command{
		Use:   "set",
		Short: "Turn pings on, or change their URL",
		Long:  "Ask for the URL and store it, readable only by you. It is treated as a secret and never\nshown again, so it is no argument either: those stay in your shell's history.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if _, err := load(p); err != nil {
				return err
			}
			var text string
			if stdin {
				raw, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 64<<10))
				if err != nil {
					return err
				}
				text = string(raw)
			} else if !u.interactive {
				return errors.New("no URL given; add --url-stdin")
			} else if err := ask(huh.NewInput().Title("Ping URL").Description("From your monitoring service. It is not shown, and is stored only on this machine.").
				EchoMode(huh.EchoModeNone).Value(&text).
				Validate(func(s string) error { _, err := config.ParsePingURL(s); return err })); err != nil {
				return err
			}
			url, err := config.ParsePingURL(text)
			if err != nil {
				return fmt.Errorf("nothing was changed: %w", err)
			}
			if err := config.SavePingURL(p, url); err != nil {
				return err
			}
			u.ok("Ping", "on. In a minute, `%s status` shows whether it works", app.Name)
			if strings.HasPrefix(strings.ToLower(url.Reveal()), "http:") {
				u.warn("Ping", "the URL starts with http://, so others on the way can read it. Use https:// if the service has it")
			}
			return nil
		},
	}
	set.Flags().BoolVar(&stdin, "url-stdin", false, "read the URL from standard input")
	cmd.AddCommand(set, &cobra.Command{
		Use:   "off",
		Short: "Turn pings off and delete the URL",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			if err := config.SavePingURL(p, secret.Value{}); err != nil {
				return err
			}
			u.ok("Ping", "off. Also pause or delete the check at the monitoring service, or it alerts you")
			return nil
		},
	})
	return cmd
}

func printPing(u *ui, st service.Status) {
	x := st.Ping
	if x == nil {
		return
	}
	last := "none was sent yet"
	if !x.At.IsZero() {
		last = fmt.Sprintf("the last one, %s ago, worked", time.Since(x.At).Round(time.Second))
	}
	if x.Problem != "" {
		last = "failed: " + x.Problem
		if !x.At.IsZero() {
			last = fmt.Sprintf("the last one, %s ago, failed: %s", time.Since(x.At).Round(time.Second), x.Problem)
		}
	}
	switch {
	case st.HoldsPings():
		u.warn("Ping", "held back while this machine cannot take jobs; %s", last)
	case x.Problem != "":
		u.warn("Ping", "%s", last)
	default:
		u.ok("Ping", "%s", last)
	}
}
