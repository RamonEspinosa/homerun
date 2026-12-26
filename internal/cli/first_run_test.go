package cli

import (
	"errors"
	"runtime"
	"strings"
	"testing"
)

func TestMistypedCommandFails(t *testing.T) {
	m := fresh(t)
	for args, hint := range map[string]string{
		"statsu":       "status",
		"nonsense":     "unknown command",
		"repo ad x/y":  "did you mean add?",
		"cache cler":   "did you mean clear?",
		"size sett":    "did you mean set?",
		"ping of":      "did you mean off?",
		"system remov": "did you mean remove?",
		"cache zzz":    "homerun cache --help",
	} {
		out, err := m.run("", strings.Fields(args)...)
		if err == nil {
			t.Errorf("%q passed", args)
		}
		m.want(out, hint)
	}
	for _, args := range []string{"", "repo", "cache", "repo --help"} {
		if out, err := m.run("", strings.Fields(args)...); err != nil || !strings.Contains(out, "Usage:") {
			t.Errorf("%q: %v\n%s", args, err, out)
		}
	}
}

func TestSetupChecksTheMachineFirst(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only Linux needs KVM")
	}
	m := fresh(t)
	old := suits
	suits = func() error { return errors.New("no KVM here") }
	t.Cleanup(func() { suits = old })
	// Without a credential: the machine is what it must complain about.
	out, err := m.run("", "setup")
	if err == nil {
		t.Error("passed")
	}
	m.want(out, "no KVM here")
	if strings.Contains(out, "credential") {
		t.Errorf("asked for a credential first:\n%s", out)
	}
	// That needs no KVM.
	out, _ = m.run("", "setup", "--no-system")
	m.want(out, "--token-file")
}

func TestAddedRepoSaysHowToSendJobs(t *testing.T) {
	m := fresh(t)
	_, _ = m.run("", "setup", "--no-system", "--token-file", m.file, "--repo", "o/private", "--set", "label=mine")
	const command = "gh variable set CI_RUNNER --body mine -R o/second"
	out, err := m.run("", "repo", "add", "o/second")
	if err != nil {
		t.Fatal(out)
	}
	m.want(out, command)
	if out, _ = m.run("", "repo", "add", "o/second"); strings.Contains(out, command) {
		t.Errorf("repeated for a repo that was there:\n%s", out)
	}
}
