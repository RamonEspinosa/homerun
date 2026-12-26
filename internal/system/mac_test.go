package system

import (
	"errors"
	"strings"
	"testing"
)

// The formats are those of macOS's tools; docs/first-mac-run.md has them checked
// on a real Mac.
func answers(vault, user, sleep, restart string) func(string, ...string) (string, error) {
	return func(name string, args ...string) (string, error) {
		switch name {
		case "/usr/bin/sw_vers":
			return "26.2\n", nil
		case "/usr/bin/fdesetup":
			return "FileVault is " + vault + ".\n", nil
		case "/usr/bin/defaults":
			if user == "" {
				return "", errors.New("exit status 1") // the pair does not exist
			}
			return user + "\n", nil
		case "/usr/bin/pmset":
			return "System-wide power settings:\nCurrently in use:\n standby              0\n sleep                " + sleep +
				"\n autorestart          " + restart + "\n displaysleep         10\n disksleep            10\n", nil
		}
		return "", errors.New(name)
	}
}

func TestReadMac(t *testing.T) {
	m, err := ReadMac(answers("On", "", "1 (sleep prevented by powerd)", "0"))
	if want := (Mac{Version: 26, FileVault: true, Sleeps: true}); err != nil || m != want {
		t.Errorf("%+v, %v", m, err)
	}
	m, err = ReadMac(answers("Off", "ci", "0", "1"))
	if want := (Mac{Version: 26, AutoLogin: "ci", Restarts: true}); err != nil || m != want {
		t.Errorf("%+v, %v", m, err)
	}
	if _, err := ReadMac(func(string, ...string) (string, error) { return "", errors.New("no") }); err == nil {
		t.Error("nothing could be read, and that was no error")
	}
}

func TestMacStepsSayWhatTheyDo(t *testing.T) {
	for _, s := range []Step{toolsStep(), rightsStep()} {
		if s.Ready() {
			t.Skip("this machine has Tart")
		}
		if s.Undo != nil || s.Preview() == "" || s.Why == "" {
			t.Errorf("%s: %+v", s.Name, s)
		}
	}
	if err := toolsStep().Do(); err == nil || !strings.Contains(err.Error(), "brew.sh") {
		t.Errorf("without Homebrew: %v", err)
	}
}
