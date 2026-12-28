package subcommand

import (
	"errors"

	"github.com/spf13/cobra"
)

func newWatchdog() *cobra.Command {
	cmd := &cobra.Command{
		Use: "watchdog", Short: "Run and configure the standalone Watchdog", Args: cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error { return errors.New("choose watchdog serve, run, or config") },
	}
	cmd.AddCommand(newWatchdogServe(false), newWatchdogRun(), newWatchdogConfig())
	return cmd
}
