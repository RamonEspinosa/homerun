package system

import (
	"context"
	"io/fs"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
)

// WhenLinuxSleeps says when this machine goes to sleep on its own, such as "when
// its lid is closed". It is empty if that never happens, as on servers, and also
// if nothing here can tell. output runs a program without root and returns what
// it printed; files is the root folder. Nothing is changed.
func WhenLinuxSleeps(output func(name string, args ...string) (string, error), files fs.FS) []string {
	// Masked is how people turn sleep off for good. Without systemd nobody asks.
	if out, err := output("systemctl", "show", "--property=LoadState", "--value", "suspend.target"); err != nil || strings.TrimSpace(out) != "loaded" {
		return nil
	}
	logind := func(property string) string { // prints: s "suspend"
		out, _ := output("busctl", "get-property", "org.freedesktop.login1", "/org/freedesktop/login1", "org.freedesktop.login1.Manager", property)
		return strings.Trim(strings.TrimPrefix(strings.TrimSpace(out), "s "), `"`)
	}
	gnome := func(key string) string { // prints: 'suspend', or uint32 3600
		out, _ := output("gsettings", "get", "org.gnome.settings-daemon.plugins.power", key)
		return strings.Trim(strings.TrimPrefix(strings.TrimSpace(out), "uint32 "), "'")
	}
	// This part of GNOME acts on its settings. On other desktops they mean nothing.
	uses, _ := output("systemctl", "--user", "is-active", "org.gnome.SettingsDaemon.Power.service")
	idle := func(power string) bool {
		if strings.TrimSpace(uses) != "active" {
			return false
		}
		seconds, _ := strconv.Atoi(gnome("sleep-inactive-" + power + "-timeout"))
		return seconds > 0 && sleeps(gnome("sleep-inactive-"+power+"-type"))
	}

	var out []string
	if lids, _ := fs.Glob(files, "proc/acpi/button/lid/*"); len(lids) > 0 && sleeps(logind("HandleLidSwitch")) {
		out = append(out, "when its lid is closed")
	}
	switch {
	case sleeps(logind("IdleAction")) || idle("ac"):
		out = append(out, "when nobody uses it")
	case hasBattery(files) && idle("battery"):
		out = append(out, "when nobody uses it and it runs on battery")
	}
	return out
}

func sleeps(action string) bool {
	return slices.Contains([]string{"suspend", "hibernate", "hybrid-sleep", "suspend-then-hibernate", "sleep"}, action)
}

// hasBattery leaves out those of mice and keyboards.
func hasBattery(files fs.FS) bool {
	read := func(path string) string {
		raw, _ := fs.ReadFile(files, path)
		return strings.TrimSpace(string(raw))
	}
	all, _ := fs.ReadDir(files, "sys/class/power_supply")
	return slices.ContainsFunc(all, func(e fs.DirEntry) bool {
		dir := "sys/class/power_supply/" + e.Name()
		return read(dir+"/type") == "Battery" && read(dir+"/scope") != "Device"
	})
}

// Ask runs a program that only answers a question. One that hangs, such as for
// lack of a desktop, counts as no answer.
func Ask(name string, args ...string) (string, error) { return askFor(5*time.Second, name, args...) }

func askFor(limit time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = limit / 5 // a child of it can keep the output open
	out, err := cmd.Output()
	return string(out), err
}
