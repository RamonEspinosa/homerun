package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"syscall"

	"charm.land/huh/v2"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/backend"
	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/system"
	"github.com/RamonEspinosa/homerun/internal/tart"
)

// installMac is setup's part that only a Mac needs. It returns nil only if the
// test in a VM passed and the service runs.
func (u *ui) installMac(ctx context.Context, p config.Paths, s *config.Settings, refresh bool) error {
	u.warn("Mac", "support for Macs has not been tried on a real one yet; see docs/first-mac-run.md")
	if runtime.GOARCH != "arm64" {
		return errors.New("job VMs need a Mac with Apple silicon (M1 or later)")
	}
	host, err := system.ReadMac(system.Output)
	if err != nil {
		return err
	}
	if host.Version < system.MinMacOS {
		return fmt.Errorf("this Mac has macOS %d; Softnet, which keeps jobs away from the home network, needs %d or later. Update macOS first", host.Version, system.MinMacOS)
	}
	b := tart.New(tart.Options{Dir: backend.TartDir(p), Notice: u.notice})
	if err := u.askMacJobs(b, s.Mac); err != nil {
		return err
	}
	if err := u.askLogin(host, s.Mac); err != nil {
		return err
	}
	if err := config.Save(p, *s); err != nil {
		return err
	}
	u.macAdvice(host, s.Mac)

	in, err := installation(p)
	if err != nil {
		return err
	}
	steps := in.Steps()
	last := len(steps) - 1 // the service, which waits for the test
	for _, step := range steps[:last] {
		if !step.Ready() {
			u.say("  Next: %s", step.Why)
		}
	}
	if err := u.apply(steps[:last]); err != nil {
		return err
	}
	if err := u.macImages(ctx, b, s.Mac, host.Version, refresh); err != nil {
		return err
	}
	u.testing()
	if err := checkVM(ctx, p, u, *s); err != nil {
		return err
	}
	return u.apply(steps[last:])
}

// askMacJobs asks once whether macOS jobs are worth their large image.
func (u *ui) askMacJobs(b *tart.Backend, m *config.Mac) error {
	if _, err := b.Image(tart.MacOS); err == nil || m.Image != config.ImageAuto || !u.interactive {
		return nil
	}
	return ask(huh.NewSelect[string]().Title("Which jobs should this Mac run?").
		Description("macOS and iOS jobs need an image with Xcode: a download of about 70 GB, which\ntakes hours, and 160 GB of free disk. Linux jobs need about 25 GB.").
		Options(huh.NewOption("macOS, iOS and Linux jobs", config.ImageAuto), huh.NewOption("Linux jobs only", config.ImageOff)).
		Value(&m.Image))
}

const loginText = `Job VMs run only while you are logged in to this Mac, because macOS keeps their
keys in your login keychain. After a restart or a power cut there are two ways:

Automatic login: the Mac logs in by itself, and jobs go on without you. FileVault,
  the encryption of the disk, must be off for this. Whoever takes the Mac away can
  then read everything on it, and whoever is in front of it can use it.
Manual login: FileVault can stay on, so a stolen Mac gives nothing away. Jobs wait
  after each restart until you log in on its screen.`

// askLogin explains the choice and notes it. It never changes the Mac: both
// settings are the user's own, and protect more than this program.
func (u *ui) askLogin(host system.Mac, m *config.Mac) error {
	if m.Login != "" {
		return nil
	}
	if !u.interactive {
		u.warn("Login", "not decided; add --login automatic or --login manual. Until then: manual")
		return nil
	}
	u.say("")
	u.say("%s", loginText)
	u.say("")
	m.Login = config.LoginManual
	if host.AutoLogin != "" {
		m.Login = config.LoginAutomatic
	}
	return ask(huh.NewSelect[string]().Title("What should happen after a restart?").
		Description("This only notes your choice and says what to set. Nothing on the Mac is changed.").
		Options(huh.NewOption("Automatic login, without FileVault", config.LoginAutomatic), huh.NewOption("I log in myself", config.LoginManual)).
		Value(&m.Login))
}

// macAdvice compares the Mac's own settings with what the user wants.
func (u *ui) macAdvice(host system.Mac, m *config.Mac) {
	switch {
	case m.Login == config.LoginAutomatic && host.AutoLogin != "":
		u.ok("Login", "this Mac logs in as %s by itself", host.AutoLogin)
	case m.Login == config.LoginAutomatic && host.FileVault:
		u.warn("Login", "automatic login needs FileVault off. If you accept that anyone with this Mac can\n    then read its disk: System Settings > Privacy & Security > FileVault, and when\n    that is done, Users & Groups > Automatically log in as")
	case m.Login == config.LoginAutomatic:
		u.warn("Login", "automatic login is off: System Settings > Users & Groups > Automatically log in as")
	case host.AutoLogin != "":
		u.warn("Login", "you chose to log in yourself, but this Mac logs in as %s by itself", host.AutoLogin)
	default:
		u.ok("Login", "after a restart, jobs wait until you log in")
	}
	if host.Sleeps {
		u.warn("Sleep", "this Mac goes to sleep, and jobs stop while it does. To keep it awake: sudo pmset -a sleep 0")
	} else {
		u.ok("Sleep", "this Mac stays awake")
	}
	if !host.Restarts {
		u.warn("Power", "after a power cut this Mac stays off. To change that: sudo pmset -a autorestart 1")
	}
}

// macImages prepares the images that are missing, that come from another source
// than the settings say, or all with refresh.
func (u *ui) macImages(ctx context.Context, b *tart.Backend, m *config.Mac, version int, refresh bool) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	for _, k := range tart.Kinds {
		source := tart.Source(k, m, version)
		if source == "" {
			u.ok("VM image", "none for %s jobs, as chosen; to change that: %s setup --set macos_image=auto", k, app.Name)
			continue
		}
		have, err := b.Image(k)
		if err != nil && !errors.Is(err, tart.ErrNoImage) {
			return err
		}
		if err != nil || have.Source != source || refresh {
			u.say("  Preparing the image for %s jobs from %s. Leave this running.", k, source)
			if err := b.Prepare(ctx, k, source, os.Stdout); err != nil {
				return err
			}
			if have, err = b.Image(k); err != nil {
				return err
			}
		}
		u.ok("VM image", "for %s jobs: GitHub's runner %s, prepared on %s", k, have.Runner, have.Created.Format("2 January 2006"))
	}
	return nil
}
