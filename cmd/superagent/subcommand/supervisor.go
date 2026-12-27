package subcommand

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/zoumo/mass/internal/childproc"
	"github.com/zoumo/mass/internal/httpaddress"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
	"github.com/zoumo/mass/superagent/supervisor"
)

const supervisorListen = "127.0.0.1:24370"

func newSupervisor() *cobra.Command {
	var configPath, dir, listen, tokenFile string
	var triggerFlags []string
	var timeout time.Duration
	var parentPID int
	command := &cobra.Command{
		Use: "supervisor", Short: "Manage a deployment with an external MASS daemon", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return componentSignals(cmd, cmd.Flags().Changed(managedParentFlag), parentPID, triggerShutdownTimeout+composeCoreShutdownTimeout+10*time.Second, func(ctx context.Context, parent *childproc.Parent) error {
				host, _, err := httpaddress.SplitListen(listen)
				if err != nil || !net.ParseIP(host).IsLoopback() {
					return errors.New("Supervisor listen must use a numeric loopback address")
				}
				if timeout < 100*time.Millisecond || timeout > composeCoreStartupTimeout {
					return errors.New("startup-timeout must be between 100ms and 3m")
				}
				configPath, err = filepath.Abs(configPath)
				if err != nil {
					return err
				}
				dir, err = filepath.Abs(dir)
				if err != nil {
					return err
				}
				triggers, err := parseSupervisorTriggers(triggerFlags, configPath, tokenFile)
				if err != nil {
					return err
				}
				token, err := coreserver.ReadOperatorToken(tokenFile)
				if err != nil {
					return err
				}
				program, err := os.Executable()
				if err != nil {
					return err
				}
				listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", listen)
				if err != nil {
					return err
				}
				defer listener.Close()
				logs, err := startComposeLogRelay(program, cmd.ErrOrStderr())
				if err != nil {
					return err
				}
				defer logs.close()
				coreDir := filepath.Join(dir, "core")
				environment := supervisorCoreEnvironment(os.Environ())
				triggerEnvironment := supervisorTriggerEnvironment(os.Environ())
				configToken := rand.Text()
				prepare := func(startup context.Context, origin, generation string) (childproc.Spec, error) {
					initialized, err := coreserver.ComponentConfigInitialized(coreDir)
					if err != nil {
						return childproc.Spec{}, model.Problem("invalid_argument", "cannot inspect Core configuration")
					}
					deadline, _ := startup.Deadline()
					input := managedCoreConfig{Token: configToken, Deadline: deadline}
					if !initialized {
						data, err := readPrivateRegularFile(configPath, corehttp.MaxConfigBytes, false)
						if err != nil {
							return childproc.Spec{}, model.Problem("invalid_argument", "cannot read Core configuration")
						}
						config, err := coreserver.LoadSupervisorConfig(configPath, bytes.NewReader(data), origin, coreDir, generation)
						if err != nil {
							return childproc.Spec{}, err
						}
						if err := config.CheckCoreInputs(); err != nil {
							return childproc.Spec{}, err
						}
						if err := config.Massd.Probe(startup); err != nil {
							return childproc.Spec{}, err
						}
						input.Seed = string(data)
					}
					data, err := json.Marshal(input)
					if err != nil {
						return childproc.Spec{}, err
					}
					args := []string{managedCoreEntry, "--config", configPath, "--supervisor-origin", origin,
						"--supervisor-core-dir", coreDir, "--supervisor-generation", generation}
					return childproc.Spec{
						Program: program, Args: append(args, managedParentArgs()...), Input: data,
						Env: environment, LiveLogs: logs.LogPipe, TermGrace: composeCoreShutdownTimeout,
					}, nil
				}
				output := cmd.OutOrStdout()
				if parent != nil {
					output = parent.Output(output)
				}
				return supervisor.Run(ctx, listener, supervisor.Config{
					StateDir: dir, Token: token, StartupTimeout: timeout, PrepareCore: prepare,
					CoreConfigToken: configToken,
					OfflineCoreConfig: func(origin string, update *corehttp.ConfigUpdate) (corehttp.ConfigView, error) {
						return offlineCoreConfiguration(coreDir, configPath, origin, update)
					},
					Triggers: triggers,
					PrepareTrigger: func(_ context.Context, spec supervisor.TriggerSpec, id, origin, generation, controlToken string) (childproc.Spec, error) {
						credential, err := (coreserver.Config{DataDir: coreDir}).ReadTriggerToken()
						if err != nil {
							return childproc.Spec{}, err
						}
						data, err := json.Marshal(managedTriggerConfig{Token: controlToken, CoreCredential: credential, OperatorHash: sha256.Sum256([]byte(token))})
						if err != nil {
							return childproc.Spec{}, err
						}
						args := []string{supervisedTriggerEntry, id, spec.Kind, spec.Seed, dir, origin, generation}
						return childproc.Spec{Program: program, Args: append(args, managedParentArgs()...), Input: data,
							Env: triggerEnvironment, LiveLogs: logs.LogPipe, TermGrace: triggerShutdownTimeout}, nil
					},
					OfflineTriggerConfig: func(spec supervisor.TriggerSpec, id, origin string, update *corehttp.ConfigUpdate) (corehttp.ConfigView, error) {
						return offlineTriggerConfiguration(dir, id, spec, origin, update)
					},
				}, output)
			})
		},
	}
	command.Flags().StringVar(&configPath, "config", "", "Core YAML configuration file")
	command.Flags().StringVar(&dir, "state-dir", "", "New or existing private Supervisor deployment directory")
	command.Flags().StringVar(&listen, "listen", supervisorListen, "Stable loopback HTTP listener")
	command.Flags().StringVar(&tokenFile, "token-file", "", "Private management Bearer credential file")
	command.Flags().StringArrayVar(&triggerFlags, "trigger", nil, "Declare one Trigger as ID:KIND:CONFIG (repeatable)")
	command.Flags().DurationVar(&timeout, "startup-timeout", composeCoreStartupTimeout, "Deadline to connect to MASS and observe Core readiness")
	command.Flags().IntVar(&parentPID, managedParentFlag, 0, "Expected direct parent PID")
	_ = command.Flags().MarkHidden(managedParentFlag)
	for _, name := range []string{"config", "state-dir", "token-file"} {
		_ = command.MarkFlagRequired(name)
	}
	return command
}

func supervisorCoreEnvironment(environment []string) []string {
	var allowed []string
	for _, entry := range environment {
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case "HOME", "PATH", "TMPDIR", "XDG_CONFIG_HOME", "CODEX_HOME", "CLAUDE_CONFIG_DIR",
			"SSL_CERT_FILE", "SSL_CERT_DIR", "GORACE":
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
		case "HOME", "PATH", "TMPDIR", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "SSL_CERT_FILE", "SSL_CERT_DIR", "GORACE":
			allowed = append(allowed, entry)
		}
	}
	return allowed
}

func newDeployment() *cobra.Command {
	var endpoint, tokenFile, requestID string
	command := &cobra.Command{Use: "deployment", Short: "Read or change Supervisor deployment intent"}
	command.PersistentFlags().StringVar(&endpoint, "endpoint", "http://"+supervisorListen, "Supervisor HTTP endpoint")
	command.PersistentFlags().StringVar(&tokenFile, "token-file", "", "Private management Bearer credential file")
	_ = command.MarkPersistentFlagRequired("token-file")
	for _, action := range []struct{ name, method, path string }{
		{"status", http.MethodGet, "/status"},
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
	} {
		var expectedRevision uint64
		var inputPath string
		trigger := !strings.HasPrefix(action.path, "/")
		save := action.method == http.MethodPut
		apply := strings.HasPrefix(action.name, "apply-")
		requestKey := strings.HasPrefix(action.name, "restart-") || apply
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
			token, err := coreserver.ReadOperatorToken(tokenFile)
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
			request, err := http.NewRequestWithContext(cmd.Context(), action.method, origin.String()+supervisor.APIPrefix+path, body)
			if err != nil {
				return err
			}
			request.Header.Set("Authorization", "Bearer "+token)
			if payload != nil {
				request.Header.Set("Content-Type", "application/json")
			}
			if requestKey {
				request.Header.Set("Idempotency-Key", requestID)
			}
			client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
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
			subcommand.Flags().StringVar(&requestID, "request-id", "", "Stable ID for deduplicating restart or apply retries")
			_ = subcommand.MarkFlagRequired("request-id")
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
