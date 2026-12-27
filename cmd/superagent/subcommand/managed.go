package subcommand

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/zoumo/mass/internal/childproc"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
	"github.com/zoumo/mass/superagent/supervisor"
)

type managedCoreConfig struct {
	Seed                  string    `json:"seed"`
	Token                 string    `json:"token"`
	WatchdogEvidenceToken string    `json:"watchdogEvidenceToken"`
	Deadline              time.Time `json:"deadline"`
}

const (
	managedCoreEntry       = "__managed-core"
	managedTriggerEntry    = "__managed-triggers"
	supervisedTriggerEntry = "__supervised-trigger"
	managedParentFlag      = "parent-pid"
	triggerInstanceLock    = ".managed.lock"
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

func newCore(managed, legacy bool) *cobra.Command {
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
				return runSupervisedCore(ctx, cmd, parent, config, supervisorOrigin, supervisorDataDir, supervisorGeneration)
			} else {
				loaded, err = coreserver.LoadConfig(config)
			}
			if err != nil {
				return err
			}
			if !managed && !legacy && !shared && loaded.Massd == nil {
				return model.Problem("invalid_argument", "standalone Core requires external massd or --shared-massd")
			}
			if !managed && !legacy {
				if _, err := os.Lstat(filepath.Join(loaded.DataDir, "massd")); !errors.Is(err, os.ErrNotExist) {
					return model.Problem("invalid_argument", "standalone Core cannot use an existing embedded MASS data directory")
				}
				for _, path := range []string{loaded.DataDir, loaded.Sessions.Router.Workspace} {
					if err := supervisor.CheckStateRoot(path); err != nil {
						return err
					}
					if physical, err := resolveComposePath(path); err != nil || physical != path {
						return model.Problem("invalid_argument", "standalone Core data and workspace must not contain symlink aliases")
					}
				}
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

func runSupervisedCore(ctx context.Context, cmd *cobra.Command, parent *childproc.Parent, source, origin, coreDir, generation string) error {
	var input managedCoreConfig
	decoder := json.NewDecoder(io.LimitReader(cmd.InOrStdin(), 6*corehttp.MaxConfigBytes+1024))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF || input.Token == "" || input.Deadline.IsZero() {
		return model.Problem("invalid_argument", "invalid managed Core startup configuration")
	}
	if err := parent.Check(); err != nil {
		return err
	}
	parent.OnSettled(func() error {
		return supervisor.RecordCoreSettlement(filepath.Dir(coreDir), generation)
	})
	component, err := coreserver.OpenComponentConfig(coreDir, source, input.Seed, origin, parent.Lock)
	if errors.Is(err, childproc.ErrLockHeld) {
		return errors.Join(err, coreStartupStatus(cmd, parent, generation, "slot_conflict"))
	}
	if err != nil {
		return errors.Join(err, coreStartupStatus(cmd, parent, generation, "configuration_unavailable"))
	}
	loaded, err := component.Begin(generation)
	if err == nil {
		probe, cancel := context.WithDeadline(ctx, input.Deadline)
		if loaded.Massd == nil {
			err = resolveMassd(probe, &loaded, true, false)
		} else {
			err = loaded.Massd.Probe(probe)
		}
		cancel()
		if err != nil {
			return failSupervisedMASS(ctx, cmd, parent, loaded, err)
		}
	}
	if errors.Is(err, coreserver.ErrMASSCredential) {
		return failSupervisedMASS(ctx, cmd, parent, loaded, err)
	}
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		revision := loaded.ComponentConfigRevision
		if revision == 0 {
			return errors.Join(err, coreStartupStatus(cmd, parent, generation, "configuration_unavailable"))
		}
		reason := "startup_failed"
		if errors.Is(err, context.DeadlineExceeded) {
			reason = "startup_timeout"
		}
		return errors.Join(err, component.Finish(revision, reason))
	}
	loaded.ComponentConfigToken = input.Token
	loaded.SetManagedWatchdogEvidenceToken(input.WatchdogEvidenceToken)
	loaded.AcquireDataLock = func(path string) error {
		if path != filepath.Join(coreDir, ".core.lock") {
			return model.Problem("invalid_argument", "Core data and slot lock do not match")
		}
		return parent.Check()
	}
	return runCore(ctx, cmd, loaded, parent)
}

func failSupervisedMASS(ctx context.Context, cmd *cobra.Command, parent *childproc.Parent, loaded coreserver.Config, cause error) error {
	failure := loaded.ComponentConfig.Finish(loaded.ComponentConfigRevision, "massd_unavailable")
	if ctx.Err() != nil {
		return failure
	}
	return errors.Join(cause, failure, coreStartupStatus(cmd, parent, loaded.SupervisorGeneration, "massd_unavailable"))
}

func coreStartupStatus(cmd *cobra.Command, parent *childproc.Parent, generation, status string) error {
	return json.NewEncoder(parent.Output(cmd.OutOrStdout())).Encode(map[string]string{
		"status": status, "generation": generation,
	})
}
