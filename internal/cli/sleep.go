package cli

import "strings"

// sleepAdvice only warns. Whether a laptop may sleep is its owner's decision.
func (u *ui) sleepAdvice(when []string) {
	if len(when) == 0 {
		return
	}
	u.warn("Sleep", "this machine goes to sleep %s, and jobs stop while it does.\n    To change that, look at the power settings. To keep it awake always:\n    sudo systemctl mask sleep.target suspend.target", strings.Join(when, ", and "))
}
