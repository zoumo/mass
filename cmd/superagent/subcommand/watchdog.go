package subcommand

import (
	"errors"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
)

func newWatchdog() *cobra.Command {
	var operator operatorTarget
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "watchdog",
		Short: "Run one Watchdog check through Core embedded MASS",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if timeout <= 0 {
				return errors.New("watchdog timeout must be positive")
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			cmd.SetContext(ctx)
			query := url.Values{"timeout": {timeout.String()}}
			// Core can still be settling the Session after the round times out.
			requestTimeout := time.Until(time.Now().Add(timeout).Add(10 * time.Second))
			return operator.requestWithTimeout(cmd, http.MethodPost, coreserver.WatchdogCheckPath+"?"+query.Encode(), nil, requestTimeout)
		},
	}
	operator.addFlags(cmd.Flags())
	cmd.Flags().DurationVar(&timeout, "timeout", coreserver.WatchdogDefaultTimeout, "Time limit for a Watchdog check")
	cmd.AddCommand(newWatchdogServe(false), newWatchdogRun(), newWatchdogConfig())
	return cmd
}
