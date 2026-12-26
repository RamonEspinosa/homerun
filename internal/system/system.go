// Package system is everything outside the user's own files: the boot service
// and the network block. On Linux it runs as root, once, from setup.
package system

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/network/block"
)

// Install describes the installation to set up at system level.
type Install struct {
	User   string // who the service runs as
	Home   string
	UID    int
	Binary string
	Paths  config.Paths
}

// Step is one change to the system.
type Step struct {
	Name string
	Why  string
	// Ready reports that nothing needs to be done.
	Ready func() bool
	Do    func() error
	// Undo reverses the step for uninstall.
	Undo func() error
	// Preview and UndoPreview say exactly what Do and Undo would change now.
	Preview, UndoPreview func() string
	// Prove marks the step that must be tested in a VM before the next one.
	Prove bool
	// Missing marks a step this version cannot do yet, and says what follows.
	Missing string
}

// Steps lists the system changes in order. The VM image and Firecracker's
// download need no root, so setup does them before.
func (in Install) Steps() []Step {
	network := in.networkStep()
	switch runtime.GOOS {
	case "linux":
	case "darwin":
		return []Step{toolsStep(), rightsStep(), in.serviceStep()}
	default:
		network = Step{Name: "Network block", Missing: "not built yet, so jobs stay off"}
	}
	return []Step{
		network,
		in.serviceStep(),
	}
}

// Pending reports whether there is something to do.
func (in Install) Pending() bool {
	for _, s := range in.Steps() {
		if s.Missing == "" && !s.Ready() {
			return true
		}
	}
	return false
}

func (in Install) serviceStep() Step {
	path, content := in.ServiceFile()
	unit := app.Name + ".service"
	return Step{
		Preview: func() string {
			if runtime.GOOS == "darwin" {
				return "  write " + path + " and start it with launchctl\n"
			}
			return preview([]change{textFile(path, content), {done: in.active, do: nil},
				command("systemctl", "daemon-reload"), command("systemctl", "enable", unit), command("systemctl", "restart", unit)})
		},
		UndoPreview: func() string {
			if !in.serviceInstalled() {
				return ""
			}
			return "  stop the service " + app.Name + " and delete " + path + "\n"
		},
		Name: "Boot service",
		Why:  "start " + app.Name + " whenever this machine starts",
		Ready: func() bool {
			raw, err := os.ReadFile(path)
			return err == nil && string(raw) == content && in.active()
		},
		Do: func() error {
			if runtime.GOOS == "linux" {
				if _, err := os.Stat("/run/systemd/system"); err != nil {
					return errors.New("this Linux does not use systemd, which the boot service needs")
				}
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				return err
			}
			if runtime.GOOS == "darwin" {
				_ = run("launchctl", "bootout", in.launchdID()) // an older one
				err := run("launchctl", "bootstrap", fmt.Sprintf("gui/%d", in.UID), path)
				for try := 0; err != nil && try < 15; try++ { // refused until the older one has ended
					time.Sleep(time.Second)
					err = run("launchctl", "bootstrap", fmt.Sprintf("gui/%d", in.UID), path)
				}
				return err
			}
			return errors.Join(
				run("systemctl", "daemon-reload"),
				run("systemctl", "enable", unit),
				run("systemctl", "restart", unit),
			)
		},
		Undo: func() error {
			if !in.serviceInstalled() {
				return nil
			}
			stop := func() error { return run("systemctl", "disable", "--now", unit) }
			if runtime.GOOS == "darwin" {
				stop = func() error {
					if !in.active() {
						return nil
					}
					return run("launchctl", "bootout", in.launchdID())
				}
			}
			if err := stop(); err != nil {
				return err
			}
			if err := os.Remove(path); err != nil {
				return err
			}
			if runtime.GOOS == "linux" {
				return run("systemctl", "daemon-reload")
			}
			return nil
		},
	}
}

// Installed reports whether there is anything to remove from the system.
func (in Install) Installed() bool {
	return in.serviceInstalled() || runtime.GOOS == "linux" && in.networkInstalled()
}

func (in Install) serviceInstalled() bool {
	path, _ := in.ServiceFile()
	_, err := os.Stat(path)
	return err == nil
}

// Others reports that the boot service is that of an installation with other
// folders. Then the network block is, too. A damaged file names no folders, and
// must not keep this installation from being removed.
func (in Install) Others() bool {
	path, content := in.ServiceFile()
	raw, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	for _, name := range []string{app.Env("CONFIG_DIR"), app.Env("STATE_DIR")} {
		theirs, ours := folderIn(string(raw), name), folderIn(content, name)
		if theirs != "" && theirs != ours && !sameFolder(theirs, ours) {
			return true
		}
	}
	return false
}

// folderIn finds the value of an environment variable in a boot service's file,
// as it is written there.
func folderIn(text, name string) string {
	for line := range strings.Lines(text) {
		_, v, ok := strings.Cut(strings.TrimSpace(line), name)
		if !ok {
			continue
		}
		if x, ok := strings.CutPrefix(v, "="); ok { // systemd
			return strings.TrimSuffix(x, `"`)
		}
		if x, ok := strings.CutPrefix(v, "</key><string>"); ok { // launchd
			return strings.TrimSuffix(x, "</string>")
		}
	}
	return ""
}

// sameFolder also knows a folder by another path, as through a link.
func sameFolder(a, b string) bool {
	x, err := os.Stat(a)
	if err != nil {
		return false
	}
	y, err := os.Stat(b)
	return err == nil && os.SameFile(x, y)
}

func (in Install) active() bool {
	if runtime.GOOS == "darwin" {
		return exec.Command("launchctl", "print", in.launchdID()).Run() == nil
	}
	return exec.Command("systemctl", "is-active", "--quiet", app.Name+".service").Run() == nil
}

func (in Install) launchdID() string { return fmt.Sprintf("gui/%d/%s", in.UID, app.Name) }

func run(name string, args ...string) error {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// ServiceFile returns the boot service's path and content for this system.
func (in Install) ServiceFile() (path, content string) {
	if runtime.GOOS == "darwin" {
		return filepath.Join(in.Home, "Library/LaunchAgents", app.Name+".plist"), in.launchd()
	}
	return "/etc/systemd/system/" + app.Name + ".service", in.systemd()
}

// systemd's unit. KillMode=process leaves the job VMs running when the service
// restarts. The service exits by itself after an update, so it must always be
// started again.
func (in Install) systemd() string {
	quote := func(s string) string {
		return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`).Replace(s) + `"`
	}
	return fmt.Sprintf(`[Unit]
Description=%s: GitHub Actions jobs on this machine
Wants=network-online.target
After=network-online.target %s

[Service]
User=%s
Environment=%s
Environment=%s
ExecStart=%s service
Restart=always
RestartSec=5
KillMode=process
UMask=0077

[Install]
WantedBy=multi-user.target
`, app.Name, block.NetUnit, in.User,
		quote(app.Env("CONFIG_DIR")+"="+in.Paths.ConfigDir), quote(app.Env("STATE_DIR")+"="+in.Paths.StateDir),
		strings.ReplaceAll(quote(in.Binary), "$", "$$")) // only ExecStart expands $
}

// launchd's agent runs in the user's login session, which Mac VMs need.
func (in Install) launchd() string {
	x := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>%s</string>
  <key>ProgramArguments</key><array><string>%s</string><string>service</string></array>
  <key>EnvironmentVariables</key><dict>
    <key>%s</key><string>%s</string>
    <key>%s</key><string>%s</string>
  </dict>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>AbandonProcessGroup</key><true/>
  <key>ProcessType</key><string>Interactive</string>
  <key>StandardErrorPath</key><string>%s</string>
</dict>
</plist>
`, app.Name, x(in.Binary), app.Env("CONFIG_DIR"), x(in.Paths.ConfigDir), app.Env("STATE_DIR"), x(in.Paths.StateDir),
		x(in.Paths.LogFile()))
}
