package subcommand

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/zoumo/mass/internal/childproc"
	"github.com/zoumo/mass/internal/httpaddress"
	"github.com/zoumo/mass/internal/otlpexport"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
	"github.com/zoumo/mass/superagent/supervisor"
	"github.com/zoumo/mass/superagent/watchdog"
)

const (
	supervisorListen           = "127.0.0.1:24370"
	managedCoreStartupTimeout  = 3 * time.Minute
	managedCoreShutdownTimeout = coreShutdownTimeout + otlpexport.ShutdownTimeout + 5*time.Second
	triggerStartupTimeout      = 30 * time.Second
	triggerShutdownTimeout     = 20 * time.Second
)

func newSupervisor() *cobra.Command {
	var configPath, dir, listen, tokenFile string
	var triggerFlags []string
	var enableWatchdog bool
	var timeout time.Duration
	var parentPID int
	command := &cobra.Command{
		Use: "serve", Short: "Run a local Superagent deployment", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return componentSignals(cmd, cmd.Flags().Changed(managedParentFlag), parentPID, max(triggerShutdownTimeout, watchdog.ShutdownTimeout+2*time.Second)+managedCoreShutdownTimeout+10*time.Second, func(ctx context.Context, parent *childproc.Parent) error {
				host, _, err := httpaddress.SplitListen(listen)
				if err != nil || !net.ParseIP(host).IsLoopback() {
					return errors.New("supervisor listen must use a numeric loopback address")
				}
				if timeout < 100*time.Millisecond || timeout > managedCoreStartupTimeout {
					return errors.New("startup-timeout must be between 100ms and 3m")
				}
				if configPath != "" {
					configPath, err = filepath.Abs(configPath)
					if err != nil {
						return err
					}
				}
				dir, err = deploymentDir(dir)
				if err != nil {
					return err
				}
				triggers, err := parseSupervisorTriggers(triggerFlags, configPath, tokenFile)
				if err != nil {
					return err
				}
				var token string
				var openToken func() (string, error)
				if tokenFile == "" {
					openToken = func() (string, error) { return openManagementToken(dir) }
				} else if token, err = coreserver.ReadOperatorToken(tokenFile); err != nil {
					return err
				}
				program, err := os.Executable()
				if err != nil {
					return err
				}
				coreDir := filepath.Join(dir, "core")
				seed, err := preflightSupervisorBootstrap(dir, configPath, triggers)
				if err != nil {
					return err
				}
				listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", listen)
				if err != nil {
					return err
				}
				defer listener.Close()
				logs, err := startSupervisorLogRelay(ctx, program, cmd.ErrOrStderr())
				if err != nil {
					return err
				}
				defer logs.Close()
				environment := supervisorCoreEnvironment(os.Environ())
				triggerEnvironment := supervisorTriggerEnvironment(os.Environ())
				configToken := rand.Text()
				evidenceToken := rand.Text()
				watchdogDir := filepath.Join(dir, "watchdog")
				coreSource := coreConfigSource(coreDir, configPath)
				bootstrapCore := func(origin string, pending bool, allowFirstSave func() error) error {
					if !pending {
						initialized, err := coreserver.ComponentConfigInitialized(coreDir)
						if initialized || err != nil {
							return err
						}
					}
					if err := allowFirstSave(); err != nil {
						return err
					}
					return coreserver.BootstrapComponentConfig(coreDir, coreSource, seed, origin)
				}
				prepare := func(startup context.Context, origin, generation string) (childproc.Spec, error) {
					initialized, err := coreserver.ComponentConfigInitialized(coreDir)
					if err != nil {
						return childproc.Spec{}, err
					}
					var childSeed string
					if !initialized {
						if configPath == "" {
							childSeed = "{}\n"
						} else if err := coreserver.BootstrapComponentConfig(coreDir, coreSource, seed, origin); err != nil {
							return childproc.Spec{}, err
						}
					}
					deadline, _ := startup.Deadline()
					input := managedCoreConfig{Token: configToken, WatchdogEvidenceToken: evidenceToken, Deadline: deadline, Seed: childSeed}
					data, err := json.Marshal(input)
					if err != nil {
						return childproc.Spec{}, err
					}
					args := []string{
						managedCoreEntry, "--config", coreSource, "--supervisor-origin", origin,
						"--supervisor-core-dir", coreDir, "--supervisor-generation", generation,
					}
					return childproc.Spec{
						Program: program, Args: append(args, managedParentArgs()...), Input: data,
						Env: environment, LiveLogs: logs.LogPipe, TermGrace: managedCoreShutdownTimeout,
					}, nil
				}
				output := cmd.OutOrStdout()
				if parent != nil {
					output = parent.Output(output)
				}
				return supervisor.Run(ctx, listener, supervisor.Config{
					StateDir: dir, Token: token, OpenToken: openToken, StartupTimeout: timeout, PrepareCore: prepare,
					ExplicitCoreBootstrap: configPath != "", BootstrapCore: bootstrapCore,
					CoreConfigToken: configToken, LogRelay: logs,
					OfflineCoreConfig: func(origin string, update *corehttp.ConfigUpdate) (corehttp.ConfigView, error) {
						return offlineCoreConfiguration(coreDir, configPath, origin, update)
					},
					Triggers: triggers,
					PrepareTrigger: func(_ context.Context, spec supervisor.TriggerSpec, id, origin, generation, controlToken string) (childproc.Spec, error) {
						credential, err := (coreserver.Config{DataDir: coreDir}).ReadTriggerToken()
						if err != nil {
							return childproc.Spec{}, err
						}
						data, err := json.Marshal(managedTriggerConfig{Token: controlToken, CoreCredential: credential})
						if err != nil {
							return childproc.Spec{}, err
						}
						args := []string{supervisedTriggerEntry, id, spec.Kind, spec.Seed, dir, origin, generation}
						return childproc.Spec{
							Program: program, Args: append(args, managedParentArgs()...), Input: data,
							Env: triggerEnvironment, LiveLogs: logs.LogPipe, TermGrace: triggerShutdownTimeout,
						}, nil
					},
					OfflineTriggerConfig: func(spec supervisor.TriggerSpec, id, origin string, update *corehttp.ConfigUpdate) (corehttp.ConfigView, error) {
						return offlineTriggerConfiguration(dir, id, spec, origin, update)
					},
					Watchdog: enableWatchdog, WatchdogEvidenceToken: evidenceToken,
					PrepareWatchdog: func(_ context.Context, mass corehttp.WatchdogMASS, origin, generation, controlToken string) (childproc.Spec, error) {
						input, err := json.Marshal(managedWatchdogConfig{Origin: origin, Mass: mass, EvidenceToken: evidenceToken, ControlToken: controlToken})
						if err != nil {
							return childproc.Spec{}, err
						}
						args := []string{managedWatchdogEntry, "--state-dir", watchdogDir, "--generation", generation}
						return childproc.Spec{
							Program: program, Args: append(args, managedParentArgs()...), Input: input,
							Env: triggerEnvironment, LiveLogs: logs.LogPipe, TermGrace: watchdog.ShutdownTimeout + 2*time.Second,
						}, nil
					},
					OfflineWatchdogConfig: func(update *corehttp.ConfigUpdate) (corehttp.ConfigView, error) {
						return watchdog.ManagedOfflineConfig(watchdogDir, update)
					},
				}, output)
			})
		},
	}
	command.Flags().StringVar(&configPath, "core-config", "", "Optional Core bootstrap YAML file")
	command.Flags().StringVar(&dir, "state-dir", "", "Private deployment directory (default ~/.superagent)")
	command.Flags().StringVar(&listen, "listen", supervisorListen, "Stable loopback HTTP listener")
	command.Flags().StringVar(&tokenFile, "token-file", "", "Private management Bearer credential (default STATE_DIR/management.token)")
	command.Flags().StringArrayVar(&triggerFlags, "trigger", nil, "Declare one Trigger as ID:KIND:CONFIG (repeatable)")
	command.Flags().BoolVar(&enableWatchdog, "watchdog", false, "Enroll one Watchdog (saved enablement is retained on subsequent starts)")
	command.Flags().DurationVar(&timeout, "startup-timeout", managedCoreStartupTimeout, "Deadline to connect to MASS and observe Core readiness")
	command.Flags().IntVar(&parentPID, managedParentFlag, 0, "Expected direct parent PID")
	_ = command.Flags().MarkHidden(managedParentFlag)
	return command
}

func preflightSupervisorBootstrap(dir, corePath string, triggers map[string]supervisor.TriggerSpec) (string, error) {
	if err := supervisor.CheckStateRoot(dir); err != nil {
		return "", err
	}
	if info, err := os.Lstat(dir); err == nil && !info.IsDir() {
		return "", fmt.Errorf("refusing non-directory or aliased deployment path %q", dir)
	}
	origin := "http://" + supervisorListen
	coreDir := filepath.Join(dir, "core")
	var seed string
	if corePath != "" {
		data, err := readPrivateRegularFile(corePath, corehttp.MaxConfigBytes, false)
		if err != nil {
			return "", model.Problem("invalid_argument", "cannot read Core configuration")
		}
		seed = string(data)
		config, err := coreserver.LoadSupervisorConfig(corePath, strings.NewReader(seed), origin, coreDir, "")
		if err != nil {
			return "", err
		}
		initialized, err := coreserver.ComponentConfigInitialized(coreDir)
		if err != nil {
			return "", err
		}
		if !initialized {
			if err := config.CheckObservationInputs(); err != nil {
				return "", err
			}
		}
	}
	for id, spec := range triggers {
		raw, err := triggerSeed(spec.Seed)()
		if err != nil {
			return "", fmt.Errorf("trigger %q needs a distinct regular bootstrap file outside the deployment without aliases: %w", id, err)
		}
		if _, err := loadSupervisedTrigger(spec, raw, filepath.Join(dir, "triggers", id), origin, nil); err != nil {
			return "", fmt.Errorf("trigger %q: %w", id, err)
		}
	}
	return seed, nil
}

func deploymentDir(dir string) (string, error) {
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".superagent")
	}
	return filepath.Abs(dir)
}

func openManagementToken(dir string) (string, error) {
	path := filepath.Join(dir, supervisor.ManagementTokenFile)
	info, err := os.Lstat(path)
	if err == nil {
		if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || info.Size() > 1024 ||
			info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) || info.Sys().(*syscall.Stat_t).Nlink != 1 {
			return "", model.Problem("failed_precondition", "management.token must be a private unaliased credential owned by the current user")
		}
		token, err := coreserver.ReadOperatorToken(path)
		if err != nil {
			return "", err
		}
		return token, syncManagementTokenDirectory(dir)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	token := rand.Text() + rand.Text()
	file, err := os.CreateTemp(dir, ".management-token-*")
	if err != nil {
		return "", err
	}
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(file.Name())
		}
	}()
	if err := file.Chmod(0o600); err != nil {
		return "", errors.Join(err, file.Close())
	}
	_, writeErr := fmt.Fprintln(file, token)
	if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		return "", err
	}
	if err := renameManagementTokenExclusive(file.Name(), path); err != nil {
		return "", fmt.Errorf("publish management token: %w", err)
	}
	renamed = true
	return token, syncManagementTokenDirectory(dir)
}

func syncManagementTokenDirectory(dir string) error {
	directory, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(directory.Sync(), directory.Close())
}

func coreConfigSource(coreDir, source string) string {
	if source == "" {
		return filepath.Join(filepath.Dir(coreDir), "core.yaml")
	}
	return source
}

func supervisorCoreEnvironment(environment []string) []string {
	var allowed []string
	for _, entry := range environment {
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case "HOME", "PATH", "TMPDIR", "XDG_CONFIG_HOME", "CODEX_HOME", "CLAUDE_CONFIG_DIR",
			"SSL_CERT_FILE", "SSL_CERT_DIR", "GORACE", "GOMAXPROCS":
			allowed = append(allowed, entry)
		default:
			if strings.HasPrefix(name, "OTEL_") {
				allowed = append(allowed, entry)
			}
		}
	}
	return allowed
}

func supervisorTriggerEnvironment(environment []string) []string {
	var allowed []string
	for _, entry := range environment {
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case "HOME", "PATH", "TMPDIR", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "SSL_CERT_FILE", "SSL_CERT_DIR", "GORACE", "GOMAXPROCS":
			allowed = append(allowed, entry)
		}
	}
	return allowed
}

func newDeployment() *cobra.Command {
	var endpoint, tokenFile, dir string
	command := &cobra.Command{Use: "deployment", Short: "Read or change Supervisor deployment intent"}
	command.PersistentFlags().StringVar(&endpoint, "endpoint", "http://"+supervisorListen, "Supervisor HTTP endpoint")
	command.PersistentFlags().StringVar(&tokenFile, "token-file", "", "Private management Bearer credential (default STATE_DIR/management.token)")
	command.PersistentFlags().StringVar(&dir, "state-dir", "", "Local deployment directory for the default credential (default ~/.superagent)")
	for _, action := range []struct{ name, method, path string }{
		{"status", http.MethodGet, "/status"},
		{"core-status", http.MethodGet, "/components/core/status"},
		{"start", http.MethodPost, "/deployment/start"},
		{"stop", http.MethodPost, "/deployment/stop"},
		{"restart-core", http.MethodPost, "/components/core/restart"},
		{"core-config", http.MethodGet, "/components/core/config"},
		{"save-core-config", http.MethodPut, "/components/core/config"},
		{"apply-core-config", http.MethodPost, "/components/core/config/apply"},
		{"trigger-status", http.MethodGet, "status"},
		{"start-trigger", http.MethodPost, "start"},
		{"stop-trigger", http.MethodPost, "stop"},
		{"restart-trigger", http.MethodPost, "restart"},
		{"trigger-config", http.MethodGet, "config"},
		{"save-trigger-config", http.MethodPut, "config"},
		{"apply-trigger-config", http.MethodPost, "config/apply"},
		{"watchdog-status", http.MethodGet, "/components/watchdog/status"},
		{"start-watchdog", http.MethodPost, "/components/watchdog/start"},
		{"stop-watchdog", http.MethodPost, "/components/watchdog/stop"},
		{"restart-watchdog", http.MethodPost, "/components/watchdog/restart"},
		{"watchdog-config", http.MethodGet, "/components/watchdog/config"},
		{"save-watchdog-config", http.MethodPut, "/components/watchdog/config"},
		{"apply-watchdog-config", http.MethodPost, "/components/watchdog/config/apply"},
		{"check-watchdog", http.MethodPost, "/components/watchdog/check"},
	} {
		var expectedRevision uint64
		var inputPath string
		var timeout time.Duration
		var idempotencyKey string
		trigger := !strings.HasPrefix(action.path, "/")
		save := action.method == http.MethodPut
		apply := strings.HasPrefix(action.name, "apply-")
		requestKey := strings.HasPrefix(action.name, "restart-") || apply
		check := action.name == "check-watchdog"
		subcommand := &cobra.Command{Use: action.name, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
			path := action.path
			if trigger {
				if !supervisor.ValidTriggerID(args[0]) {
					return model.Problem("invalid_argument", "invalid Trigger ID")
				}
				path = "/components/triggers/" + args[0] + "/" + path
			}
			origin, err := httpaddress.ParseOrigin(endpoint)
			if err != nil {
				return err
			}
			credential := tokenFile
			if credential == "" {
				if !net.ParseIP(origin.Hostname()).IsLoopback() {
					return model.Problem("invalid_argument", "use an explicit token-file for a non-loopback endpoint")
				}
				stateDir, err := deploymentDir(dir)
				if err != nil {
					return err
				}
				credential = filepath.Join(stateDir, supervisor.ManagementTokenFile)
			}
			token, err := coreserver.ReadOperatorToken(credential)
			if err != nil {
				return err
			}
			var body io.Reader = http.NoBody
			var payload any
			switch {
			case save:
				data, err := readPrivateRegularFile(inputPath, corehttp.MaxConfigBytes, false)
				if err != nil {
					return err
				}
				payload = corehttp.ConfigUpdate{ExpectedRevision: &expectedRevision, ConfigYAML: string(data)}
			case apply:
				payload = corehttp.ConfigApply{ExpectedRevision: &expectedRevision}
			}
			if payload != nil {
				data, err := json.Marshal(payload)
				if err != nil {
					return err
				}
				body = bytes.NewReader(data)
			}
			budget := 15 * time.Second
			if check {
				if timeout <= 0 || timeout > watchdog.DefaultTimeout {
					return model.Problem("invalid_argument", "Watchdog timeout must be positive and at most 2m")
				}
				if cmd.Flags().Changed("timeout") {
					path += "?timeout=" + timeout.String()
				}
				budget = timeout + watchdog.ShutdownTimeout + time.Second
			}
			request, err := http.NewRequestWithContext(cmd.Context(), action.method, origin.String()+supervisor.APIPrefix+path, body)
			if err != nil {
				return err
			}
			request.Header.Set("Authorization", "Bearer "+token)
			if payload != nil {
				request.Header.Set("Content-Type", "application/json")
			}
			if requestKey {
				request.Header.Set("Idempotency-Key", idempotencyKey)
			}
			client := &http.Client{Transport: &http.Transport{}, Timeout: budget, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			defer client.CloseIdleConnections()
			response, err := client.Do(request)
			if err != nil {
				return model.Problem("unavailable", "Supervisor request failed")
			}
			defer response.Body.Close()
			if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusAccepted {
				var envelope struct {
					Error *model.Error `json:"error"`
				}
				if json.NewDecoder(response.Body).Decode(&envelope) == nil && envelope.Error != nil {
					return envelope.Error
				}
				return model.Problem("unavailable", fmt.Sprintf("Supervisor request failed: HTTP %d", response.StatusCode))
			}
			_, err = io.Copy(cmd.OutOrStdout(), response.Body)
			return err
		}}
		if trigger {
			subcommand.Use += " ID"
			subcommand.Args = cobra.ExactArgs(1)
		}
		if requestKey {
			subcommand.Flags().StringVar(&idempotencyKey, "request-id", "", "Stable ID for deduplicating restart or apply retries")
			_ = subcommand.MarkFlagRequired("request-id")
		}
		if check {
			subcommand.Flags().DurationVar(&timeout, "timeout", watchdog.DefaultTimeout, "Time limit for this check")
		}
		if save || apply {
			subcommand.Flags().Uint64Var(&expectedRevision, "expected-revision", 0, "Expected saved configuration revision")
			_ = subcommand.MarkFlagRequired("expected-revision")
		}
		if save {
			subcommand.Flags().StringVar(&inputPath, "file", "", "Replacement YAML (credential references only)")
			_ = subcommand.MarkFlagRequired("file")
		}
		command.AddCommand(subcommand)
	}
	return command
}
