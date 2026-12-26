package cli

import (
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/service"
)

func TestPingCommand(t *testing.T) {
	const url = "http://ping.example/sample-id"
	if out, err := fresh(t).run(url, "ping", "set", "--url-stdin"); err == nil || !strings.Contains(out, "setup") {
		t.Errorf("on a machine without settings: %v %s", err, out)
	}
	m := configured(t, "o/r")
	run := func(ok bool, want, stdin string, args ...string) {
		t.Helper()
		out, err := m.run(stdin, append([]string{"ping"}, args...)...)
		if (err == nil) != ok {
			t.Errorf("%v: %v", args, err)
		}
		m.want(out, want)
		if strings.Contains(out, "sample-id") || strings.Contains(out, "ping.example") {
			t.Errorf("%v printed the URL: %s", args, out)
		}
	}
	run(true, "off", "")
	run(false, "--url-stdin", "", "set")
	run(false, "nothing was changed", "ftp://sample-id", "set", "--url-stdin")
	run(true, "http://, so others", url+"\n", "set", "--url-stdin")
	run(true, "on;", "")
	if got, err := config.PingURL(m.paths); err != nil || got.Reveal() != url {
		t.Errorf("stored wrongly: %v", err)
	}
	run(true, "pause or delete the check", "", "off")
	run(true, "off", "")
	if got, err := config.PingURL(m.paths); err != nil || !got.Empty() {
		t.Errorf("still on: %v", err)
	}
}

// Not with the command itself, which also looks at the system parts of this machine.
func TestUninstallDeletesThePingURL(t *testing.T) {
	m := configured(t, "o/r")
	if out, err := m.run("https://ping.example/sample-id", "ping", "set", "--url-stdin"); err != nil {
		t.Fatal(err, out)
	}
	if _, err := os.Stat(m.paths.PingFile()); err != nil {
		t.Fatal(err)
	}
	if err := deleteSettings(m.paths); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(m.paths.ConfigDir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("something is left in the settings folder: %v", err)
	}
}

func TestStatusShowsTheLastPing(t *testing.T) {
	ago := time.Now().Add(-3 * time.Minute)
	for name, c := range map[string]struct {
		st   service.Status
		want string // empty if pings are not mentioned
	}{
		"off":     {service.Status{}, ""},
		"none":    {service.Status{Ping: &service.Ping{}}, "ok   Ping           none was sent yet"},
		"worked":  {service.Status{Ping: &service.Ping{At: ago}}, "ok   Ping           the last one, 3m0s ago, worked"},
		"failed":  {service.Status{Ping: &service.Ping{At: ago, Problem: "no answer in time"}}, "note Ping           the last one, 3m0s ago, failed: no answer in time"},
		"held":    {service.Status{Ping: &service.Ping{At: ago}, JobsOff: "jobs are off"}, "note Ping           held back while this machine cannot take jobs; the last one, 3m0s ago, worked"},
		"damaged": {service.Status{Ping: &service.Ping{Problem: "its URL cannot be read"}}, "note Ping           failed: its URL cannot be read"},
	} {
		var out strings.Builder
		printStatus(&ui{out: &out}, config.Defaults(), c.st, true)
		if got := out.String(); c.want == "" && strings.Contains(got, "Ping") || !strings.Contains(got, c.want) {
			t.Errorf("%s:\n%s", name, got)
		}
	}
}
