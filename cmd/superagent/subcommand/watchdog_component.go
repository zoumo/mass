package subcommand

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/zoumo/mass/internal/childproc"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
	"github.com/zoumo/mass/superagent/supervisor"
	"github.com/zoumo/mass/superagent/watchdog"
)

const managedWatchdogEntry = "__managed-watchdog"

type managedWatchdogConfig struct {
	Origin        string                `json:"origin"`
	EvidenceToken string                `json:"evidenceToken"`
	ControlToken  string                `json:"controlToken"`
	Mass          corehttp.WatchdogMASS `json:"mass"`
}

func newWatchdogServe(managed bool) *cobra.Command {
	options := watchdog.Options{Initial: watchdog.DefaultSettings()}
	var listen, evidenceFile, controlFile, massTokenFile string
	var parentPID int
	command := &cobra.Command{
		Use:   "serve",
		Short: "Serve the independent Watchdog",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if managed {
				pipeSignals := make(chan os.Signal, 1)
				signal.Notify(pipeSignals, syscall.SIGPIPE)
				defer signal.Stop(pipeSignals)
			}
			return componentSignals(cmd, managed, parentPID, watchdog.ShutdownTimeout+2*time.Second, func(ctx context.Context, parent *childproc.Parent) error {
				var err error
				if parent != nil {
					var input managedWatchdogConfig
					decoder := json.NewDecoder(io.LimitReader(cmd.InOrStdin(), 32<<10))
					decoder.DisallowUnknownFields()
					if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF || input.Mass.Binding == "" ||
						filepath.Base(options.StateDir) != "watchdog" {
						return errors.New("invalid managed Watchdog startup configuration")
					}
					options.CoreOrigin, options.EvidenceToken, options.ControlToken = input.Origin, input.EvidenceToken, input.ControlToken
					options.MassEndpoint, options.MassSocket, options.MassBinding = input.Mass.Endpoint, input.Mass.Socket, input.Mass.Binding
					massTokenFile = input.Mass.TokenFile
				} else {
					options.EvidenceToken, err = coreserver.ReadOperatorToken(evidenceFile)
					if err != nil {
						return err
					}
					options.ControlToken, err = coreserver.ReadOperatorToken(controlFile)
					if err != nil {
						return err
					}
				}
				if massTokenFile != "" {
					options.MassToken, err = coreserver.ReadOperatorToken(massTokenFile)
					if err != nil {
						return err
					}
				}
				output := cmd.OutOrStdout()
				if parent != nil {
					lock := filepath.Join(options.StateDir, watchdog.InstanceLock)
					if err := supervisor.LockManagedComponent(parent, filepath.Dir(options.StateDir), "watchdog", "", options.Generation, lock); err != nil {
						if ctx.Err() != nil {
							return err
						}
						status := "configuration_unavailable"
						if errors.Is(err, childproc.ErrLockHeld) {
							status = "slot_conflict"
						}
						return errors.Join(err, json.NewEncoder(parent.Output(output)).Encode(watchdog.Ready{Generation: options.Generation, Status: status}))
					}
					options.AcquireLock = func(path string) error {
						if path != lock {
							return errors.New("watchdog state and slot lock do not match")
						}
						return parent.Check()
					}
					output = parent.Output(output)
				}
				listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", listen)
				if err != nil {
					return err
				}
				return watchdog.Run(ctx, listener, options, output)
			})
		},
	}
	flags := command.Flags()
	flags.StringVar(&listen, "listen", "127.0.0.1:0", "Loopback control listen address")
	flags.StringVar(&options.StateDir, "state-dir", "", "Absolute path to the Watchdog state directory")
	_ = command.MarkFlagRequired("state-dir")
	if managed {
		command.Use, command.Hidden = managedWatchdogEntry, true
		flags.IntVar(&parentPID, managedParentFlag, 0, "Expected direct parent PID")
		flags.StringVar(&options.Generation, "generation", "", "Supervisor slot generation")
		_ = command.MarkFlagRequired(managedParentFlag)
		_ = command.MarkFlagRequired("generation")
		return command
	}
	flags.StringVar(&options.CoreOrigin, "core-endpoint", "", "Stable Core HTTP origin")
	flags.StringVar(&evidenceFile, "evidence-token-file", "", "Private Core evidence token file")
	flags.StringVar(&controlFile, "token-file", "", "Private Watchdog control token file")
	flags.StringVar(&options.MassEndpoint, "massd-endpoint", "", "Explicit MASS WebSocket endpoint")
	flags.StringVar(&options.MassSocket, "massd-socket", "", "Explicit MASS Unix socket path")
	flags.StringVar(&massTokenFile, "massd-token-file", "", "Private MASS token file")
	flags.DurationVar(&options.Initial.Interval, "interval", options.Initial.Interval, "Initial interval between checks; zero disables periodic checks")
	flags.DurationVar(&options.Initial.Timeout, "timeout", options.Initial.Timeout, "Initial default time limit for a check")
	flags.StringVar(&options.Initial.Runtime, "runtime", options.Initial.Runtime, "Initial MASS Runtime name")
	for _, name := range []string{"core-endpoint", "evidence-token-file", "token-file", "massd-endpoint"} {
		_ = command.MarkFlagRequired(name)
	}
	return command
}

func newWatchdogRun() *cobra.Command {
	var endpoint, tokenFile string
	var timeout time.Duration
	command := &cobra.Command{
		Use:   "run",
		Short: "Run one check on the independent Watchdog",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			path, total := watchdog.CheckPath, watchdog.DefaultTimeout
			if cmd.Flags().Changed("timeout") {
				if timeout <= 0 || timeout > watchdog.DefaultTimeout {
					return errors.New("watchdog timeout must be positive and at most 2m")
				}
				path += "?" + (url.Values{"timeout": {timeout.String()}}).Encode()
				total = timeout
			}
			return operatorRequest(ctx, cmd.OutOrStdout(), endpoint, tokenFile, http.MethodPost, path, nil, total+watchdog.ShutdownTimeout)
		},
	}
	command.Flags().StringVar(&endpoint, "endpoint", "", "Watchdog control origin")
	command.Flags().StringVar(&tokenFile, "token-file", "", "Private Watchdog control token file")
	command.Flags().DurationVar(&timeout, "timeout", watchdog.DefaultTimeout, "Time limit for this check")
	_ = command.MarkFlagRequired("endpoint")
	_ = command.MarkFlagRequired("token-file")
	return command
}

func newWatchdogConfig() *cobra.Command {
	var stateDir, deployment, configPath string
	var revision uint64
	command := &cobra.Command{
		Use:   "config",
		Short: "Inspect or save configuration for a stopped Watchdog",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var update *corehttp.ConfigUpdate
			if cmd.Flags().Changed("file") != cmd.Flags().Changed("expected-revision") {
				return errors.New("setting Watchdog configuration requires --file and --expected-revision")
			}
			if cmd.Flags().Changed("file") {
				info, err := os.Stat(configPath)
				if err != nil {
					return err
				}
				if !info.Mode().IsRegular() || info.Size() > corehttp.MaxConfigBytes {
					return errors.New("watchdog configuration must be a regular file of at most 1 MiB")
				}
				config, err := os.ReadFile(configPath)
				if err != nil {
					return err
				}
				update = &corehttp.ConfigUpdate{ConfigYAML: string(config), ExpectedRevision: &revision}
			}
			if cmd.Flags().Changed("deployment-dir") {
				dir, err := deploymentDir(deployment)
				if err != nil {
					return err
				}
				return supervisor.WithStoppedWatchdog(dir, func() error {
					view, err := watchdog.ManagedOfflineConfig(filepath.Join(dir, "watchdog"), update)
					if err != nil {
						return err
					}
					return json.NewEncoder(cmd.OutOrStdout()).Encode(view)
				})
			}
			view, err := watchdog.OfflineConfig(stateDir, update)
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(view)
		},
	}
	command.Flags().StringVar(&stateDir, "state-dir", "", "Absolute path to the stopped Watchdog state directory")
	command.Flags().StringVar(&deployment, "deployment-dir", "", "Existing deployment for an offline managed Watchdog")
	command.Flags().StringVar(&configPath, "file", "", "Saved settings YAML file")
	command.Flags().Uint64Var(&revision, "expected-revision", 0, "Expected saved configuration revision")
	command.MarkFlagsOneRequired("state-dir", "deployment-dir")
	command.MarkFlagsMutuallyExclusive("state-dir", "deployment-dir")
	return command
}
