package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/dispatch"
)

func jobsCmd(p config.Paths, u *ui) *cobra.Command {
	var last int
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "jobs",
		Short: "List the latest jobs that ended on this machine",
		Long: `List the latest jobs that ended on this machine, the newest first. The machine
remembers the last 100, and adds a job within seconds of its end.

WAITED is the time from when GitHub created the job until it had a runner, RAN the
time with that runner. CACHE is "used"
if the job had something from earlier ones, "empty" if there was nothing yet, and
"none" if it got no cache. A job that this machine ended itself also says why.
What is not known is shown as "unknown".

The line below the list says what the remembered jobs of private repos would cost on
GitHub's standard runners, before the minutes that your plan includes. It leaves out
jobs whose time or repo is not known well enough.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if last < 1 {
				return errors.New("--last must be at least 1")
			}
			jobs, err := dispatch.ReadJobs(p.StateFile())
			if err != nil { // the service starts a new list after the next job
				cmd.PrintErrf("%v. The next job starts a new one.\n", err)
			}
			estimate := worth(jobs, runtime.GOARCH) // of all, however many are shown
			slices.Reverse(jobs)
			jobs = jobs[:min(last, len(jobs))]
			if asJSON {
				for n := range jobs {
					jobs[n].Private = false // only for the estimate; scripts know the format without it
				}
				raw, err := json.MarshalIndent(append([]dispatch.JobRecord{}, jobs...), "", "  ")
				if err == nil {
					u.say("%s", raw)
				}
				return err
			}
			if err := printJobs(u, jobs); err != nil || estimate == "" {
				return err
			}
			u.say("\n%s", estimate)
			return nil
		},
	}
	cmd.Flags().IntVarP(&last, "last", "n", 20, "how many to show")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func printJobs(u *ui, jobs []dispatch.JobRecord) error {
	if len(jobs) == 0 {
		u.say("No job is remembered yet. `%s status` shows those that run.", app.Name)
		return nil
	}
	w := tabwriter.NewWriter(u.out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "STARTED\tREPO\tJOB\tWAITED\tRAN\tRESULT\tCACHE")
	for _, j := range jobs {
		const day = "2 Jan 15:04"
		began := "before " + j.Noted.Local().Format(day)
		if !j.Began.IsZero() {
			began = j.Began.Local().Format(day)
		}
		why := ""
		if j.Why != "" {
			why = "\tended early: " + j.Reason.String()
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s%s\n", began, j.Repo, known(j.Job),
			took(j.Waited()), took(j.Ran()), known(j.Result), known(j.Cache), why)
	}
	return w.Flush()
}

func known(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}

func took(d time.Duration, ok bool) string {
	if !ok {
		return "unknown"
	}
	return d.Round(time.Second).String()
}
