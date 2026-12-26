//go:build linux

package firecracker

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
)

func TestTestJobNeedsItsLastLine(t *testing.T) {
	if out, err := exec.Command("bash", "-n", "testjob.sh").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for name, x := range map[string]struct {
		output string // TOKEN stands for the right one
		ok     bool
	}{
		"passed":        {"== internet\npassed TOKEN\n", true},
		"nothing":       {"", false},
		"stopped early": {"== internet\ncurl: (6) could not resolve\n", false},
		"wrong token":   {"passed something\n", false},
		"more after it": {"passed TOKEN\noops\n", false},
	} {
		r := fresh(t, func(g *guest, q request) {
			token, _, _ := strings.Cut(strings.TrimPrefix(q.Script, "token="), "\n")
			raw, _ := json.Marshal(message{Type: "log", Data: strings.ReplaceAll(x.output, "TOKEN", token)})
			g.say(running)
			g.say(string(raw))
			quick(g, q)
		})
		err := r.TestJob(t.Context(), 2, 1)
		if (err == nil) != x.ok {
			t.Errorf("%s: %v", name, err)
		}
		if name == "stopped early" && !strings.Contains(err.Error(), "could not resolve") {
			t.Errorf("the reason is missing: %v", err)
		}
		if r.net.count() != 0 {
			t.Errorf("%s: a VM is left", name)
		}
	}
}
