package cli

import (
	"bytes"
	"strings"
	"testing"
)

func TestSetupWarnsOfAMachineThatSleeps(t *testing.T) {
	var out bytes.Buffer
	u := &ui{out: &out}
	u.sleepAdvice(nil)
	if out.Len() != 0 {
		t.Errorf("a machine that stays awake: %q", out.String())
	}
	u.sleepAdvice([]string{"when its lid is closed", "when nobody uses it"})
	for _, part := range []string{"goes to sleep when its lid is closed, and when nobody uses it", "sudo systemctl mask"} {
		if !strings.Contains(out.String(), part) {
			t.Errorf("%q is missing in %q", part, out.String())
		}
	}
}
