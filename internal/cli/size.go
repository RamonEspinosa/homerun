package cli

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/config"
)

func sizeCmd(p config.Paths, u *ui) *cobra.Command {
	list := func(*cobra.Command, []string) error {
		s, err := load(p)
		if err != nil {
			return err
		}
		return printSizes(u, s)
	}
	names := func(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
		s, _ := config.Load(p)
		if len(args) > 0 {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		return s.SizeNames(), cobra.ShellCompDirectiveNoFileComp
	}
	cmd := &cobra.Command{
		Use:   "size",
		Short: "Give some jobs more or less CPU and memory than others",
		Long: `Without a command, list the job sizes of this machine. A job gets the usual size,
set with job_cpus and job_memory_mb, unless its runs-on asks for another one with
that size's label. The label is the usual one, a dash and the name of the size.

Jobs of all sizes and repos run side by side as far as CPU and memory allow. When
one size keeps the machine full, the next room is kept for another one that waits;
that needs "Actions: read", and does not work for organizations.`,
		Example: fmt.Sprintf("  %[1]s size set large 4 8192\n  %[1]s size remove large", app.Name),
		Args:    cobra.NoArgs,
		RunE:    list,
	}
	cmd.AddCommand(
		&cobra.Command{
			Use:               "set name cpus memory_mb",
			Short:             "Add a size, or change what its later jobs get",
			Args:              cobra.ExactArgs(3),
			ValidArgsFunction: names,
			RunE: func(_ *cobra.Command, args []string) error {
				s, err := load(p)
				if err != nil {
					return err
				}
				cpus, err1 := strconv.Atoi(args[1])
				memory, err2 := strconv.Atoi(args[2])
				if errors.Join(err1, err2) != nil {
					return errors.New("the CPUs and the memory in MB must be whole numbers, such as: large 4 8192")
				}
				hw, err := config.DetectHardware()
				if err != nil {
					return err
				}
				name, size := args[0], config.Size{CPUs: cpus, MemoryMB: memory}
				if err := hw.Has(size); err != nil {
					return err
				}
				_, had := s.Sizes[name]
				if err := s.SetSize(name, size); err != nil {
					return err
				}
				if err := config.Save(p, s); err != nil {
					return err
				}
				u.ok("Size", "%s: %s, for jobs with the label %s", name, size, s.PoolLabel(name))
				if !had {
					u.say("    In the workflow:  %s", runsOn(name))
					u.say("    and set the repo variable %s to %s", config.Variable(name), s.PoolLabel(name))
				}
				if note := s.Counted(); note != "" {
					u.warn("Jobs", "%s", note)
				} else {
					u.ok("Jobs", "at most %s at once, if they are small", plural(s.JobLimit(hw), "job"))
				}
				return nil
			},
		},
		&cobra.Command{
			Use:               "remove name...",
			Aliases:           []string{"rm"},
			Short:             "Remove sizes; their running jobs finish first",
			Args:              cobra.MinimumNArgs(1),
			ValidArgsFunction: names,
			RunE: func(cmd *cobra.Command, args []string) error {
				s, err := load(p)
				if err != nil {
					return err
				}
				for _, name := range args {
					if !s.RemoveSize(name) {
						return fmt.Errorf("there is no size %q, so nothing was removed; see `%s size`", name, app.Name)
					}
				}
				if err := config.Save(p, s); err != nil {
					return err
				}
				for _, name := range args {
					u.ok("Removed", "%s", name)
					u.warn("Label", "change %s in your repos: jobs that wait for %s, now or later, will not run on this machine", config.Variable(name), s.PoolLabel(name))
				}
				return nil // the service unregisters them, now or at its next start
			},
		},
		&cobra.Command{Use: "list", Aliases: []string{"ls"}, Short: "List the sizes", Args: cobra.NoArgs, RunE: list},
	)
	return cmd
}

func printSizes(u *ui, s config.Settings) error {
	usual := config.Size{CPUs: s.JobCPUs, MemoryMB: s.JobMemoryMB}
	width := 0
	for _, l := range s.Labels() {
		width = max(width, len(l))
	}
	u.say("%-*s  %s  %s", width, s.Label, usual, u.dim("the usual size"))
	for _, name := range s.SizeNames() {
		u.say("%-*s  %s", width, s.PoolLabel(name), s.Sizes[name])
	}
	return nil
}

func runsOn(pool string) string {
	return fmt.Sprintf("runs-on: ${{ vars.%s || 'ubuntu-latest' }}", config.Variable(pool))
}

// and joins names for a sentence.
func and(names []string) string {
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	last := len(names) - 1
	return strings.Join(slices.Clone(names[:last]), ", ") + " and " + names[last]
}
