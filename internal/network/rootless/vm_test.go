//go:build vm && linux

package rootless

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RamonEspinosa/homerun/internal/firecracker"
	"github.com/RamonEspinosa/homerun/internal/image"
	"github.com/RamonEspinosa/homerun/internal/runner"
)

// These tests boot real VMs, one at a time, and run no job:
//
//	HOMERUN_IMAGE_DIR=... HOMERUN_TOOLS_DIR=... go test -tags vm -v ./internal/network/rootless

func backend(t *testing.T, change func(string) string) *firecracker.Backend {
	tools := os.Getenv("HOMERUN_TOOLS_DIR")
	dir := t.TempDir()
	n := New(filepath.Join(dir, "net"), func() (string, error) { return image.Tool(tools, "slirp4netns") }, []string{"o/r"})
	if change != nil {
		n.rules = func(blocked []string) string { return change(rules(blocked)) }
	}
	b := firecracker.New(firecracker.Options{
		Net: n, Dir: dir, KeepDiskMB: 3 << 10,
		Log: slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Files: func() (f firecracker.Files, err error) {
			if f.Image, err = image.Open(os.Getenv("HOMERUN_IMAGE_DIR")); err == nil {
				f.Firecracker, err = image.Tool(tools, "firecracker")
			}
			return f, err
		},
	})
	t.Cleanup(func() {
		b.Close()
		if left, _ := n.List(context.Background()); len(left) > 0 {
			t.Errorf("VMs left: %v", left)
		}
	})
	return b
}

func show(t *testing.T, p runner.Proof) {
	for name, group := range map[string][]runner.Probe{"internet": p.Internet, "host": p.Host, "home": p.Home, "tailscale": p.Tailscale, "ipv6": p.IPv6} {
		reached := 0
		for _, x := range group {
			if x.Reached {
				reached++
				if name != "internet" {
					t.Logf("reached: %s", x.Address)
				}
			}
		}
		t.Logf("%-9s %d of %d reached", name, reached, len(group))
	}
}

func TestProofPasses(t *testing.T) {
	b := backend(t, nil)
	p, err := b.ProveBlocked(t.Context())
	show(t, p)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Check(); err != nil {
		t.Fatal(err)
	}
}

// Without the rules, or with one part of them missing, the same proof must fail.
func TestProofNoticesMissingRules(t *testing.T) {
	const allowed = "ip daddr != @blocked accept"
	for name, change := range map[string]func(string) string{
		"no list of blocked addresses": func(s string) string { return strings.Replace(s, allowed, "accept", 1) },
		"no home network in the list":  func(s string) string { return strings.Replace(s, "192.168.0.0/16, ", "", 1) },
		"no input rule":                func(s string) string { return strings.Replace(s, `iifname "fc0" drop`, "", 1) },
	} {
		t.Run(name, func(t *testing.T) {
			b := backend(t, func(s string) string {
				out := change(s)
				if out == s {
					t.Error("the rules were not changed")
				}
				return out
			})
			p, err := b.ProveBlocked(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			show(t, p)
			if err := p.Check(); !errors.Is(err, runner.ErrExposed) {
				t.Errorf("the hole went unnoticed: %v", err)
			} else {
				t.Log("noticed, as it should be")
			}
		})
	}
}
