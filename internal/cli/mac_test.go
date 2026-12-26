package cli

import (
	"strings"
	"testing"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/system"
)

func TestLoginAdvice(t *testing.T) {
	for _, c := range []struct {
		login string
		host  system.Mac
		want  string
	}{
		{config.LoginAutomatic, system.Mac{FileVault: true}, "needs FileVault off"},
		{config.LoginAutomatic, system.Mac{}, "automatic login is off"},
		{config.LoginAutomatic, system.Mac{AutoLogin: "ci"}, "logs in as ci"},
		{config.LoginManual, system.Mac{FileVault: true}, "wait until you log in"},
		{config.LoginManual, system.Mac{AutoLogin: "ci"}, "you chose to log in yourself"},
		{config.LoginManual, system.Mac{Sleeps: true}, "sudo pmset -a sleep 0"},
		{config.LoginManual, system.Mac{}, "autorestart 1"},
	} {
		var out strings.Builder
		m := config.DefaultMac()
		m.Login = c.login
		(&ui{out: &out}).macAdvice(c.host, m)
		if !strings.Contains(out.String(), c.want) {
			t.Errorf("%+v: %q is not in\n%s", c, c.want, out.String())
		}
	}
}

// Without a terminal nothing is asked, and nothing decided for the user.
func TestLoginIsTheUsersChoice(t *testing.T) {
	var out strings.Builder
	m := config.DefaultMac()
	if err := (&ui{out: &out}).askLogin(system.Mac{AutoLogin: "ci"}, m); err != nil || m.Login != "" || !strings.Contains(out.String(), "--login") {
		t.Errorf("%v, %q, %s", err, m.Login, out.String())
	}
}
