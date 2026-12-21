package main

import (
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/zoumo/mass/superagent/exporter/pkg/exporter"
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
	root := &cobra.Command{Use: "superagent-exporter", Short: "Mirror Superagent Issues and Tickets into Multica", SilenceUsage: true, SilenceErrors: true}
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
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return exporter.Run(ctx, config, once)
		},
	}
	run.Flags().StringVar(&configPath, "config", "", "JSON configuration file")
	run.Flags().StringVar(&intervalOverride, "interval", "", "Override the configuration poll interval")
	run.Flags().BoolVar(&once, "once", false, "Run one sync round and exit")
	root.AddCommand(run)
	return root
}
