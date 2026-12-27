package subcommand

import (
	"bufio"
	"context"
	"errors"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/zoumo/mass/internal/childproc"
	"github.com/zoumo/mass/superagent/triggers/pkg/dws"
)

func newTriggers(managed bool) *cobra.Command {
	command := &cobra.Command{Use: "triggers", Short: "Run and inspect Superagent triggers"}
	if managed {
		command.Use, command.Hidden = managedTriggerEntry, true
	}
	for _, kind := range []string{triggerGitHub, triggerDWS} {
		trigger := &cobra.Command{Use: kind}
		trigger.AddCommand(newTriggerConfigCommand(kind, "check", managed), newTriggerConfigCommand(kind, "serve", managed))
		command.AddCommand(trigger)
		if managed {
			continue
		}
		var endpoint string
		status := &cobra.Command{
			Use:   "status",
			Short: "Read the local trigger status",
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				return triggerStatus(cmd.Context(), kind, endpoint, cmd.OutOrStdout())
			},
		}
		status.Flags().StringVar(&endpoint, "endpoint", "", "Local trigger status origin")
		_ = status.MarkFlagRequired("endpoint")
		trigger.AddCommand(status)
		if kind == triggerDWS {
			trigger.AddCommand(dwsEvidenceCommands()...)
		}
	}
	return command
}

func newTriggerConfigCommand(kind, action string, managed bool) *cobra.Command {
	var path, coreEndpoint string
	var parentPID int
	description := "Run the trigger in the foreground"
	grace := triggerShutdownTimeout
	if action == "check" {
		description = "Validate configuration and local prerequisites"
		grace = triggerPreflightShutdownTimeout
	}
	command := &cobra.Command{
		Use:   action,
		Short: description,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return componentSignals(cmd, managed, parentPID, grace, func(ctx context.Context, parent *childproc.Parent) error {
				var section io.Reader
				var upstreamToken string
				if cmd.Flags().Changed("compose-core-endpoint") {
					section = cmd.InOrStdin()
					if kind == triggerGitHub {
						input := bufio.NewReader(section)
						line, err := input.ReadString('\n')
						if err != nil || len(line) <= 1 {
							return errors.New("missing GitHub credential in Compose input")
						}
						upstreamToken = strings.TrimSuffix(line, "\n")
						section = input
					}
				}
				component, descriptor, err := loadTrigger(kind, path, section, coreEndpoint)
				if err != nil {
					return err
				}
				if upstreamToken != "" {
					component = bindTriggerToken(component, upstreamToken)
				}
				output := cmd.OutOrStdout()
				if parent != nil {
					if err := parent.Lock(descriptor.DatabasePath + triggerInstanceLock); err != nil {
						return err
					}
					output = parent.Output(output)
				}
				if action == "check" {
					return component.Check(ctx, output)
				}
				return component.Serve(ctx, output)
			})
		},
	}
	command.Flags().StringVar(&path, "config", "", "Trigger YAML configuration file")
	_ = command.MarkFlagRequired("config")
	if managed {
		command.Flags().IntVar(&parentPID, managedParentFlag, 0, "Expected direct parent PID")
		_ = command.MarkFlagRequired(managedParentFlag)
		command.Flags().StringVar(&coreEndpoint, "compose-core-endpoint", "", "Use the Compose configuration section and Core endpoint")
	}
	return command
}

func dwsEvidenceCommands() []*cobra.Command {
	build := func(use, short string, args cobra.PositionalArgs, op func(dws.Component, *cobra.Command, []string) error) *cobra.Command {
		var path string
		c := &cobra.Command{Use: use, Short: short, Args: args, RunE: func(cmd *cobra.Command, args []string) error {
			adapter, err := dws.Load(path, nil, "")
			if err != nil {
				return err
			}
			return op(adapter, cmd, args)
		}}
		c.Flags().StringVar(&path, "config", "", "DWS Trigger YAML configuration file")
		_ = c.MarkFlagRequired("config")
		return c
	}
	var reason string
	release := build("release-input <source-message-id>", "Release a held DWS input with the adapter stopped", cobra.ExactArgs(1),
		func(c dws.Component, _ *cobra.Command, args []string) error { return c.ReleaseInput(args[0], reason) })
	release.Flags().StringVar(&reason, "reason", "", "Reason for releasing the verified input")
	_ = release.MarkFlagRequired("reason")
	var dismissReason string
	dismiss := build("dismiss-send <attempt-id>", "Dismiss an unknown DWS send after verifying no delivery", cobra.ExactArgs(1),
		func(c dws.Component, _ *cobra.Command, args []string) error {
			return c.DismissSend(args[0], dismissReason)
		})
	dismiss.Flags().StringVar(&dismissReason, "reason", "", "Reason the attempt is known to have no delivery")
	_ = dismiss.MarkFlagRequired("reason")
	return []*cobra.Command{
		build("inspect-evidence", "Inspect DWS input and send evidence with the adapter stopped", cobra.NoArgs,
			func(c dws.Component, cmd *cobra.Command, _ []string) error {
				return c.InspectEvidence(cmd.OutOrStdout())
			}),
		release,
		dismiss,
	}
}
