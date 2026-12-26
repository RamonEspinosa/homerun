// Package cli is the command line. Commands read and write the settings files;
// a running service notices the changes by itself.
package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/system"
)

// Main runs the program and returns its exit code.
func Main() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	paths, err := config.DefaultPaths()
	if err == nil {
		err = root(paths, newUI()).ExecuteContext(ctx)
	}
	if err == nil {
		return 0
	}
	if !errors.Is(err, errSilent) {
		fmt.Fprintf(os.Stderr, "%s: %v\n", app.Name, err)
	}
	return 1
}

// errSilent fails a command whose output already says why.
var errSilent = errors.New("failed")

func root(p config.Paths, u *ui) *cobra.Command {
	cmd := &cobra.Command{
		Use:   app.Name,
		Short: "Run GitHub Actions jobs on your own machine",
		Long: app.Name + ` runs the GitHub Actions jobs of your private repos on this machine.
Every job gets a fresh virtual machine, which is deleted afterwards.

Start with:  ` + app.Name + ` setup`,
		Version:       app.Version,
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          cobra.NoArgs,
	}
	cmd.SetOut(u.out)
	cmd.AddCommand(
		setupCmd(p, u), repoCmd(p, u), sizeCmd(p, u), cacheCmd(p, u), loginCmd(p, u), configCmd(p, u), statusCmd(p, u), jobsCmd(p, u), pingCmd(p, u),
		testCmd(p, u), updateCmd(p, u), uninstallCmd(p, u), serviceCmd(p), systemCmd(u),
		aboutCmd(p, u), driveTestCmd(u),
	)
	return cmd
}

// installation describes this program for the boot service.
func installation(p config.Paths) (system.Install, error) {
	who, err := user.Current()
	if err != nil {
		return system.Install{}, err
	}
	uid, err := strconv.Atoi(who.Uid)
	if err != nil {
		return system.Install{}, err
	}
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	return system.Install{User: who.Username, Home: who.HomeDir, UID: uid, Binary: exe, Paths: p}, err
}

func notRoot() error {
	if os.Geteuid() == 0 {
		return fmt.Errorf("run this as your normal user, without sudo; %s asks for sudo itself when it needs it", app.Name)
	}
	return nil
}
