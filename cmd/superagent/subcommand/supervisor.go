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
	var timeout time.Duration
	var parentPID int
	command := &cobra.Command{
		Use: "supervisor", Short: "Manage a deployment with an external MASS daemon", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return componentSignals(cmd, cmd.Flags().Changed(managedParentFlag), parentPID, composeCoreShutdownTimeout+10*time.Second, func(ctx context.Context, parent *childproc.Parent) error {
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
				}, output)
			})
		},
	}
	command.Flags().StringVar(&configPath, "config", "", "Core YAML configuration file")
	command.Flags().StringVar(&dir, "state-dir", "", "New or existing private Supervisor deployment directory")
	command.Flags().StringVar(&listen, "listen", supervisorListen, "Stable loopback HTTP listener")
	command.Flags().StringVar(&tokenFile, "token-file", "", "Private management Bearer credential file")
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
	} {
		var expectedRevision uint64
		var inputPath string
		subcommand := &cobra.Command{Use: action.name, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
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
			switch action.name {
			case "save-core-config":
				data, err := readPrivateRegularFile(inputPath, corehttp.MaxConfigBytes, false)
				if err != nil {
					return err
				}
				payload = corehttp.ConfigUpdate{ExpectedRevision: &expectedRevision, ConfigYAML: string(data)}
			case "apply-core-config":
				payload = corehttp.ConfigApply{ExpectedRevision: &expectedRevision}
			}
			if payload != nil {
				data, err := json.Marshal(payload)
				if err != nil {
					return err
				}
				body = bytes.NewReader(data)
			}
			request, err := http.NewRequestWithContext(cmd.Context(), action.method, origin.String()+supervisor.APIPrefix+action.path, body)
			if err != nil {
				return err
			}
			request.Header.Set("Authorization", "Bearer "+token)
			if payload != nil {
				request.Header.Set("Content-Type", "application/json")
			}
			if action.name == "restart-core" || action.name == "apply-core-config" {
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
		if action.name == "restart-core" || action.name == "apply-core-config" {
			subcommand.Flags().StringVar(&requestID, "request-id", "", "Stable ID for deduplicating restart retries")
			_ = subcommand.MarkFlagRequired("request-id")
		}
		if action.name == "save-core-config" || action.name == "apply-core-config" {
			subcommand.Flags().Uint64Var(&expectedRevision, "expected-revision", 0, "Expected saved Core configuration revision")
			_ = subcommand.MarkFlagRequired("expected-revision")
		}
		if action.name == "save-core-config" {
			subcommand.Flags().StringVar(&inputPath, "file", "", "Replacement Core YAML (credential references only)")
			_ = subcommand.MarkFlagRequired("file")
		}
		command.AddCommand(subcommand)
	}
	return command
}
