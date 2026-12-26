package cli

import (
	"fmt"

	"github.com/RamonEspinosa/homerun/internal/dispatch"
)

// printEndings tells why jobs ended for which GitHub only says that it lost the
// runner. They are over, so they say nothing about the machine's health now.
func printEndings(u *ui, all []dispatch.Ending) {
	if len(all) > 0 {
		u.say("")
	}
	for _, e := range all {
		text := e.Repo + ", a job GitHub has not named"
		if e.Job != "" {
			text = fmt.Sprintf("%s, job %q", e.Repo, e.Job)
		}
		if e.Run != 0 {
			text += "\n" + indent(runLink(e.Repo, e.Run))
		}
		u.warn("Ended early", "%s  %s\n%s", e.At.Local().Format("2 Jan 15:04"), text, indent(e.Reason.String()))
	}
}

func runLink(repo string, run int64) string {
	return fmt.Sprintf("https://github.com/%s/actions/runs/%d", repo, run)
}
