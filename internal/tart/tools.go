package tart

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/network"
)

// The oldest versions this package may use. Softnet's "@host" rule came with 0.25.
const (
	MinTart    = "2.43.0"
	MinSoftnet = "0.26.0"
)

// Tools are the programs that Homebrew installed.
type Tools struct {
	Tart    string
	Softnet string // with links resolved, because the owner and mode matter
}

// ErrNoTools means that Tart or Softnet is not installed.
var ErrNoTools = errors.New("Tart is not installed")

// brewDirs is where Homebrew puts programs. launchd's PATH does not have them.
var brewDirs = []string{"/opt/homebrew/bin", "/usr/local/bin"}

// FindTools looks for Tart and Softnet and checks their versions.
func FindTools(ctx context.Context) (Tools, error) { return findTools(ctx, brewDirs) }

func findTools(ctx context.Context, dirs []string) (t Tools, err error) {
	if t.Tart, err = find(ctx, dirs, "tart", MinTart); err != nil {
		return t, err
	}
	t.Softnet, err = find(ctx, dirs, "softnet", MinSoftnet)
	return t, err
}

func find(ctx context.Context, dirs []string, name, oldest string) (string, error) {
	for _, dir := range dirs {
		path, err := filepath.EvalSymlinks(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		out, err := exec.CommandContext(ctx, path, "--version").Output()
		if err != nil {
			return "", fmt.Errorf("%s does not start: %w", path, err)
		}
		have := version(string(out))
		if have == "" {
			return "", fmt.Errorf("%s --version printed %.60q, which has no version", path, out)
		}
		if older(have, oldest) {
			return "", fmt.Errorf("%s is version %s, and %s is needed; run: brew upgrade %s", name, have, oldest, name)
		}
		return path, nil
	}
	return "", fmt.Errorf("%w: there is no %s in %s. Run `%s setup`", ErrNoTools, name, strings.Join(dirs, " or "), app.Name)
}

var versionRE = regexp.MustCompile(`\d+\.\d+\.\d+`)

func version(s string) string { return versionRE.FindString(s) }

func older(a, b string) bool {
	x, y := strings.Split(a, "."), strings.Split(b, ".")
	for i := range y {
		m, _ := strconv.Atoi(x[i])
		n, _ := strconv.Atoi(y[i])
		if m != n {
			return m < n
		}
	}
	return false
}

// SoftnetReady reports why Softnet could not filter a VM's traffic. It needs
// root's rights to do so, and drops them once it runs. Without them Tart would
// ask for a password, which nobody can type.
func SoftnetReady(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != 0 || info.Mode()&os.ModeSetuid == 0 {
		return fmt.Errorf("Softnet, which keeps VMs away from the home network, does not have the rights for it. An update by Homebrew takes them away. Run `%s setup`", app.Name)
	}
	return nil
}

// networkArgs is the network block, and the only place that makes one: every VM
// starts with it, the one of the check too. Softnet drops IPv6 and everything
// but IPv4 and ARP by itself. A blocked range wins over what Softnet allows by
// default, which is the public internet and the gateway, "@host". own are this
// Mac's addresses and the public one, and routes the networks that it has a route
// to: a home network can have public addresses, and so can one behind a VPN.
func networkArgs(own []netip.Addr, routes []netip.Prefix) []string {
	rules := []string{"@host"}
	for _, p := range network.Forbidden {
		rules = append(rules, p.String())
	}
	for _, a := range own {
		if a.Is4() {
			routes = append(slices.Clip(routes), netip.PrefixFrom(a, 32))
		}
	}
	for _, p := range routes {
		if p = p.Masked(); !forbidden(p) && !slices.Contains(rules, p.String()) {
			rules = append(rules, p.String())
		}
	}
	return []string{"--net-softnet", "--net-softnet-block=" + strings.Join(rules, ",")}
}

// forbidden reports whether all of p is on the list for every network.
func forbidden(p netip.Prefix) bool {
	return slices.ContainsFunc(network.Forbidden, func(f netip.Prefix) bool { return f.Bits() <= p.Bits() && f.Contains(p.Addr()) })
}

// command prepares a call of tart with our own storage folder. Its environment
// holds nothing else of ours.
func (b *Backend) command(ctx context.Context, t Tools, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, t.Tart, args...)
	cmd.Dir = b.o.Dir
	cmd.Env = []string{
		"HOME=" + os.Getenv("HOME"), "USER=" + os.Getenv("USER"), "TMPDIR=" + os.TempDir(),
		"PATH=" + filepath.Dir(t.Softnet) + ":/usr/bin:/bin:/usr/sbin:/sbin",
		"TART_HOME=" + b.home(),
		"TART_NO_AUTO_PRUNE=1", // it would delete images that jobs still need
	}
	return cmd
}

// tart runs a short command and returns what it printed. An error has Tart's
// own words.
func (b *Backend) tart(ctx context.Context, args ...string) (string, error) {
	t, err := b.o.Tools(ctx)
	if err != nil {
		return "", err
	}
	return output(b.command(ctx, t, args...), "tart "+args[0])
}

func output(cmd *exec.Cmd, what string) (string, error) {
	var out, errs limited
	cmd.Stdout, cmd.Stderr = &out, &errs
	if err := cmd.Run(); err != nil {
		return out.String(), &tartError{what, err, strings.TrimSpace(errs.String())}
	}
	return out.String(), nil
}

type tartError struct {
	what string
	err  error
	said string
}

func (e *tartError) Error() string {
	return strings.TrimSuffix(fmt.Sprintf("%s: %v: %s", e.what, e.err, e.said), ": ")
}
func (e *tartError) Unwrap() error { return e.err }

// limited keeps the first megabyte: a guest decides how much it prints.
type limited struct{ b bytes.Buffer }

func (l *limited) Write(p []byte) (int, error) {
	if room := 1<<20 - l.b.Len(); room > 0 {
		l.b.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

func (l *limited) String() string { return l.b.String() }
