package subcommand

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
)

func TestComposeConfigFlag(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		failure string
	}{
		{[]string{"compose"}, "required flag(s) \"config\""},
		{[]string{"compose", "--massd-bin", "massd"}, "unknown flag: --massd-bin"},
		{[]string{"compose", "--core-config", "core.yaml"}, "unknown flag: --core-config"},
	} {
		command := New()
		command.SetArgs(tc.args)
		require.ErrorContains(t, command.Execute(), tc.failure)
	}
}

func TestComposeConfigurationDocument(t *testing.T) {
	valid := "core: {listen: 127.0.0.1:0}\n"
	c, err := decodeComposeConfig(strings.NewReader(valid))
	require.NoError(t, err)
	require.YAMLEq(t, "listen: 127.0.0.1:0", string(c.core))
	require.Empty(t, c.triggers)
	require.Zero(t, c.watchdogInterval)
	c, err = decodeComposeConfig(strings.NewReader(valid + "triggers: {github: {accountId: fake-account}, dws: {source: dws}}\nwatchdog: {interval: 10m}\n"))
	require.NoError(t, err)
	require.YAMLEq(t, "accountId: fake-account", string(c.triggers["github"]))
	require.YAMLEq(t, "source: dws", string(c.triggers["dws"]))
	require.Equal(t, 10*time.Minute, c.watchdogInterval)
	const secret = "PRIVATE-FIXTURE-CONFIG-VALUE"
	for _, tc := range []struct {
		name, input, failure string
	}{
		{"removed massd section", valid + "massd: {}", "unknown Compose configuration section at line 2"},
		{"removed exporter section", valid + "exporter: {}", "unknown Compose configuration section at line 2"},
		{"missing core", "triggers: {}", "missing core configuration"},
		{"unknown", valid + secret + ": {}", "unknown Compose configuration section at line 2"},
		{"duplicate section", valid + "core: {}\n", "duplicate key at line 2"},
		{"duplicate component key", "core: {listen: " + secret + ", Listen: ''}", "core configuration contains a duplicate key at line 1"},
		{"duplicate item key", "core: {readAllowedHosts: [{name: " + secret + ", name: duplicate}]}", "core configuration contains a duplicate key at line 1"},
		{"nonmapping root", "- " + secret, "compose configuration must be a mapping"},
		{"null section", "core: null", "core configuration must be a mapping"},
		{"nonmapping section", "core: " + secret, "core configuration must be a mapping"},
		{"nonstring key", "core: {0: " + secret + "}", "core configuration requires string keys at line 1"},
		{"trigger section scalar", valid + "triggers: " + secret, "triggers configuration must be a mapping"},
		{"unknown trigger", valid + "triggers: {" + secret + ": {}}", "unknown triggers configuration section at line 2"},
		{"duplicate trigger", valid + "triggers: {dws: {}, DWS: {}}", "triggers configuration contains a duplicate key at line 2"},
		{"trigger component null", valid + "triggers: {github: null}", "triggers.github configuration must be a mapping"},
		{"trigger duplicate nested field", valid + "triggers: {dws: {direct: {prompt: " + secret + ", Prompt: ''}}}", "triggers.dws configuration contains a duplicate key at line 2"},
		{"watchdog missing interval", valid + "watchdog: {}", "watchdog.interval must be a positive duration string"},
		{"watchdog null", valid + "watchdog: null", "watchdog configuration must be a mapping"},
		{"watchdog duplicate interval", valid + "watchdog: {interval: 10m, interval: 1h}", "watchdog configuration contains a duplicate key"},
		{"watchdog unknown field", valid + "watchdog: {interval: 1m, unused: " + secret + "}", "unknown watchdog configuration field"},
		{"watchdog invalid duration", valid + "watchdog: {interval: " + secret + "}", "watchdog.interval must be a positive duration string"},
		{"watchdog numeric duration", valid + "watchdog: {interval: 10}", "watchdog.interval must be a positive duration string"},
		{"watchdog zero duration", valid + "watchdog: {interval: 0s}", "watchdog.interval must be a positive duration string"},
		{"watchdog negative duration", valid + "watchdog: {interval: -1s}", "watchdog.interval must be a positive duration string"},
		{"second document", valid + "---\n" + secret, "one YAML document"},
		{"malformed YAML", "core: [" + secret + "\n", "cannot read Compose configuration as YAML"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodeComposeConfig(strings.NewReader(tc.input))
			require.ErrorContains(t, err, tc.failure)
			require.NotContains(t, err.Error(), secret)
		})
	}
}

func TestComposePreservesGitHubReplyConfiguration(t *testing.T) {
	const auth = "auth: {tokenEnv: TEST_GITHUB_CREDENTIAL}"
	for _, tc := range []struct {
		name, repos string
	}{
		{name: "omitted switch", repos: "repos: [{repo: example/demo}]"},
		{name: "explicit true", repos: "repos: [{repo: example/demo, replyEnabled: true}]"},
		{name: "explicit false", repos: "repos: [{repo: example/demo, replyEnabled: false}]"},
		{name: "empty repos", repos: "repos: []"},
		{name: "omitted repos"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := "core: {}\ntriggers:\n  github:\n    " + auth + "\n    " + tc.repos + "\n"
			config, err := decodeComposeConfig(strings.NewReader(input))
			require.NoError(t, err)
			require.Contains(t, config.triggers, "github")
			require.YAMLEq(t, auth+"\n"+tc.repos, string(config.triggers["github"]))
		})
	}
}

func TestComposeRejectsUnknownCoreFields(t *testing.T) {
	for _, value := range []string{"null", "{}", "PRIVATE-FIXTURE-CONFIG-VALUE"} {
		path := filepath.Join(t.TempDir(), "stack.yaml")
		data := "core: {listen: '127.0.0.1:0', unused: " + value + "}\n"
		require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
		command := New()
		command.SetArgs([]string{"compose", "--config", path})
		err := command.Execute()
		require.ErrorContains(t, err, "core configuration: invalid_argument: configuration contains unknown or invalid fields")
		require.NotContains(t, err.Error(), "PRIVATE-FIXTURE-CONFIG-VALUE")
	}
}

func TestComposePathResolution(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	t.Setenv("HOME", home)
	configDir := filepath.Join(dir, "config")
	require.NoError(t, os.Mkdir(configDir, 0o700))
	configFile := filepath.Join(configDir, "stack.yaml")
	options := "triggers: {github: {auth: {tokenEnv: GH_TOKEN}}}\n"
	for _, test := range []struct {
		name, input, root string
		override          map[string]string
	}{
		{"home default", "core: {}\n" + options, filepath.Join(home, ".mass", "superagent"), nil},
		{"relative root", "rootDir: ./isolated/../state\ncore: {}\n" + options, filepath.Join(configDir, "state"), nil},
		{"absolute root", "rootDir: " + dir + "/absolute\ncore: {}\n" + options, filepath.Join(dir, "absolute"), nil},
		{
			"core only override", "rootDir: ~/state\ncore: {dataDir: ../alternate}\n" + options, filepath.Join(home, "state"),
			map[string]string{coreDataField: filepath.Join(dir, "alternate")},
		},
		{
			"all overrides", `rootDir: ~/state
core:
  dataDir: ./alternate
  sessions: {router: {workspace: ../work}}
triggers: {github: {StateFile: ./custom/github.db, auth: {tokenEnv: GH_TOKEN}}}
`, filepath.Join(home, "state"),
			map[string]string{
				coreDataField:    filepath.Join(configDir, "alternate"),
				routerField:      filepath.Join(dir, "work"),
				githubStateField: filepath.Join(configDir, "custom", "github.db"),
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(configFile, []byte(test.input), 0o600))
			config, err := loadComposeConfig(configFile)
			require.NoError(t, err)
			paths, err := config.resolvePaths(configFile)
			require.NoError(t, err)
			require.Equal(t, test.root, paths.root)
			expected := map[string]string{
				coreDataField:    filepath.Join(test.root, "data"),
				routerField:      filepath.Join(test.root, "router-workspace"),
				githubStateField: filepath.Join(test.root, "trigger-state", "github.sqlite"),
			}
			maps.Copy(expected, test.override)
			require.Len(t, paths.outputs, len(expected))
			for _, output := range paths.outputs {
				require.Equal(t, expected[output.field], output.path)
				require.NoDirExists(t, output.directory())
			}
			operator, err := loadOperatorCoreConfig(configFile)
			require.NoError(t, err)
			require.Equal(t, expected[coreDataField], operator.DataDir)
			require.Equal(t, expected[routerField], operator.Sessions.Router.Workspace)
			children, err := prepareComposeTriggers(configFile, config.triggers, operator)
			require.NoError(t, err)
			require.Len(t, children, 1)
			require.Equal(t, expected[githubStateField], children[0].binding.DatabasePath)
			require.NoDirExists(t, operator.DataDir)
		})
	}
}

func TestComposeInvalidPaths(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stack.yaml")
	for _, test := range []struct{ field, format string }{
		{"rootDir", "core: {}\nrootDir: %s\n"},
		{coreDataField, "core: {dataDir: %s}\n"},
		{routerField, "core: {sessions: {router: {workspace: %s}}}\n"},
		{githubStateField, "core: {}\ntriggers: {github: {stateFile: %s}}\n"},
	} {
		t.Run(test.field, func(t *testing.T) {
			for _, value := range []string{`""`, `"  "`, "~user/state", "null", "false", "123", "[]", "{}", `"path\0name"`} {
				config, err := decodeComposeConfig(strings.NewReader(fmt.Sprintf(test.format, value)))
				if err == nil {
					_, err = config.resolvePaths(path)
				}
				require.ErrorContains(t, err, test.field, "value: %s", value)
			}
		})
	}
	t.Setenv("HOME", "")
	config, err := decodeComposeConfig(strings.NewReader("core: {}\n"))
	require.NoError(t, err)
	_, err = config.resolvePaths(path)
	require.ErrorContains(t, err, "rootDir: cannot resolve an absolute home directory")
}

func TestComposePreparePaths(t *testing.T) {
	for _, test := range []struct {
		name, legacy, field string
	}{
		{"core database", "superagent-core-data/core.sqlite", coreDataField},
		{"router workspace", "separate/router-workspace/", routerField},
		{"github WAL", "trigger-state/github.sqlite-wal", githubStateField},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "stack.yaml")
			old := filepath.Join(dir, test.legacy)
			if strings.HasSuffix(test.legacy, "/") {
				require.NoError(t, os.MkdirAll(old, 0o700))
				old = filepath.Join(old, "session")
			}
			require.NoError(t, os.MkdirAll(filepath.Dir(old), 0o700))
			require.NoError(t, os.WriteFile(old, []byte("legacy state"), 0o600))
			core := "core: {}\n"
			if test.field == routerField {
				core = "core: {dataDir: ./separate}\n"
			}
			raw := "rootDir: ./new\n" + core + "triggers: {github: {}}\n"
			config, err := decodeComposeConfig(strings.NewReader(raw))
			require.NoError(t, err)
			paths, err := config.resolvePaths(path)
			require.NoError(t, err)
			require.ErrorContains(t, paths.prepare(path), test.field+": previous default contains state")
			require.NoDirExists(t, paths.root)
			preserved, err := os.ReadFile(old)
			require.NoError(t, err)
			require.Equal(t, "legacy state", string(preserved))
		})
	}

	t.Run("physically equivalent and idempotent", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "stack.yaml")
		require.NoError(t, os.Mkdir(filepath.Join(dir, "trigger-state"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "trigger-state", "github.sqlite"), nil, 0o600))
		require.NoError(t, os.Symlink(dir, filepath.Join(dir, "root-alias")))
		config, err := decodeComposeConfig(strings.NewReader(`rootDir: ./root-alias
core: {dataDir: ./separate}
triggers: {github: {}}
`))
		require.NoError(t, err)
		paths, err := config.resolvePaths(path)
		require.NoError(t, err)
		for range 2 {
			require.NoError(t, paths.prepare(path))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "separate", "core.sqlite"), nil, 0o600))
		}
		for _, name := range []string{"separate", "router-workspace"} {
			info, err := os.Stat(filepath.Join(dir, name))
			require.NoError(t, err)
			require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
		}
	})

	t.Run("do not change existing directory modes", func(t *testing.T) {
		dir := t.TempDir()
		root := filepath.Join(dir, "root")
		workspace := filepath.Join(root, "router-workspace")
		require.NoError(t, os.MkdirAll(workspace, 0o700))
		require.NoError(t, os.Chmod(workspace, 0o755))
		config, err := decodeComposeConfig(strings.NewReader("rootDir: ./root\ncore: {}\n"))
		require.NoError(t, err)
		path := filepath.Join(dir, "stack.yaml")
		paths, err := config.resolvePaths(path)
		require.NoError(t, err)
		require.NoError(t, paths.prepare(path))
		info, err := os.Stat(workspace)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o755), info.Mode().Perm())
	})

	for _, test := range []struct{ name, target, failure string }{
		{"escape", "..", "derived path escapes rootDir"},
		{"alias root", ".", "derived path escapes rootDir"},
		{"dangling", "missing", "cannot resolve path"},
		{"loop", "router-workspace", "cannot resolve path"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			root := filepath.Join(dir, "root")
			require.NoError(t, os.Mkdir(root, 0o700))
			require.NoError(t, os.Symlink(test.target, filepath.Join(root, "router-workspace")))
			config, err := decodeComposeConfig(strings.NewReader("rootDir: ./root\ncore: {}\n"))
			require.NoError(t, err)
			path := filepath.Join(dir, "stack.yaml")
			paths, err := config.resolvePaths(path)
			require.NoError(t, err)
			require.ErrorContains(t, paths.prepare(path), routerField+": "+test.failure)
			require.NoDirExists(t, filepath.Join(root, "data"))
		})
	}
}

func TestComposeTriggerCredentialPathConflicts(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stack.yaml")
	for _, tc := range []struct {
		name, stateFile, owner string
		configure              func(*coreserver.Config)
	}{
		{
			name:      "massd token",
			stateFile: filepath.Join(dir, "massd.token"),
			owner:     "core.massd.tokenFile",
			configure: func(c *coreserver.Config) {
				c.Massd = &coreserver.MassdConfig{TokenFile: filepath.Join(dir, "massd.token")}
			},
		},
		{
			name:      "metrics credential",
			stateFile: filepath.Join(dir, "metrics.token"),
			owner:     "core.metricsQuery.credentialFile",
			configure: func(c *coreserver.Config) {
				c.MetricsQuery = &coreserver.MetricsQueryConfig{CredentialFile: filepath.Join(dir, "metrics.token")}
			},
		},
		{
			name:      "trace credential",
			stateFile: filepath.Join(dir, "trace.token"),
			owner:     "core.traceQuery.credentialFile",
			configure: func(c *coreserver.Config) {
				c.TraceQuery = &coreserver.TraceQueryConfig{CredentialFile: filepath.Join(dir, "trace.token")}
			},
		},
		{
			name:      "cua ca",
			stateFile: filepath.Join(dir, "cua-ca.pem"),
			owner:     "core.remoteComputer.cua.caFile",
			configure: func(c *coreserver.Config) {
				c.RemoteComputer = &coreserver.RemoteComputerConfig{CUA: coreserver.CUAConfig{CAFile: filepath.Join(dir, "cua-ca.pem")}}
			},
		},
		{
			name:      "cua admin token",
			stateFile: filepath.Join(dir, "cua-admin.token"),
			owner:     "core.remoteComputer.cua.auth.adminTokenFile",
			configure: func(c *coreserver.Config) {
				c.RemoteComputer = &coreserver.RemoteComputerConfig{CUA: coreserver.CUAConfig{Auth: coreserver.CUAAuthConfig{AdminTokenFile: filepath.Join(dir, "cua-admin.token")}}}
			},
		},
		{
			name:      "cua access token",
			stateFile: filepath.Join(dir, "cua-access.token"),
			owner:     "core.remoteComputer.cua.auth.accessTokenFile",
			configure: func(c *coreserver.Config) {
				c.RemoteComputer = &coreserver.RemoteComputerConfig{CUA: coreserver.CUAConfig{Auth: coreserver.CUAAuthConfig{AccessTokenFile: filepath.Join(dir, "cua-access.token")}}}
			},
		},
		{
			name:      "github token",
			stateFile: filepath.Join(dir, "github.token"),
			owner:     "triggers.github.auth.tokenFile",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := coreserver.Config{
				Listen:  "127.0.0.1:0",
				DataDir: filepath.Join(dir, "core-state"),
			}
			source.Sessions.Router.Workspace = filepath.Join(dir, "router-workspace")
			if tc.configure != nil {
				tc.configure(&source)
			}
			section := fmt.Sprintf("auth: {tokenFile: %q}\nstateFile: %q\n", filepath.Join(dir, "github.token"), tc.stateFile)
			_, err := prepareComposeTriggers(path, map[string][]byte{triggerGitHub: []byte(section)}, source)
			require.ErrorContains(t, err, tc.owner+" conflicts with triggers.github state database")
		})
	}
}

func TestComposeRejectsInvalidExternalMASS(t *testing.T) {
	for _, tc := range []struct{ config, errorText string }{
		{"{}", "massd.endpoint must be a ws/wss MASS endpoint"},
		{"{tokenFile: ./source.token}", "massd.endpoint must be a ws/wss MASS endpoint"},
		{"{endpoint: http://127.0.0.1:24368}", "massd.endpoint must be a ws/wss MASS endpoint"},
		{"{embedded: {}}", "massd configuration contains unknown or invalid fields"},
	} {
		t.Run(tc.config, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "stack.yaml")
			data := `core:
  listen: 127.0.0.1:0
  dataDir: ./core-state
  externalURL: http://127.0.0.1:24370
  massd: ` + tc.config + "\n"
			require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
			command := New()
			command.SetArgs([]string{"compose", "--config", path})
			require.ErrorContains(t, command.Execute(), tc.errorText)
			require.NoDirExists(t, filepath.Join(dir, "core-state"))
		})
	}
}

func TestCoreStartupAndReadiness(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/readyz" || r.Header.Get("Authorization") != "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	endpoint := server.URL
	child := startStubCore(t, fmt.Sprintf("printf '%%s\\n' '{\"status\":\"ready\",\"endpoint\":%q}'\nexec /bin/sleep 10\n", endpoint))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	actual, err := child.waitReady(ctx, parseFixtureCoreStartup, "/readyz")
	require.NoError(t, err)
	require.Equal(t, endpoint, actual)
	require.GreaterOrEqual(t, requests.Load(), int32(2))
	require.NoError(t, child.stop(time.Second))
	require.Equal(t, syscall.SIGTERM, child.cmd.ProcessState.Sys().(syscall.WaitStatus).Signal())
}

func TestCoreStartupFailures(t *testing.T) {
	for _, tc := range []struct {
		name, script, failure string
		deadline              time.Duration
		exitCode              int
	}{
		{name: "early exit", script: "exit 42", failure: "core exited unexpectedly: exit status 42", deadline: 5 * time.Second, exitCode: 42},
		{name: "invalid startup output", script: "printf 'invalid\\n'; exec /bin/sleep 10", failure: "invalid core startup record", deadline: 5 * time.Second},
		{name: "startup timeout", script: "exec /bin/sleep 10", failure: "waiting for core startup: context deadline exceeded", deadline: 500 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			child := startStubCore(t, tc.script)
			if tc.exitCode != 0 {
				// Hold the startup pipe open so waitReady observes the exit before EOF.
				require.NoError(t, child.stdout.Close())
				reader, writer, err := os.Pipe()
				require.NoError(t, err)
				child.stdout = reader
				t.Cleanup(func() {
					require.NoError(t, writer.Close())
					if child.readDone != nil {
						<-child.readDone
					}
				})
			}
			ctx, cancel := context.WithTimeout(t.Context(), tc.deadline)
			defer cancel()
			_, err := child.waitReady(ctx, parseFixtureCoreStartup, "/readyz")
			require.ErrorContains(t, err, tc.failure)
			if tc.exitCode != 0 {
				select {
				case <-child.done:
					require.Equal(t, tc.exitCode, child.cmd.ProcessState.ExitCode())
				case <-ctx.Done():
					t.Fatal("core process was not reaped")
				}
			}
		})
	}
}

func TestCoreReadinessTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	endpoint := server.URL
	child := startStubCore(t, fmt.Sprintf("printf '%%s\\n' '{\"status\":\"ready\",\"endpoint\":%q}'\nexec /bin/sleep 30\n", endpoint))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := child.waitReady(ctx, parseFixtureCoreStartup, "/readyz")
	require.ErrorContains(t, err, "waiting for core readiness: context deadline exceeded")
}

func TestCoreForcedShutdownWaitsForExit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	endpoint := server.URL
	child := startStubCore(t, fmt.Sprintf("trap '' TERM\nprintf '%%s\\n' '{\"status\":\"ready\",\"endpoint\":%q}'\nexec /bin/sleep 10\n", endpoint))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := child.waitReady(ctx, parseFixtureCoreStartup, "/readyz")
	require.NoError(t, err)
	require.ErrorContains(t, child.stop(10*time.Millisecond), "core exceeded shutdown timeout")
	require.NotNil(t, child.cmd.ProcessState)
}

func TestComposeStartupWildcardEndpoints(t *testing.T) {
	for _, tc := range []struct {
		listen, reported, expected string
	}{
		{"0.0.0.0:0", "http://0.0.0.0:12111", "http://127.0.0.1:12111"},
		{"0.0.0.0:0", "http://[::]:12111", "http://127.0.0.1:12111"},
		{"[::]:0", "http://[::]:12111", "http://[::1]:12111"},
	} {
		record := fmt.Appendf(nil, `{"status":"ready","endpoint":%q}`, tc.reported)
		actual, err := coreStartupEndpoint(record, tc.listen)
		require.NoError(t, err)
		require.Equal(t, tc.expected, actual.String())
	}
}

func parseFixtureCoreStartup(line []byte) (*url.URL, error) {
	return coreStartupEndpoint(line, "127.0.0.1:0")
}

func startStubCore(t *testing.T, script string) *childProcess {
	t.Helper()
	dir := t.TempDir()
	binary := filepath.Join(dir, "core")
	require.NoError(t, os.WriteFile(binary, []byte("#!/bin/sh\n"+script+"\n"), 0o700))
	cmd := exec.CommandContext(context.Background(), binary)
	cmd.Stderr = io.Discard
	child, err := startChild("core", cmd)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, child.stop(time.Second))
		require.NotNil(t, child.cmd.ProcessState)
	})
	return child
}
