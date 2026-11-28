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
)

type options struct {
	candidate string
	provider  string
	cli       string
	model     string
	timeout   time.Duration
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	var opts options
	command := &cobra.Command{
		Use:           "massd-smoke",
		Short:         "Run a bounded, no-tool Agent turn against a supplied massd binary",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			report := run(cmd.Context(), opts, false)
			encoder := json.NewEncoder(cmd.OutOrStdout())
			encoder.SetIndent("", "  ")
			if err := encoder.Encode(report); err != nil {
				return err
			}
			if report.Status != passed {
				return fmt.Errorf("smoke %s", report.Status)
			}
			return nil
		},
	}
	flags := command.Flags()
	flags.StringVar(&opts.candidate, "massd", "", "Absolute path to the candidate massd")
	flags.StringVar(&opts.provider, "provider", "", "codex or claude")
	flags.StringVar(&opts.cli, "cli", "", "Absolute path to the native CLI")
	flags.StringVar(&opts.model, "model", "", "Explicit model to request")
	flags.DurationVar(&opts.timeout, "timeout", 90*time.Second, "Deadline for startup and the turn")
	if err := command.ExecuteContext(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
