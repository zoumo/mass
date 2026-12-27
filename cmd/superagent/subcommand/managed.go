package subcommand

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/zoumo/mass/internal/childproc"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
	"github.com/zoumo/mass/superagent/supervisor"
)

const (
	managedCoreEntry    = "__managed-core"
	managedTriggerEntry = "__managed-triggers"
	managedParentFlag   = "parent-pid"
	triggerInstanceLock = ".managed.lock"
)

func managedParentArgs() []string {
	return []string{"--" + managedParentFlag, strconv.Itoa(os.Getpid())}
}

func componentSignals(cmd *cobra.Command, managed bool, parentPID int, grace time.Duration, run func(context.Context, *childproc.Parent) error) error {
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if !managed {
		return run(ctx, nil)
	}
	return childproc.RunWithParent(ctx, parentPID, grace, run)
}

func newCore(managed bool) *cobra.Command {
	var config string
	var parentPID int
	var composed bool
	var shared bool
	var statusSocket string
	var statusTriggers []string
	var watchdogInterval time.Duration
	var supervisorOrigin, supervisorDataDir, supervisorGeneration string
	command := &cobra.Command{Use: "serve", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if managed && supervisorOrigin != "" {
			pipeSignals := make(chan os.Signal, 1)
			signal.Notify(pipeSignals, syscall.SIGPIPE)
			defer signal.Stop(pipeSignals)
		}
		return componentSignals(cmd, managed, parentPID, composeCoreShutdownTimeout, func(ctx context.Context, parent *childproc.Parent) error {
			if supervisorOrigin != "" || supervisorDataDir != "" || supervisorGeneration != "" {
				if parent == nil || composed || supervisorOrigin == "" || supervisorDataDir == "" || supervisorGeneration == "" {
					return errors.New("supervised Core requires its origin, data directory and generation")
				}
			}
			var loaded coreserver.Config
			var err error
			if composed {
				loaded, err = coreserver.LoadComposeConfig(config, cmd.InOrStdin())
			} else if supervisorOrigin != "" {
				loaded, err = coreserver.LoadSupervisorConfig(config, cmd.InOrStdin(), supervisorOrigin, supervisorDataDir, supervisorGeneration)
			} else {
				loaded, err = coreserver.LoadConfig(config)
			}
			if err != nil {
				return err
			}
			if supervisorOrigin != "" {
				parent.OnSettled(func() error {
					return supervisor.RecordCoreSettlement(filepath.Dir(supervisorDataDir), supervisorGeneration)
				})
			}
			if statusSocket != "" || len(statusTriggers) != 0 {
				if !composed || statusSocket == "" {
					return errors.New("status options require Compose configuration and a supervisor socket")
				}
				loaded.ComposeTriggerStatus = readComposeStatus(statusSocket, statusTriggers)
			}
			if watchdogInterval > 0 && !composed {
				return errors.New("watchdog interval requires Compose configuration")
			}
			loaded.WatchdogInterval = watchdogInterval
			if parent != nil {
				loaded.AcquireDataLock = parent.Lock
			}
			if err := resolveMassd(ctx, &loaded, shared, composed); err != nil {
				return err
			}
			return runCore(ctx, cmd, loaded, parent)
		})
	}}
	command.Flags().StringVar(&config, "config", "", "YAML configuration file")
	_ = command.MarkFlagRequired("config")
	if managed {
		command.Use, command.Hidden = managedCoreEntry, true
		command.Flags().IntVar(&parentPID, managedParentFlag, 0, "Expected direct parent PID")
		_ = command.MarkFlagRequired(managedParentFlag)
		command.Flags().BoolVar(&composed, "compose-config-stdin", false, "Read the Core configuration section from Compose")
		command.Flags().StringVar(&statusSocket, "compose-status-socket", "", "Private Compose status socket")
		command.Flags().StringArrayVar(&statusTriggers, "compose-status-trigger", nil, "Trigger managed by Compose")
		command.Flags().DurationVar(&watchdogInterval, "compose-watchdog-interval", 0, "Wait between Watchdog checks")
		command.Flags().StringVar(&supervisorOrigin, "supervisor-origin", "", "Stable Supervisor origin")
		command.Flags().StringVar(&supervisorDataDir, "supervisor-core-dir", "", "Deployment Core data directory")
		command.Flags().StringVar(&supervisorGeneration, "supervisor-generation", "", "Expected Supervisor generation")
	} else {
		command.Flags().BoolVar(&shared, "shared-massd", false, "Discover or start the current user's shared massd")
	}
	return command
}
