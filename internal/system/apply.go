package system

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"slices"
	"strconv"
	"syscall"
	"time"

	"github.com/RamonEspinosa/homerun/internal/app"
)

// Apply makes the system changes, as root. Between the network block and the
// boot service it calls prove, which must show in a VM that the block works.
//
// If anything fails, every step that this call was the first to install is taken
// back. A step that was there before stays: jobs may run behind it, and the
// service closes by itself when the block does not hold. done hears of each step.
func (in Install) Apply(ctx context.Context, prove func(context.Context) error, done func(Step)) error {
	network, service := in.networkStep(), in.serviceStep()
	var fresh []Step
	back := func(err error) error {
		if len(fresh) == 0 {
			return err
		}
		var failed error
		for _, s := range slices.Backward(fresh) {
			failed = errors.Join(failed, s.Undo())
		}
		if failed != nil {
			return errors.Join(err, fmt.Errorf("taking the changes back failed, too. To try again, run: sudo %s system remove. The reason: %w", in.Binary, failed))
		}
		return fmt.Errorf("%w. Every change to the system was taken back", err)
	}
	step := func(s Step, installed bool) error {
		if !s.Ready() {
			if !installed {
				fresh = append(fresh, s) // also if it fails half-way
			}
			if err := s.Do(); err != nil {
				return fmt.Errorf("%s: %w", s.Name, err)
			}
		}
		done(s)
		return ctx.Err()
	}
	if err := step(network, in.networkInstalled()); err != nil {
		return back(err)
	}
	if err := prove(ctx); err != nil {
		return back(err)
	}
	if err := step(service, in.serviceInstalled()); err != nil {
		return back(err)
	}
	return nil
}

// AsUser returns a command that runs this program as the user who ran setup,
// without root's rights or environment.
func (in Install) AsUser(ctx context.Context, args ...string) (*exec.Cmd, error) {
	who, err := user.LookupId(strconv.Itoa(in.UID))
	if err != nil {
		return nil, err
	}
	gid, err := strconv.Atoi(who.Gid)
	if err != nil {
		return nil, err
	}
	if in.UID <= 0 || gid <= 0 {
		return nil, errors.New("the user must not be root")
	}
	cmd := exec.CommandContext(ctx, in.Binary, args...)
	cmd.Dir = "/"
	cmd.Env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "HOME=" + in.Home, "USER=" + in.User,
		app.Env("CONFIG_DIR") + "=" + in.Paths.ConfigDir, app.Env("STATE_DIR") + "=" + in.Paths.StateDir}
	for _, name := range []string{"TERM", "NO_COLOR"} {
		if v, ok := os.LookupEnv(name); ok {
			cmd.Env = append(cmd.Env, name+"="+v)
		}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(in.UID), Gid: uint32(gid)}}
	// It has a VM to end first.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 90 * time.Second
	return cmd, nil
}
