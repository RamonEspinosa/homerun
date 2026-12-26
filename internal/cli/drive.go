package cli

import (
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/RamonEspinosa/homerun/internal/app"
	"github.com/RamonEspinosa/homerun/internal/disk"
	"github.com/RamonEspinosa/homerun/internal/drivetest"
)

// driveTestCmd is for ./use-drive.
func driveTestCmd(u *ui) *cobra.Command {
	var minutes int
	cmd := &cobra.Command{
		Use:    "drive-test FOLDER",
		Short:  "Load the drive of a folder as jobs would, and check that it goes on answering",
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			free, err := disk.FreeMB(args[0])
			if err != nil {
				return err
			}
			if free < 2048 {
				return fmt.Errorf("the test needs 2 GB, and only %d MB are free", free)
			}
			dir, err := os.MkdirTemp(args[0], app.Name+"-test-")
			if err != nil {
				return err
			}
			err = drivetest.Run(cmd.Context(), dir, drivetest.Options{
				For: time.Duration(minutes) * time.Minute, Stall: 20 * time.Second, Every: 5 * time.Second,
				Size: int64(min(free/2, 64<<10)) << 20,
				Say:  func(line string) { u.say("%s", line) },
			})
			if err != nil {
				return err // the drive may hang, so nothing more is asked of it
			}
			return os.Remove(dir)
		},
	}
	cmd.Flags().IntVar(&minutes, "minutes", 10, "how long")
	return cmd
}
