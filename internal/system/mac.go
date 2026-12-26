package system

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/tart"
)

// MinMacOS is the oldest macOS that Softnet, the network block, runs on.
const MinMacOS = 26

// Mac is what setup must know about a Mac's own settings. It only reads them.
type Mac struct {
	Version   int    // such as 26
	AutoLogin string // the user who is logged in after a restart, or ""
	FileVault bool
	Sleeps    bool // when nobody uses it
	Restarts  bool // by itself after a power cut
}

// ReadMac asks macOS's own tools. output runs one and returns what it printed.
func ReadMac(output func(name string, args ...string) (string, error)) (Mac, error) {
	var m Mac
	out, err := output("/usr/bin/sw_vers", "-productVersion")
	if err != nil {
		return m, err
	}
	major, _, _ := strings.Cut(strings.TrimSpace(out), ".")
	if m.Version, err = strconv.Atoi(major); err != nil {
		return m, fmt.Errorf("sw_vers printed %.40q, which is no version of macOS", out)
	}
	if out, err = output("/usr/bin/fdesetup", "status"); err != nil {
		return m, fmt.Errorf("whether FileVault is on cannot be seen: %w", err)
	}
	m.FileVault = strings.Contains(out, "FileVault is On")
	// It fails when nobody is set.
	if out, err = output("/usr/bin/defaults", "read", "/Library/Preferences/com.apple.loginwindow", "autoLoginUser"); err == nil {
		m.AutoLogin = strings.TrimSpace(out)
	}
	if out, err = output("/usr/bin/pmset", "-g"); err != nil {
		return m, err
	}
	for line := range strings.Lines(out) {
		if f := strings.Fields(line); len(f) >= 2 {
			switch f[0] {
			case "sleep":
				m.Sleeps = f[1] != "0"
			case "autorestart":
				m.Restarts = f[1] == "1"
			}
		}
	}
	return m, nil
}

// Output runs a program for ReadMac.
func Output(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).Output()
	return string(out), err
}

// stream runs a program that the person at the terminal should see.
func stream(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return nil
}

func brew() (string, error) {
	for _, path := range []string{"/opt/homebrew/bin/brew", "/usr/local/bin/brew"} {
		if _, err := os.Stat(path); err == nil {
			return path, nil
		}
	}
	return "", fmt.Errorf("Homebrew is missing, which installs Tart. Install it as https://brew.sh says, then run `%s setup` again", app.Name)
}

func tools() (tart.Tools, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return tart.FindTools(ctx)
}

const formulas = "openai/tools/tart openai/tools/softnet"

// toolsStep installs Tart and Softnet. Uninstall leaves them: the user may have
// had them before.
func toolsStep() Step {
	const left = "  leaves Tart and Softnet; to remove them, too: brew uninstall tart softnet\n"
	return Step{
		Name: "Tart", Why: "install Tart, which runs the job VMs, and Softnet, its network block, with Homebrew",
		Ready: func() bool { _, err := tools(); return err == nil },
		Preview: func() string {
			return "  run: brew trust --formula " + formulas + "\n  run: brew install " + formulas + ", or brew upgrade\n  run: brew pin softnet\n"
		},
		UndoPreview: func() string { return left },
		Do: func() error {
			brew, err := brew()
			if err != nil {
				return err
			}
			names := strings.Fields(formulas)
			// Newer versions of Homebrew ask for this; older ones do not know it.
			_ = exec.Command(brew, append([]string{"trust", "--formula"}, names...)...).Run()
			verb := "install"
			if _, err := tools(); err != nil && !errors.Is(err, tart.ErrNoTools) {
				verb = "upgrade" // too old
				_ = exec.Command(brew, "unpin", "softnet").Run()
			}
			if err := stream(brew, append([]string{verb}, names...)...); err != nil {
				return err
			}
			// An upgrade would take away the rights that the next step gives.
			if err := stream(brew, "pin", "softnet"); err != nil {
				return err
			}
			_, err = tools()
			return err
		},
	}
}

// rightsStep lets Softnet start as root, as its own documentation says to.
func rightsStep() Step {
	return Step{
		Name: "Network block", Why: "let Softnet start as root (with sudo), which it needs to filter what job VMs send",
		Ready: func() bool { t, err := tools(); return err == nil && tart.SoftnetReady(t.Softnet) == nil },
		Preview: func() string {
			return "  run: sudo chown root:wheel SOFTNET\n  run: sudo chmod u+s SOFTNET\n  SOFTNET is the program that Homebrew installed\n"
		},
		UndoPreview: func() string { return "" },
		Do: func() error {
			t, err := tools()
			if err != nil {
				return err
			}
			var quiet []string
			if tty, err := os.Open("/dev/tty"); err != nil {
				quiet = []string{"-n"} // nobody can type a password: fail instead of waiting
			} else {
				tty.Close()
			}
			// The mode last: changing the owner clears it.
			for _, args := range [][]string{{"/usr/sbin/chown", "root:wheel", t.Softnet}, {"/bin/chmod", "u+s", t.Softnet}} {
				if err := stream("/usr/bin/sudo", append(quiet, args...)...); err != nil {
					return err
				}
			}
			return tart.SoftnetReady(t.Softnet)
		},
	}
}
