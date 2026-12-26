//go:build linux

package root

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RamonEspinosa/homerun/internal/network/block"
)

// Everything here must be refused before any command runs.
func TestBadRequestsAreRefused(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // so that a mistake runs nothing
	for _, q := range []string{
		``, `{`, `[]`, `{"do":""}`, `{"do":"exec"}`, `{"do":"start"}`,
		`{"do":"start","slot":1,"id":"a","memory_mb":1024,"seconds":60,"path":"/etc/shadow"}`,
		`{"do":"start","slot":0,"id":"a","memory_mb":1024,"seconds":60}`,
		`{"do":"start","slot":33,"id":"a","memory_mb":1024,"seconds":60}`,
		`{"do":"start","slot":1,"id":"../../etc","memory_mb":1024,"seconds":60}`,
		`{"do":"start","slot":1,"id":"--property=User=root","memory_mb":1024,"seconds":60}`,
		`{"do":"start","slot":1,"id":"a\nb","memory_mb":1024,"seconds":60}`,
		`{"do":"start","slot":1,"id":"a","memory_mb":1,"seconds":60}`,
		`{"do":"start","slot":1,"id":"a","memory_mb":1024,"seconds":0}`,
		`{"do":"start","slot":1,"id":"a","memory_mb":1024,"seconds":60,"console_bytes":-1}`,
		`{"do":"start","slot":1,"id":"a","memory_mb":1024,"seconds":60,"console_bytes":99999999999}`,
		`{"do":"stop"}`, `{"do":"stop","slot":-1}`,
		`{"do":"public"}`, `{"do":"public","address":"1.2.3.4; drop"}`, `{"do":"public","address":"::1"}`,
		`{"do":"public","address":"0.0.0.0"}`, `{"do":"public","address":"45.0.0.0/8"}`,
		`{"do":"stop","slot":1` + strings.Repeat(" ", 5000) + `}`,
	} {
		var out strings.Builder
		if err := Serve(strings.NewReader(q), &out); err == nil {
			t.Errorf("accepted: %.100s", q)
		} else if strings.Contains(err.Error(), "executable file") {
			t.Errorf("got as far as a command: %.100s", q)
		}
		if strings.Contains(out.String(), `"error":""`) {
			t.Errorf("reported success: %.100s", q)
		}
	}
}

// systemd cannot be asked to run the unit here, but it can check the settings.
func TestSystemdKnowsTheSettings(t *testing.T) {
	analyze, err := exec.LookPath("systemd-analyze")
	if err != nil {
		t.Skip("no systemd-analyze")
	}
	args, err := startArgs(block.Request{Do: "start", Slot: 1, ID: "a", MemoryMB: 3072, Seconds: 60, ConsoleBytes: 1})
	if err != nil {
		t.Fatal(err)
	}
	stopPost := ""
	unit, service := "[Unit]\n", "[Service]\nType=notify\nExecStart=/bin/true\n"
	for _, a := range args {
		p, ok := strings.CutPrefix(a, "--property=")
		switch {
		case !ok:
		case strings.HasPrefix(p, "Requires="): // is not installed here
		case strings.HasPrefix(p, "After="):
			unit += p + "\n"
		case strings.HasPrefix(p, "ExecStopPost="):
			stopPost = p
			service += "ExecStopPost=/bin/true vm-ended 1\n" // the helper is not there
		default:
			service += p + "\n"
		}
	}
	if stopPost != "ExecStopPost="+block.Helper+" vm-ended 1" {
		t.Errorf("after the VM: %q", stopPost)
	}
	f := filepath.Join(t.TempDir(), "homerun-vm-1.service")
	if err := os.WriteFile(f, []byte(unit+service), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(analyze, "verify", "--man=no", f).CombinedOutput()
	if strings.Contains(string(out), "homerun-vm-1") {
		t.Errorf("%v: %s", err, out)
	}
}

func TestWhyAVMWasKilled(t *testing.T) {
	for events, want := range map[string]string{
		"": "",
		"low 0\nhigh 4132\nmax 0\noom 0\noom_kill 0\noom_group_kill 0\n": "",
		"low 0\nhigh 9\nmax 70\noom 1\noom_kill 1\noom_group_kill 0\n":   "its memory limit",
		"low 0\nhigh 0\nmax 0\noom 0\noom_kill 1\noom_group_kill 0\n":    "this machine ran out",
	} {
		if got := outOfMemory(events); (got == "") != (want == "") || !strings.Contains(got, want) {
			t.Errorf("%q: %q", events, got)
		}
	}
}
