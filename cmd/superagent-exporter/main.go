package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/zoumo/mass/superagent/exporter"
)

func main() {
	if err := newCommand().Execute(); err != nil {
		slog.Error("exporter stopped", "error", err)
		os.Exit(1)
	}
}

func newCommand() *cobra.Command {
	var configPath, intervalOverride string
	var once bool
	root := &cobra.Command{Use: "superagent-exporter", Short: "Mirror Superagent Topics and Issues into Multica", SilenceUsage: true, SilenceErrors: true}
	run := &cobra.Command{
		Use: "run", Short: "Run one sync round or keep syncing", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			config, err := exporter.LoadConfig(configPath)
			if err != nil {
				return err
			}
			if intervalOverride != "" {
				config.Interval = intervalOverride
			}
			interval, err := config.PollInterval()
			if err != nil {
				return err
			}
			state, err := exporter.OpenState(config.StateFile, config)
			if err != nil {
				return err
			}
			defer func() { _ = state.Close() }()
			sync := exporter.New(config, state, exporter.NewCoreClient(config.Endpoint()), exporter.NewMulticaCLI(config.Multica))
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			if once {
				if err := sync.RunOnce(ctx); err != nil {
					return err
				}
				slog.Info("sync round complete", "topic_since", state.TopicSince, "issue_since", state.IssueSince)
				return nil
			}
			runContinuously(ctx, sync, state, interval)
			return nil
		},
	}
	run.Flags().StringVar(&configPath, "config", "", "JSON configuration file")
	run.Flags().StringVar(&intervalOverride, "interval", "", "Override the configuration poll interval")
	run.Flags().BoolVar(&once, "once", false, "Run one sync round and exit")
	root.AddCommand(run)
	return root
}

func runContinuously(ctx context.Context, sync *exporter.Exporter, state *exporter.StateStore, interval time.Duration) {
	var lastSuccess time.Time
	retryDelay := interval
	maxDelay := max(interval, 5*time.Minute)
	for ctx.Err() == nil {
		err := sync.RunOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		delay := interval
		if err != nil {
			delay = retryDelay
			retryDelay += min(retryDelay, maxDelay-retryDelay)
			slog.Error("sync round failed", "error", err, "topic_since", state.TopicSince, "issue_since", state.IssueSince,
				"last_success_at", lastSuccess, "retry_in", delay)
		} else {
			lastSuccess = time.Now().UTC()
			retryDelay = interval
			slog.Info("sync round complete", "topic_since", state.TopicSince, "issue_since", state.IssueSince)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}
