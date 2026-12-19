// Command massd-smoke checks a release candidate with one isolated native turn.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer/massdsmoke"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	var opts massdsmoke.Options
	command := &cobra.Command{
		Use:           "massd-smoke",
		Short:         "Run a bounded, no-tool Agent turn against a supplied massd binary",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			report := massdsmoke.Run(cmd.Context(), opts, false)
			encoder := json.NewEncoder(cmd.OutOrStdout())
			encoder.SetIndent("", "  ")
			if err := encoder.Encode(report); err != nil {
				return err
			}
			if report.Status != "passed" {
				return fmt.Errorf("smoke %s", report.Status)
			}
			return nil
		},
	}
	flags := command.Flags()
	flags.StringVar(&opts.Candidate, "massd", "", "Absolute path to the candidate massd")
	flags.StringVar(&opts.Provider, "provider", "", "codex or claude")
	flags.StringVar(&opts.CLI, "cli", "", "Absolute path to the native CLI")
	flags.StringVar(&opts.Model, "model", "", "Explicit model to request")
	flags.DurationVar(&opts.Timeout, "timeout", 90*time.Second, "Deadline for startup and the turn")
	err := command.ExecuteContext(ctx)
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
