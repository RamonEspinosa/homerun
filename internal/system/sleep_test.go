package system

import (
	"errors"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func TestWhenLinuxSleeps(t *testing.T) {
	file := func(s string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(s + "\n")} }
	laptop := fstest.MapFS{
		"proc/acpi/button/lid/LID/state":     file("state: open"),
		"sys/class/power_supply/AC/type":     file("Mains"),
		"sys/class/power_supply/BAT0/type":   file("Battery"),
		"sys/class/power_supply/BAT0/scope":  file("System"),
		"sys/class/power_supply/mouse/type":  file("Battery"),
		"sys/class/power_supply/mouse/scope": file("Device"),
	}
	desktop := fstest.MapFS{"sys/class/power_supply/mouse/type": file("Battery"), "sys/class/power_supply/mouse/scope": file("Device")}
	const lid, idle, onBattery = "when its lid is closed", "when nobody uses it", "when nobody uses it and it runs on battery"
	const power = "org.gnome.SettingsDaemon.Power.service"
	ubuntu := map[string]string{"suspend.target": "loaded", power: "active", "HandleLidSwitch": `s "suspend"`, "IdleAction": `s "ignore"`,
		"sleep-inactive-ac-type": "'nothing'", "sleep-inactive-ac-timeout": "3600",
		"sleep-inactive-battery-type": "'suspend'", "sleep-inactive-battery-timeout": "uint32 3600"}
	for name, c := range map[string]struct {
		files  fstest.MapFS
		change map[string]string // to Ubuntu's defaults; "" fails
		want   string
	}{
		"laptop":                {laptop, nil, lid + "+" + onBattery},
		"laptop, lid ignored":   {laptop, map[string]string{"HandleLidSwitch": `s "ignore"`, "sleep-inactive-battery-timeout": "0"}, ""},
		"laptop, always":        {laptop, map[string]string{"HandleLidSwitch": `s "lock"`, "sleep-inactive-ac-type": "'suspend'"}, idle},
		"laptop, sleep masked":  {laptop, map[string]string{"suspend.target": "masked"}, ""},
		"laptop as a server":    {laptop, map[string]string{"sleep-inactive-ac-type": "", "sleep-inactive-ac-timeout": "", "sleep-inactive-battery-type": "", "sleep-inactive-battery-timeout": ""}, lid},
		"laptop with KDE":       {laptop, map[string]string{power: "inactive"}, lid},
		"desktop":               {desktop, nil, ""},
		"desktop that sleeps":   {desktop, map[string]string{"sleep-inactive-ac-type": "'suspend'"}, idle},
		"server":                {fstest.MapFS{}, map[string]string{"sleep-inactive-ac-type": "", "sleep-inactive-battery-type": ""}, ""},
		"server, set to sleep":  {fstest.MapFS{}, map[string]string{"IdleAction": `s "suspend"`, "sleep-inactive-ac-type": ""}, idle},
		"nothing can be asked":  {laptop, map[string]string{"HandleLidSwitch": "", "IdleAction": "", "sleep-inactive-ac-type": "", "sleep-inactive-battery-type": ""}, ""},
		"a system without them": {laptop, map[string]string{"suspend.target": ""}, ""},
	} {
		got := WhenLinuxSleeps(func(_ string, args ...string) (string, error) {
			key := args[len(args)-1]
			answer, ok := ubuntu[key]
			if !ok {
				t.Errorf("asked for %v", args)
			}
			if v, ok := c.change[key]; ok {
				answer = v
			}
			if answer == "" {
				return "", errors.New("no answer")
			}
			return answer + "\n", nil
		}, c.files)
		if strings.Join(got, "+") != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

func TestAskDoesNotHang(t *testing.T) {
	if out, err := Ask("echo", "yes"); err != nil || out != "yes\n" {
		t.Errorf("%q, %v", out, err)
	}
	for name, script := range map[string]string{
		"the program hangs":                 "exec sleep 20",
		"it left, but its child holds on":   "sleep 20 &",
		"both, and the child outlives both": "sleep 20 & wait",
	} {
		began := time.Now()
		if _, err := askFor(500*time.Millisecond, "sh", "-c", script); err == nil || time.Since(began) > 5*time.Second {
			t.Errorf("%s: %v after %v", name, err, time.Since(began))
		}
	}
}
