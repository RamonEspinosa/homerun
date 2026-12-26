package system

import (
	"encoding/xml"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/config"
)

func sample(t *testing.T) Install {
	bin := filepath.Join(t.TempDir(), "odd 100% name", app.Name)
	_ = os.MkdirAll(filepath.Dir(bin), 0o755)
	_ = os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755)
	return Install{User: "root", Home: "/home/x", Binary: bin, Paths: config.Paths{ConfigDir: "/home/x/a & b", StateDir: "/home/x/state"}}
}

func TestSystemdUnitIsValid(t *testing.T) {
	unit := sample(t).systemd()
	for _, want := range []string{"Restart=always", "KillMode=process", "WantedBy=multi-user.target", "User=root", "service\n"} {
		if !strings.Contains(unit, want) {
			t.Errorf("the unit lacks %q", want)
		}
	}
	verify, err := exec.LookPath("systemd-analyze")
	if err != nil {
		t.Skip("no systemd-analyze")
	}
	f := filepath.Join(t.TempDir(), app.Name+".service")
	_ = os.WriteFile(f, []byte(unit), 0o644)
	out, err := exec.Command(verify, "verify", "--man=no", f).CombinedOutput()
	if strings.Contains(string(out), app.Name) { // other units may have warnings of their own
		t.Errorf("systemd-analyze: %v: %s", err, out)
	}
}

func TestLaunchdPlistIsXML(t *testing.T) {
	d := xml.NewDecoder(strings.NewReader(sample(t).launchd()))
	for {
		if _, err := d.Token(); err == io.EOF {
			return
		} else if err != nil {
			t.Fatal(err)
		}
	}
}

func TestFoldersAreFoundInBothServiceFiles(t *testing.T) {
	in := sample(t)
	if got := folderIn(in.systemd(), app.Env("STATE_DIR")); got != in.Paths.StateDir {
		t.Errorf("systemd: %q", got)
	}
	if got := folderIn(in.launchd(), app.Env("STATE_DIR")); got != in.Paths.StateDir {
		t.Errorf("launchd: %q", got)
	}
}

func TestForgetToolsKeepsTheProgram(t *testing.T) {
	in := sample(t)
	in.Paths.StateDir = filepath.Join(t.TempDir(), "state")
	_ = os.MkdirAll(in.tools(), 0o700)
	for _, name := range []string{"firecracker", "jailer"} {
		_ = os.WriteFile(filepath.Join(in.tools(), name), nil, 0o700)
	}
	if err := in.ForgetTools(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(in.Paths.StateDir); err == nil {
		t.Error("the downloads are still there")
	}
	if _, err := os.Stat(in.Binary); err != nil {
		t.Error("the program is gone")
	}
}
