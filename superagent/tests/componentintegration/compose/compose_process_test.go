package compose_test

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/cmd/superagent/subcommand"
	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/massd"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/superagent/triggers/pkg/github"
)

const (
	composeFixtureDir   = "TEST_COMPOSE_FIXTURE_DIR"
	composeCoreTokenEnv = "SUPERAGENT_TRIGGER_TOKEN"
	composeGitHubEnv    = "TEST_GITHUB_CREDENTIAL"
	composeGitHubConfig = "  github:\n    auth: {tokenEnv: " + composeGitHubEnv + "}\n"
	composeTriggerToken = "fixture-trigger-credential-shared-across-adapters"
	composeGitHubToken  = "fixture-github-graphql-credential"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "watchdog", "__compose-log-relay":
			os.Exit(subcommand.Execute())
		}
	}
	if dir := os.Getenv(composeFixtureDir); dir != "" && len(os.Args) > 1 {
		os.Exit(runComposeFixture(dir, os.Args[1:]))
	}
	os.Exit(m.Run())
}

type composeFixtureEvent struct {
	Name         string
	PID          int
	Parent       int
	Args         []string
	Env          [2]bool
	TriggerToken bool
}

func composeTokenPath(dir, file string) string {
	return filepath.Join(dir, "core-state", "credentials", file)
}

func recordComposeEvent(dir, name string) {
	data, _ := os.ReadFile(composeTokenPath(dir, "triggers.token"))
	token := strings.TrimSpace(string(data))
	f, err := os.OpenFile(filepath.Join(dir, "events.ndjson"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		panic(err)
	}
	defer f.Close()
	err = json.NewEncoder(f).Encode(composeFixtureEvent{
		Name: name, PID: os.Getpid(), Parent: os.Getppid(), Args: os.Args[1:],
		Env:          [2]bool{os.Getenv(composeCoreTokenEnv) != "", os.Getenv(composeGitHubEnv) != ""},
		TriggerToken: token != "" && os.Getenv(composeCoreTokenEnv) == token,
	})
	if err != nil {
		panic(err)
	}
}

func runComposeFixture(dir string, args []string) int {
	switch args[0] {
	case "compose":
		return subcommand.Execute()
	case "serve", "__managed-core":
		if args[0] == "__managed-core" && os.Getenv("TEST_COMPOSE_CORE_FIXTURE") != "" {
			path := composeTokenPath(dir, "triggers.token")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				panic(err)
			}
			for _, file := range []string{"triggers.token", "admin.token"} {
				token := composeTriggerToken
				if file == "admin.token" {
					token = strings.Repeat("a", 48)
				}
				if err := os.WriteFile(composeTokenPath(dir, file), []byte(token), 0o600); err != nil {
					panic(err)
				}
			}
			return runComposeHTTPFixture(dir, "core")
		}
		recordComposeEvent(dir, "core:start")
		if args[0] == "__managed-core" && os.Getenv("TEST_COMPOSE_HOLD_CORE_PARENT_CHECK") != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			released := awaitComposeFile(ctx, filepath.Join(dir, "core-parent-check-release"))
			cancel()
			if !released {
				return 1
			}
			if err := subcommand.New().Execute(); err != nil {
				if writeErr := os.WriteFile(filepath.Join(dir, "core-parent-check-error"), []byte(err.Error()), 0o600); writeErr != nil {
					panic(writeErr)
				}
				recordComposeEvent(dir, "core:parent-rejected")
				return 1
			}
			return 0
		}
		if os.Getenv("TEST_COMPOSE_CORE_GROUP_HELPER") != "" {
			self, err := os.Executable()
			if err != nil {
				panic(err)
			}
			helper := exec.CommandContext(context.Background(), self, "group-helper")
			helper.Stdout, helper.Stderr = os.Stdout, os.Stderr
			if err := helper.Start(); err != nil {
				panic(err)
			}
			go func() { _ = helper.Wait() }()
		}
		if marker := os.Getenv("TEST_COMPOSE_LOG_MARKER"); marker != "" {
			fmt.Fprintln(os.Stderr, marker)
		}
		code := subcommand.Execute()
		recordComposeEvent(dir, "core:stop")
		return code
	case "__managed-triggers":
		role := args[1] + ":" + args[2]
		if role == "github:serve" {
			return runComposeHTTPFixture(dir, "github")
		}
		recordComposeEvent(dir, role)
		if role == "dws:serve" && os.Getenv("TEST_COMPOSE_INVALID_DWS_DATABASE_ON_SERVE") != "" {
			stateDir := filepath.Join(dir, "trigger-state")
			if err := os.MkdirAll(stateDir, 0o700); err != nil {
				panic(err)
			}
			if err := os.WriteFile(filepath.Join(stateDir, "dws.sqlite"), []byte("invalid SQLite fixture"), 0o600); err != nil {
				panic(err)
			}
		}
		if role == "github:check" {
			// The Trigger process tests exercise the actual HTTP preflight.
			// This fixture verifies Compose's isolated configuration and wiring.
			path, endpoint := slices.Index(args, "--config"), slices.Index(args, "--compose-core-endpoint")
			if path < 0 || endpoint < 0 {
				return 1
			}
			input := bufio.NewReader(os.Stdin)
			token, err := input.ReadString('\n')
			if err != nil || token != composeGitHubToken+"\n" {
				return 1
			}
			_, err = github.Load(args[path+1], input, args[endpoint+1])
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			recordComposeEvent(dir, role+":stop")
			return 0
		}
		code := subcommand.Execute()
		recordComposeEvent(dir, role+":stop")
		return code
	case "--version", "event", "chat", "profile", "contact":
		return runComposeDWSFixture(dir, args)
	case "group-helper":
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
		defer stop()
		recordComposeEvent(dir, "group-helper:start")
		awaitComposeFile(ctx, filepath.Join(dir, "group-helper-release"))
		recordComposeEvent(dir, "group-helper:stop")
		return 0
	default:
		return 1
	}
}

func runComposeDWSFixture(dir string, args []string) int {
	switch {
	case args[0] == "--version":
		recordComposeEvent(dir, "dws-cli:preflight")
		if os.Getenv("TEST_COMPOSE_HOLD_DWS_PREFLIGHT") != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			if !awaitComposeFile(ctx, filepath.Join(dir, "dws-preflight-release")) {
				return 1
			}
		}
		if os.Getenv("TEST_COMPOSE_DWS_BAD_CLI") != "" {
			fmt.Fprintln(os.Stderr, "PRIVATE-FIXTURE")
			return 1
		}
		fmt.Println("dws version v1.0.0-fixture")
		return 0
	case args[len(args)-1] == "--help":
		fmt.Println("--flatten --profile --format --open-dingtalk-id --group --message-id --ref-sender --content --idempotency-key --yes --open-task-id --conversation-id --msg-id --msg-ids --emoji")
		return 0
	case args[0] == "profile" && args[1] == "list":
		fmt.Println(`{"currentProfile":"corp:fixture-dws"}`)
		return 0
	case args[0] == "contact" && args[1] == "user" && args[2] == "get-self":
		fmt.Println(`{"success":true,"result":[{"orgEmployeeModel":{"corpId":"corp","userId":"fixture-dws","openDingTalkId":"self"}}]}`)
		return 0
	case args[0] == "chat" && args[1] == "+conversation-info":
		fmt.Println(`{"success":true,"result":{"conversationInfo":{"openConversationId":"fixture-self-chat"}}}`)
		return 0
	case args[0] == "event":
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
		defer stop()
		recordComposeEvent(dir, "consumer:start")
		if awaitComposeFile(ctx, filepath.Join(dir, "consumer-ready")) {
			fmt.Fprintln(os.Stderr, "[event] ready event_key=user_im_message_receive_o2o fixture=true")
			if os.Getenv("TEST_COMPOSE_FEED_DWS") != "" {
				fmt.Println(`{"type":"user_im_message_receive_o2o","message_id":"last-message","conversation_id":"fixture-self-chat","sender_open_dingtalk_id":"self","content":"admit this message","event_time":1794761143211}`)
			}
			<-ctx.Done()
		}
		recordComposeEvent(dir, "consumer:stop")
		if err := os.WriteFile(filepath.Join(dir, "consumer-stopping"), nil, 0o600); err != nil {
			panic(err)
		}
		return 0
	default:
		return 1
	}
}

func awaitComposeFile(ctx context.Context, path string) bool {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(path); err == nil {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
}

func runComposeHTTPFixture(dir, name string) int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	config, err := io.ReadAll(os.Stdin)
	if err != nil || len(config) == 0 || strings.Contains(string(config), "\ntriggers:") {
		panic("expected one isolated configuration section")
	}
	listener, err := new(net.ListenConfig).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	server := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/readyz":
			w.WriteHeader(http.StatusOK)
		case "/status":
			w.Header().Set("Content-Type", "application/json")
			mode, _ := os.ReadFile(filepath.Join(dir, "github-status-mode"))
			switch string(mode) {
			case "wait":
				<-r.Context().Done()
			case "malformed":
				fmt.Fprintln(w, `{"source":"github","private":"fixture-private-github-status"}`)
			case "ready":
				fmt.Fprintln(w, `{"source":"github","notifications":{"state":"ready"},"repositories":{}}`)
			default:
				fmt.Fprintln(w, `{"source":"github","notifications":{"state":"stale","lastError":"fixture-private-github-status","nextAttemptAt":"2026-11-22T12:00:00Z"},"repositories":{}}`)
			}
		case "/apis/core/v1/trigger-messages":
			composeFixtureAdmission(dir, w, r)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})}
	go func() { _ = server.Serve(listener) }()
	recordComposeEvent(dir, name+":start")
	origin := "http://" + listener.Addr().String()
	switch name {
	case "github":
		if os.Getenv("TEST_COMPOSE_HOLD_GITHUB_STARTUP") == "" || awaitComposeFile(ctx, filepath.Join(dir, "github-startup-release")) {
			fmt.Printf("{\"status\":\"starting\",\"statusEndpoint\":%q}\n", origin)
		}
	case "core":
		fmt.Printf("{\"status\":\"ready\",\"endpoint\":%q}\n", origin)
	}
	<-ctx.Done()
	recordComposeEvent(dir, name+":stop")
	shutdown, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := server.Shutdown(shutdown); err != nil {
		return 1
	}
	return 0
}

func composeFixtureAdmission(dir string, w http.ResponseWriter, r *http.Request) {
	token, err := os.ReadFile(composeTokenPath(dir, "triggers.token"))
	if err != nil || r.Header.Get("Authorization") != "Bearer "+strings.TrimSpace(string(token)) || r.Method != http.MethodPost ||
		r.Header.Get("X-Superagent-Source") != "dws" || r.Header.Get("X-Superagent-Account-Id") != "fixture-dws" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil || !strings.Contains(string(body), "last-message") {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	recordComposeEvent(dir, "core:submission")
	switch os.Getenv("TEST_COMPOSE_CORE_FIXTURE") {
	case "wait-for-shutdown":
		if !awaitComposeFile(r.Context(), filepath.Join(dir, "consumer-stopping")) {
			return
		}
	case "unavailable":
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	recordComposeEvent(dir, "core:receipt")
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintln(w, `{"status":"accepted","messageId":"fixture-message","threadId":"fixture-thread","acceptedAt":"2026-11-22T10:00:00Z"}`)
}

// composeStartup is the public startup record emitted on stdout.
type composeStartup struct {
	Endpoint         string            `json:"endpoint"`
	MassdEndpoint    string            `json:"massdEndpoint"`
	Status           string            `json:"status"`
	TriggerEndpoints map[string]string `json:"triggerEndpoints"`
}

type composeProcess struct {
	cmd          *exec.Cmd
	stdout, logs string
	done         chan struct{}
	err          error
}

func startComposeFixture(t *testing.T, dir, yaml string, environment ...string) *composeProcess {
	t.Helper()
	self, err := os.Executable()
	require.NoError(t, err)
	environment = append(composeFixtureEnvironment(t, self, dir), environment...)
	return startComposeProcess(t, self, dir, yaml, environment...)
}

func composeFixtureEnvironment(t *testing.T, self, dir string) []string {
	t.Helper()
	binDir := t.TempDir()
	require.NoError(t, os.Symlink(self, filepath.Join(binDir, "dws")))
	gh := `#!/bin/sh
[ "$*" = "auth token --hostname github.com --user fixture-account" ] || exit 2
[ -z "$GH_TOKEN$GITHUB_TOKEN$SUPERAGENT_TRIGGER_TOKEN" ] || exit 3
printf 'gh\n' >> "$TEST_COMPOSE_FIXTURE_DIR/gh-calls"
printf '%s\n' '` + composeGitHubToken + `'
`
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "gh"), []byte(gh), 0o700))
	return []string{
		composeFixtureDir + "=" + dir,
		composeCoreTokenEnv + "=ignored-inherited-trigger-value",
		composeGitHubEnv + "=" + composeGitHubToken,
		"PATH=" + binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
	}
}

func startComposeProcess(t *testing.T, binary, dir, yaml string, environment ...string) *composeProcess {
	t.Helper()
	return startSuperagentProcess(t, binary, "compose", dir, yaml, environment...)
}

func startSuperagentProcess(t *testing.T, binary, mode, dir, yaml string, environment ...string) *composeProcess {
	t.Helper()
	if mode == "compose" {
		yaml = "rootDir: .\n" + yaml
	}
	return startSuperagentProcessFrom(t, binary, mode, dir, "", yaml, environment...)
}

func startSuperagentProcessFrom(t *testing.T, binary, mode, dir, cwd, yaml string, environment ...string) *composeProcess {
	t.Helper()
	stack := filepath.Join(dir, "stack.yaml")
	require.NoError(t, os.WriteFile(stack, []byte(yaml), 0o600))
	stdout, err := os.CreateTemp(dir, "stdout-")
	require.NoError(t, err)
	defer stdout.Close()
	stderr, err := os.CreateTemp(dir, "stderr-")
	require.NoError(t, err)
	defer stderr.Close()
	configArg := stack
	if cwd != "" {
		configArg, err = filepath.Rel(cwd, stack)
		require.NoError(t, err)
	}
	cmd := exec.CommandContext(context.WithoutCancel(t.Context()), binary, mode, "--config", configArg)
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), "GORACE=atexit_sleep_ms=0", "OTEL_TRACES_EXPORTER=none", "OTEL_METRICS_EXPORTER=none")
	cmd.Env = append(cmd.Env, environment...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	require.NoError(t, cmd.Start())
	p := &composeProcess{cmd: cmd, stdout: stdout.Name(), logs: stderr.Name(), done: make(chan struct{})}
	go func() {
		defer close(p.done)
		p.err = cmd.Wait()
	}()
	t.Cleanup(func() {
		select {
		case <-p.done:
		default:
			_ = cmd.Process.Signal(syscall.SIGTERM)
			select {
			case <-p.done:
			case <-time.After(30 * time.Second):
				_ = cmd.Process.Kill()
				<-p.done
				t.Error("Compose fixture did not stop")
			}
		}
		logs := readComposeFile(t, p.logs)
		for _, value := range []string{composeTriggerToken, composeGitHubToken, "DATA RACE"} {
			require.NotContains(t, logs, value)
			require.NotContains(t, readComposeFile(t, p.stdout), value)
		}
	})
	return p
}

func (p *composeProcess) wait(t *testing.T) error {
	t.Helper()
	select {
	case <-p.done:
		return p.err
	case <-time.After(30 * time.Second):
		t.Fatalf("Compose did not exit: %s", readComposeFile(t, p.logs))
		return nil
	}
}

func (p *composeProcess) startup(t *testing.T) composeStartup {
	t.Helper()
	return p.awaitStartup(t, 12*time.Second)
}

func (p *composeProcess) awaitStartup(t *testing.T, timeout time.Duration) composeStartup {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		var startup composeStartup
		data, _ := os.ReadFile(p.stdout)
		if json.Unmarshal(data, &startup) == nil && startup.Status == "ready" {
			return startup
		}
		var reason string
		select {
		case <-p.done:
			reason = fmt.Sprintf("Compose exited before publishing its startup record: %v", p.err)
		case <-deadline.C:
			reason = fmt.Sprintf("Compose did not publish its startup record within %s", timeout)
		case <-ticker.C:
			continue
		}
		t.Fatalf("%s\nstdout:\n%s\nstderr:\n%s", reason, readComposeFile(t, p.stdout), readComposeFile(t, p.logs))
	}
}

func readComposeFile(t *testing.T, file string) string {
	t.Helper()
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	return string(data)
}

func composeEvents(dir string) []composeFixtureEvent {
	data, _ := os.ReadFile(filepath.Join(dir, "events.ndjson"))
	var events []composeFixtureEvent
	for line := range strings.SplitSeq(string(data), "\n") {
		var event composeFixtureEvent
		if json.Unmarshal([]byte(line), &event) == nil {
			events = append(events, event)
		}
	}
	return events
}

func awaitComposeEvent(t *testing.T, dir, name string) composeFixtureEvent {
	t.Helper()
	var got composeFixtureEvent
	require.Eventually(t, func() bool {
		for _, event := range composeEvents(dir) {
			if event.Name == name {
				got = event
				return true
			}
		}
		return false
	}, 12*time.Second, 20*time.Millisecond, "%s event", name)
	return got
}

func assertComposeOrder(t *testing.T, dir string, names ...string) {
	t.Helper()
	events := composeEvents(dir)
	last := -1
	for _, name := range names {
		index := slices.IndexFunc(events, func(event composeFixtureEvent) bool { return event.Name == name })
		require.Greater(t, index, last, "expected %s in order %v, events %v", name, names, events)
		last = index
	}
}

func composeFixtureConfig(coreListen string, githubEnabled, dws bool) string {
	config := fmt.Sprintf(`core:
  listen: %q
  dataDir: ./core-state
  externalURL: http://127.0.0.1:24370
`, coreListen)
	if !githubEnabled && !dws {
		return config
	}
	config += "triggers:\n"
	if githubEnabled {
		config += composeGitHubConfig
	}
	if dws {
		config += `  dws:
    selfChat:
      match: [{prefix: "admit "}]
`
	}
	return config
}

func TestComposeStartsMinimalAndFullTriggerConfigurations(t *testing.T) {
	binary := os.Getenv("SUPERAGENT_CORE_CLOCK")
	require.NotEmpty(t, binary, "use the offline Superagent test entry point")
	self, err := os.Executable()
	require.NoError(t, err)
	githubServer := composeGitHubHTTPFixture(t)
	for _, tc := range []struct {
		name   string
		config string
		gh     bool
	}{
		{"tokenEnv", composeFixtureConfig("127.0.0.1:0", true, true), false},
		{"ghUser", strings.Replace(composeFixtureConfig("127.0.0.1:0", true, true),
			"tokenEnv: "+composeGitHubEnv+"}", "ghUser: fixture-account}\n    pollIntervalSeconds: 1", 1), true},
		{"tokenFile", composeFixtureConfig("127.0.0.1:0", false, false) + `triggers:
  github:
    auth: {tokenFile: ./github.token}
    pollIntervalSeconds: 120
    repos:
      - repo: example-org/service
        prompt: Review changes
  dws:
    profile: "corp:fixture-dws"
    direct:
      match: [{prefix: "request "}]
    selfChat:
      match: [{prefix: "admit "}]
    groups:
      - conversationId: group-fixture
        match: [{regex: '^ALERT '}]
        prompt: Read the alert
`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "github.token"), []byte(composeGitHubToken+"\n"), 0o600))
			env := append(composeFixtureEnvironment(t, self, dir), "MASS_FIXTURE_GITHUB_ADDR="+githubServer.Listener.Addr().String())
			p := startComposeProcess(t, binary, dir, tc.config, env...)
			// Core and both Trigger preflights run in sequence under the full race suite.
			startup := p.awaitStartup(t, 30*time.Second)
			require.Len(t, startup.TriggerEndpoints, 2)
			require.NotEqual(t, startup.TriggerEndpoints["github"], startup.TriggerEndpoints["dws"])
			for _, kind := range []string{"github", "dws"} {
				require.True(t, strings.HasPrefix(startup.TriggerEndpoints[kind], "http://127.0.0.1:"))
				require.FileExists(t, filepath.Join(dir, "trigger-state", kind+".sqlite"))
				composeHTTPBody(t, startup.TriggerEndpoints[kind]+"/status")
			}
			require.NoError(t, p.cmd.Process.Signal(syscall.SIGTERM))
			require.NoError(t, p.wait(t), readComposeFile(t, p.logs))
			if tc.gh {
				require.Equal(t, "gh\n", readComposeFile(t, filepath.Join(dir, "gh-calls")))
			}
			for _, path := range []string{p.stdout, p.logs} {
				require.NotContains(t, readComposeFile(t, path), composeGitHubToken)
			}
		})
	}
}

func composeGitHubHTTPFixture(t *testing.T) *httptest.Server {
	t.Helper()
	githubServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer "+composeGitHubToken || r.Method != http.MethodGet {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/user":
			fmt.Fprintln(w, `{"id":12345}`)
		case "/notifications":
			fmt.Fprintln(w, `[]`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(githubServer.Close)
	return githubServer
}

func TestComposeRejectsLegacyLayoutBeforeStartingCore(t *testing.T) {
	binary := composeCoreExecutable(t)
	dir := t.TempDir()
	const oldLayout = `rootDir: ./new-state
core:
  listen: 127.0.0.1:0
  externalURL: http://127.0.0.1:24370
  dataDir: ./superagent-core-data
  sessions: {router: {workspace: ./superagent-core-data/router-workspace}}
`
	start := func(stack string) *composeProcess {
		return startSuperagentProcessFrom(t, binary, "compose", dir, "", stack)
	}
	stop := func(process *composeProcess) {
		process.startup(t)
		require.NoError(t, process.cmd.Process.Signal(syscall.SIGTERM))
		require.NoError(t, process.wait(t), readComposeFile(t, process.logs))
	}
	stop(start(oldLayout))
	dataDir := filepath.Join(dir, "superagent-core-data")
	database := filepath.Join(dataDir, "core.sqlite")
	workspace := filepath.Join(dataDir, "router-workspace")
	original, err := os.ReadFile(database)
	require.NoError(t, err)
	require.DirExists(t, workspace)
	for _, test := range []struct{ stack, field string }{
		{strings.Split(oldLayout, "  dataDir:")[0], "core.dataDir"},
		{strings.Split(oldLayout, "  sessions:")[0], "core.sessions.router.workspace"},
	} {
		process := start(test.stack)
		require.Error(t, process.wait(t))
		require.Empty(t, readComposeFile(t, process.stdout))
		require.Contains(t, readComposeFile(t, process.logs), test.field+": previous default contains state")
		require.NoDirExists(t, filepath.Join(dir, "new-state"))
		unchanged, err := os.ReadFile(database)
		require.NoError(t, err)
		require.Equal(t, original, unchanged)
	}
	stop(start(oldLayout))
	require.NoDirExists(t, filepath.Join(dir, "new-state"))
}

func TestComposeRootDirAcrossWorkingDirectories(t *testing.T) {
	binary := os.Getenv("SUPERAGENT_CORE_CLOCK")
	require.NotEmpty(t, binary, "use the offline Superagent test entry point")
	self, err := os.Executable()
	require.NoError(t, err)
	githubServer := composeGitHubHTTPFixture(t)
	for _, overrides := range []bool{false, true} {
		name := "home defaults"
		if overrides {
			name = "explicit overrides"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			home := filepath.Join(dir, "home")
			require.NoError(t, os.Mkdir(home, 0o700))
			listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
			require.NoError(t, err)
			listen := listener.Addr().String()
			require.NoError(t, listener.Close())
			raw := fmt.Sprintf(`core:
  listen: %q
triggers:
%s  dws:
    selfChat:
      match: [{prefix: "admit "}]
`, listen, composeGitHubConfig)
			root := filepath.Join(home, ".mass", "superagent")
			data, router := filepath.Join(root, "data"), filepath.Join(root, "router-workspace")
			githubState := filepath.Join(root, "trigger-state", "github.sqlite")
			if overrides {
				raw = "rootDir: ./unused\n" + strings.NewReplacer(
					"core:\n", "core:\n  dataDir: ./core-files\n  sessions: {router: {workspace: ~/router}}\n",
					"  github:\n", "  github:\n    stateFile: ./github-store/checkpoints.sqlite\n",
				).Replace(raw)
				data, router = filepath.Join(dir, "core-files"), filepath.Join(home, "router")
				githubState = filepath.Join(dir, "github-store", "checkpoints.sqlite")
			}
			env := append(composeFixtureEnvironment(t, self, dir), "MASS_FIXTURE_GITHUB_ADDR="+githubServer.Listener.Addr().String(), "HOME="+home)
			for range 2 {
				cwd := t.TempDir()
				process := startSuperagentProcessFrom(t, binary, "compose", dir, cwd, raw, env...)
				startup := process.awaitStartup(t, 30*time.Second)
				require.Equal(t, "http://"+listen, startup.Endpoint)
				require.Len(t, startup.TriggerEndpoints, 2)
				require.FileExists(t, filepath.Join(data, "core.sqlite"))
				require.DirExists(t, router)
				require.FileExists(t, githubState)
				require.FileExists(t, filepath.Join(dir, "trigger-state", "dws.sqlite"))
				require.NoFileExists(t, filepath.Join(dir, "trigger-state", "github.sqlite"))
				require.NoDirExists(t, filepath.Join(cwd, "trigger-state"))
				require.NoDirExists(t, filepath.Join(dir, "unused"))

				stack, err := filepath.Rel(cwd, filepath.Join(dir, "stack.yaml"))
				require.NoError(t, err)
				operator := exec.CommandContext(t.Context(), binary, "scheduled-tasks", "list", "--config", stack)
				operator.Dir = cwd
				operator.Env = append(os.Environ(), "GORACE=atexit_sleep_ms=0", "HOME="+home)
				output, err := operator.CombinedOutput()
				require.NoError(t, err, "%s", output)
				require.Contains(t, string(output), `"items"`)
				require.NoError(t, process.cmd.Process.Signal(syscall.SIGTERM))
				require.NoError(t, process.wait(t), readComposeFile(t, process.logs))
			}
		})
	}
}

func composeCoreExecutable(t *testing.T) string {
	t.Helper()
	binary := os.Getenv("SUPERAGENT_CORE")
	if binary == "" {
		binary = filepath.Join(t.TempDir(), "superagent")
		build := exec.CommandContext(t.Context(), "go", "build", "-race", "-o", binary, "./cmd/superagent")
		build.Dir = "../../../.."
		build.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off", "GOSUMDB=off")
		out, err := build.CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	return binary
}

func TestComposeEmbeddedMASSProcess(t *testing.T) {
	binary := composeCoreExecutable(t)
	t.Run("default sessions", func(t *testing.T) {
		dir := t.TempDir()
		const traceID = "db64663e60fb444b8a93ea9c06c24413"
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.String() != "/observability/api/fixture_org/_search?type=traces" {
				http.Error(w, "unexpected OpenObserve request", http.StatusBadRequest)
				return
			}
			_, _ = fmt.Fprintf(w, `{"hits":[{"trace_id":%q,"span_id":"5b147a1058d5e09f","operation_name":"fixture-span","start_time":%d,"duration":1000}]}`, traceID, time.Now().Add(-time.Second).UnixNano())
		}))
		t.Cleanup(upstream.Close)
		config := composeFixtureConfig("127.0.0.1:0", false, false) + fmt.Sprintf(`  traceQuery:
    backend: openobserve
    endpoint: %q
`, upstream.URL+"/observability/api/fixture_org")
		first := startComposeProcess(t, binary, dir, config, "PATH="+dir)
		startup := first.startup(t)
		trace := composeHTTPBody(t, startup.Endpoint+"/apis/core/v1/telemetry/traces/"+traceID)
		require.Contains(t, trace, "fixture-span")
		require.DirExists(t, filepath.Join(dir, "core-state", "massd"))
		require.Equal(t, "ws"+strings.TrimPrefix(startup.Endpoint, "http")+"/apis/massd/jsonrpc", startup.MassdEndpoint)
		require.DirExists(t, filepath.Join(dir, "core-state", "mcp-files"))
		require.DirExists(t, filepath.Join(dir, "router-workspace"))
		checkStackStatus(t, startup.Endpoint, "ready", "ready", "disabled", "disabled")
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, startup.Endpoint+"/apis/massd/readyz", http.NoBody)
		require.NoError(t, err)
		response, err := (&http.Client{Timeout: time.Second}).Do(req)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		require.Equal(t, http.StatusOK, response.StatusCode)

		admin := readComposeFile(t, composeTokenPath(dir, "admin.token"))
		trigger := readComposeFile(t, composeTokenPath(dir, "triggers.token"))
		require.NotEqual(t, admin, trigger)
		second := startComposeProcess(t, binary, dir, config, "PATH="+dir)
		require.Error(t, second.wait(t))
		require.Contains(t, readComposeFile(t, second.logs), "already owned by another generation")
		require.Equal(t, admin, readComposeFile(t, composeTokenPath(dir, "admin.token")))
		require.Equal(t, trigger, readComposeFile(t, composeTokenPath(dir, "triggers.token")))
		require.Empty(t, readComposeFile(t, second.stdout))
		composeHTTPBody(t, startup.Endpoint+"/status")
		require.NoError(t, first.cmd.Process.Signal(syscall.SIGTERM))
		require.NoError(t, first.wait(t), readComposeFile(t, first.logs))

		// The next startup opens MASS before Core's bind attempt fails.
		contender := strings.Replace(config, "./core-state", "./contender-state", 1)
		occupied, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer occupied.Close()
		failed := startComposeProcess(t, binary, dir, strings.Replace(contender, "127.0.0.1:0", occupied.Addr().String(), 1), "PATH="+dir)
		require.Error(t, failed.wait(t))
		require.Contains(t, readComposeFile(t, failed.logs), "cannot bind listen address")
		require.Empty(t, readComposeFile(t, failed.stdout))
		recovered := startComposeProcess(t, binary, dir, contender, "PATH="+dir)
		recovered.startup(t)
		require.NoError(t, recovered.cmd.Process.Signal(syscall.SIGTERM))
		require.NoError(t, recovered.wait(t), readComposeFile(t, recovered.logs))

		restarted := startComposeProcess(t, binary, dir, config, "PATH="+dir)
		instance := restarted.startup(t)
		require.Equal(t, admin, readComposeFile(t, composeTokenPath(dir, "admin.token")))
		require.Equal(t, trigger, readComposeFile(t, composeTokenPath(dir, "triggers.token")))
		command := exec.CommandContext(t.Context(), binary, "scheduled-tasks", "--config", filepath.Join(dir, "stack.yaml"), "--endpoint", instance.Endpoint, "list")
		out, err := command.CombinedOutput()
		require.NoError(t, err, "%s", out)
		require.JSONEq(t, `{"items":[]}`, string(out))
		require.NoError(t, restarted.cmd.Process.Signal(syscall.SIGTERM))
		require.NoError(t, restarted.wait(t), readComposeFile(t, restarted.logs))
		for _, path := range []string{restarted.stdout, restarted.logs} {
			for _, secret := range []string{admin, trigger} {
				require.NotContains(t, readComposeFile(t, path), strings.TrimSpace(secret))
			}
		}
	})
	t.Run("sessions and authenticated RPC", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "relay-admin.token"), []byte("fixture-relay-admin\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "relay-access.token"), []byte("fixture-relay-access\n"), 0o600))
		config := composeFixtureConfig("127.0.0.1:0", false, false) + `  remoteComputer:
    cua:
      relayURL: http://127.0.0.1:1/proxy/cua
      auth: {mode: static, adminTokenFile: ./relay-admin.token, accessTokenFile: ./relay-access.token}
  sessions:
    router: {workspace: ., runtimeRef: codex, model: fixture-router, effort: low}
    issue: {runtimeRef: codex, model: fixture-issue}
    ticket:
      templates:
        - {name: default, runtimeRef: codex, model: fixture-model, description: Fixture Ticket}
`
		p := startComposeProcess(t, binary, dir, config, "PATH="+dir)
		startup := p.startup(t)
		token := strings.TrimSpace(readComposeFile(t, composeTokenPath(dir, "admin.token")))
		trigger := strings.TrimSpace(readComposeFile(t, composeTokenPath(dir, "triggers.token")))
		require.DirExists(t, filepath.Join(dir, "core-state", "massd"))
		require.DirExists(t, filepath.Join(dir, "core-state", "mcp-files"))
		require.Equal(t, "ws"+strings.TrimPrefix(startup.Endpoint, "http")+"/apis/massd/jsonrpc", startup.MassdEndpoint)
		require.JSONEq(t, `{"status":"ready"}`, composeHTTPBody(t, startup.Endpoint+"/apis/massd/readyz"))
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, startup.Endpoint+"/apis/mcp/cua", http.NoBody)
		require.NoError(t, err)
		response, err := (&http.Client{Timeout: time.Second}).Do(req)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		require.Equal(t, http.StatusMethodNotAllowed, response.StatusCode)
		require.Equal(t, http.MethodPost, response.Header.Get("Allow"))
		req, err = http.NewRequestWithContext(t.Context(), http.MethodPost, startup.Endpoint+"/apis/mcp/cua", http.NoBody)
		require.NoError(t, err)
		response, err = (&http.Client{Timeout: time.Second}).Do(req)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		require.Equal(t, http.StatusUnauthorized, response.StatusCode)
		dial := &websocket.Dialer{HandshakeTimeout: time.Second}
		for _, credential := range []string{"", trigger} {
			header := make(http.Header)
			if credential != "" {
				header.Set("Authorization", "Bearer "+credential)
			}
			conn, response, err := dial.DialContext(t.Context(), startup.MassdEndpoint, header)
			require.Error(t, err)
			require.Nil(t, conn)
			require.NotNil(t, response)
			require.NoError(t, response.Body.Close())
			require.Equal(t, http.StatusUnauthorized, response.StatusCode)
		}
		c, err := client.New(startup.MassdEndpoint, token, client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: 8})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, c.Close()) })
		var codex resource.Runtime
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		require.NoError(t, c.GetRuntime(ctx, "codex", &codex))
		require.Equal(t, "codex", codex.Metadata.Name)
		require.NoError(t, p.cmd.Process.Signal(syscall.SIGTERM))
		require.NoError(t, p.wait(t), readComposeFile(t, p.logs))
	})
	t.Run("external MASS", func(t *testing.T) {
		dir := t.TempDir()
		const token = "fixture-standalone-massd-credential"
		instance, err := massd.Start(t.Context(), massd.Options{
			DataDir: t.TempDir(), Transport: transport.Options{Token: token, WriteTimeout: time.Second},
		})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, instance.Shutdown(context.Background())) })
		external := httptest.NewServer(instance.Handler())
		t.Cleanup(external.Close)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "external.token"), []byte(token), 0o600))
		config := composeFixtureConfig("127.0.0.1:0", false, false) + fmt.Sprintf(`  massd:
    endpoint: %q
    tokenFile: ./external.token
`, "ws"+strings.TrimPrefix(external.URL, "http")+"/jsonrpc")
		p := startComposeProcess(t, binary, dir, config, "PATH="+dir)
		startup := p.startup(t)
		require.Empty(t, startup.MassdEndpoint)
		require.NoDirExists(t, filepath.Join(dir, "core-state", "massd"))
		checkStackStatus(t, startup.Endpoint, "ready", "ready", "disabled", "disabled")
		require.NoError(t, p.cmd.Process.Signal(syscall.SIGTERM))
		require.NoError(t, p.wait(t), readComposeFile(t, p.logs))
	})
}

func TestComposeProcessCombinations(t *testing.T) {
	for _, tc := range []struct {
		name, listen, origin string
		github, dws          bool
		signal               syscall.Signal
	}{
		{"without triggers", "127.0.0.1:0", "http://127.0.0.1:", false, false, syscall.SIGTERM},
		{"github only", "0.0.0.0:0", "http://127.0.0.1:", true, false, syscall.SIGINT},
		{"dws only", "127.0.0.1:0", "http://127.0.0.1:", false, true, syscall.SIGTERM},
		{"Core with hostname", "localhost:0", "http://127.0.0.1:", false, true, syscall.SIGTERM},
		{"both on IPv6 wildcard", "[::]:0", "http://[::1]:", true, true, syscall.SIGTERM},
		{"both on IPv6 loopback", "[::1]:0", "http://[::1]:", true, true, syscall.SIGINT},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			unrelated := exec.CommandContext(t.Context(), "/bin/sleep", "60")
			require.NoError(t, unrelated.Start())
			t.Cleanup(func() {
				_ = unrelated.Process.Kill()
				_ = unrelated.Wait()
			})
			config := composeFixtureConfig(tc.listen, tc.github, tc.dws)
			p := startComposeFixture(t, dir, config, "TEST_COMPOSE_FEED_DWS=1")
			startup := p.startup(t)
			if tc.listen == "localhost:0" {
				parsed, err := url.Parse(startup.Endpoint)
				require.NoError(t, err)
				parsed.Host = net.JoinHostPort("localhost", parsed.Port())
				composeHTTPBody(t, parsed.String()+"/status")
			} else {
				require.True(t, strings.HasPrefix(startup.Endpoint, tc.origin), startup.Endpoint)
			}
			require.False(t, strings.HasSuffix(startup.Endpoint, ":0"), startup.Endpoint)
			require.NotEmpty(t, startup.MassdEndpoint)
			require.DirExists(t, filepath.Join(dir, "core-state", "massd"))
			server := awaitComposeEvent(t, dir, "core:start")
			require.Equal(t, p.cmd.Process.Pid, server.Parent)
			require.Equal(t, [2]bool{!tc.github && !tc.dws, !tc.github}, server.Env)
			require.False(t, server.TriggerToken)
			if tc.github {
				check := awaitComposeEvent(t, dir, "github:check")
				collector := awaitComposeEvent(t, dir, "github:start")
				for _, child := range []composeFixtureEvent{check, collector} {
					require.Equal(t, p.cmd.Process.Pid, child.Parent)
					require.True(t, child.TriggerToken)
					require.Equal(t, [2]bool{true, false}, child.Env)
				}
				require.Contains(t, collector.Args, startup.Endpoint)
				require.Contains(t, composeHTTPBody(t, startup.TriggerEndpoints["github"]+"/status"), `"state":"stale"`)
				assertComposeOrder(t, dir, "core:start", "github:check", "github:start")
			} else {
				require.NotContains(t, startup.TriggerEndpoints, "github")
			}
			if tc.dws {
				check := awaitComposeEvent(t, dir, "dws:check")
				collector := awaitComposeEvent(t, dir, "dws:serve")
				for _, child := range []composeFixtureEvent{check, collector} {
					require.Equal(t, p.cmd.Process.Pid, child.Parent)
					require.True(t, child.TriggerToken)
					require.Equal(t, [2]bool{true, !tc.github}, child.Env)
				}
				require.Contains(t, collector.Args, startup.Endpoint)
				preflight := awaitComposeEvent(t, dir, "dws-cli:preflight")
				require.Equal(t, check.PID, preflight.Parent)
				require.False(t, preflight.TriggerToken)
				require.Equal(t, [2]bool{false, !tc.github}, preflight.Env)
				consumer := awaitComposeEvent(t, dir, "consumer:start")
				require.Equal(t, collector.PID, consumer.Parent)
				require.False(t, consumer.TriggerToken)
				require.Equal(t, [2]bool{false, !tc.github}, consumer.Env)
				endpoint := startup.TriggerEndpoints["dws"]
				require.True(t, strings.HasPrefix(endpoint, "http://127.0.0.1:"), endpoint)
				require.Contains(t, composeHTTPBody(t, endpoint+"/status"), `"connection":"connecting"`)
				require.NoError(t, os.WriteFile(filepath.Join(dir, "consumer-ready"), nil, 0o600))
				require.Eventually(t, func() bool {
					var status struct {
						Connection    string `json:"connection"`
						ConsumerReady bool   `json:"consumerReady"`
						Accepted      int    `json:"accepted"`
					}
					return json.Unmarshal([]byte(composeHTTPBody(t, endpoint+"/status")), &status) == nil &&
						status.Connection == "ready" && status.ConsumerReady && status.Accepted == 1
				}, 5*time.Second, 20*time.Millisecond)
				require.Contains(t, composeHTTPBody(t, startup.Endpoint+"/apis/core/v1/trigger-messages"), "last-message")
				assertComposeOrder(t, dir, "core:start", "dws:check", "dws:serve", "consumer:start")
			} else {
				require.NotContains(t, startup.TriggerEndpoints, "dws")
			}
			require.NoError(t, p.cmd.Process.Signal(tc.signal))
			require.NoError(t, p.wait(t), readComposeFile(t, p.logs))
			require.NotContains(t, readComposeFile(t, p.logs), "Watchdog check")
			require.NoError(t, unrelated.Process.Signal(syscall.Signal(0)))
			assertComposeOrder(t, dir, "core:start", "core:stop")
			if tc.github {
				assertComposeOrder(t, dir, "github:stop", "core:stop")
			}
			if tc.dws {
				assertComposeOrder(t, dir, "consumer:stop", "dws:serve:stop", "core:stop")
			}
		})
	}
}

func TestComposeProcessWaitsForCoreIndexMigration(t *testing.T) {
	t.Parallel()
	binary := os.Getenv("SUPERAGENT_CORE_CLOCK")
	require.NotEmpty(t, binary, "use the offline Superagent test entry point")
	dir := t.TempDir()
	config := composeFixtureConfig("127.0.0.1:0", false, false)
	first := startComposeProcess(t, binary, dir, config, "PATH="+dir)
	first.startup(t)
	require.NoError(t, first.cmd.Process.Signal(syscall.SIGTERM))
	require.NoError(t, first.wait(t), readComposeFile(t, first.logs))

	db, err := sql.Open("sqlite", filepath.Join(dir, "core-state", "core.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(), "DROP INDEX outbox_delivery_pending")
	require.NoError(t, err)

	const stage = "query_indexes_before_commit"
	gate := t.TempDir()
	release := filepath.Join(gate, "release")
	migrating := startComposeProcess(t, binary, dir, config, "PATH="+dir,
		"SUPERAGENT_TEST_GATE_STAGE="+stage, "SUPERAGENT_TEST_GATE_DIR="+gate)
	t.Cleanup(func() { require.NoError(t, os.WriteFile(release, nil, 0o600)) })
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(gate, stage))
		return err == nil
	}, 12*time.Second, 20*time.Millisecond, "Core did not reach the index commit gate")
	time.Sleep(31 * time.Second)
	require.Empty(t, readComposeFile(t, migrating.stdout), "Compose must not publish readiness before Core commits")
	require.NoError(t, os.WriteFile(release, nil, 0o600))
	startup := migrating.startup(t)
	require.JSONEq(t, `{"status":"ready"}`, composeHTTPBody(t, startup.Endpoint+"/readyz"))
	var installed int
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT count(*) FROM sqlite_schema WHERE type='index' AND name='outbox_delivery_pending'").Scan(&installed))
	require.Equal(t, 1, installed)
	require.NoError(t, migrating.cmd.Process.Signal(syscall.SIGTERM))
	require.NoError(t, migrating.wait(t), readComposeFile(t, migrating.logs))

	restarted := startComposeProcess(t, binary, dir, config, "PATH="+dir)
	restarted.startup(t)
	require.NoError(t, restarted.cmd.Process.Signal(syscall.SIGTERM))
	require.NoError(t, restarted.wait(t), readComposeFile(t, restarted.logs))
}

func TestComposeProcessPreflight(t *testing.T) {
	for _, tc := range []struct {
		name, old, new, errorText string
		environment               []string
	}{
		{"unknown Trigger field", composeGitHubConfig, composeGitHubConfig + "    unused: PRIVATE-FIXTURE\n", "triggers.github configuration", nil},
		{"removed GitHub repositories field", composeGitHubConfig, composeGitHubConfig + "    repositories: []\n", "triggers.github configuration", nil},
		{"missing GitHub auth", composeGitHubConfig, "  github: {}\n", "auth must specify exactly one", nil},
		{"removed DWS selfChat selector", "    selfChat:", "    selfChat:\n      conversationId: PRIVATE-FIXTURE", "triggers.dws configuration", nil},
		{"removed DWS feedback override", "  dws:", "  dws:\n    feedback: false", "triggers.dws configuration", nil},
		{"credential shared across scopes", "", "", "triggers.github preflight: native service credentials must be distinct", []string{composeGitHubEnv + "=" + composeTriggerToken}},
		{"state under Core", "./core-state", "./trigger-state", "triggers.github state database conflicts with core dataDir", nil},
		{"state under Router workspace", composeGitHubConfig, composeGitHubConfig + "    stateFile: ./router-workspace/state.sqlite\n", "core.sessions.router.workspace conflicts with triggers.github state database", nil},
		{"state overlaps GitHub credential", composeGitHubConfig, "  github:\n    auth: {tokenFile: ./github.token}\n    stateFile: ./github.token\n", "triggers.github.auth.tokenFile conflicts with triggers.github state database", nil},
		{"state overlaps DWS sidecar", composeGitHubConfig, composeGitHubConfig + "    stateFile: ./trigger-state/dws.sqlite.dws-sends\n", "triggers.dws send evidence conflicts with triggers.github state database", nil},
		{"workspace overlaps Core journal", "  dataDir: ./core-state\n", "  dataDir: ./core-state\n  sessions: {router: {workspace: ./core-state/core.sqlite-journal}}\n", "core.sessions.router.workspace: overlaps a reserved core.dataDir path", nil},
		{"removed status override", "  dws:", "  dws:\n    statusListen: 127.0.0.1:24371", "triggers.dws configuration", nil},
		{"removed exporter section", "triggers:\n", "exporter: {multica: {workspace: PRIVATE-FIXTURE}}\ntriggers:\n", "unknown Compose configuration section", nil},
		{"invalid Core address", "127.0.0.1:0", "'bad/name:0'", "listen must use host:port with a numeric port", nil},
		{"DWS CLI local contract", "", "", "triggers.dws preflight: DWS executable/version check failed", []string{"TEST_COMPOSE_DWS_BAD_CLI=1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			config := composeFixtureConfig("127.0.0.1:0", true, true)
			if tc.old != "" {
				require.Contains(t, config, tc.old)
				config = strings.ReplaceAll(config, tc.old, tc.new)
			}
			if tc.name == "credential shared across scopes" {
				path := composeTokenPath(dir, "triggers.token")
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
				require.NoError(t, os.WriteFile(path, []byte(composeTriggerToken), 0o600))
			}
			p := startComposeFixture(t, dir, config, tc.environment...)
			require.Error(t, p.wait(t))
			require.Empty(t, readComposeFile(t, p.stdout))
			logs := readComposeFile(t, p.logs)
			require.Contains(t, logs, tc.errorText)
			require.NotContains(t, logs, "PRIVATE-FIXTURE")
			for _, event := range composeEvents(dir) {
				require.False(t, strings.HasSuffix(event.Name, ":start") && event.Name != "core:start", event.Name)
			}
			if tc.name == "credential shared across scopes" || tc.name == "DWS CLI local contract" {
				assertComposeOrder(t, dir, "core:start", "core:stop")
				started := awaitComposeEvent(t, dir, "core:start")
				require.ErrorIs(t, syscall.Kill(started.PID, 0), syscall.ESRCH)
			} else {
				require.Empty(t, composeEvents(dir))
			}
		})
	}
}

func TestComposeProcessSecondTriggerStartupFailure(t *testing.T) {
	dir := t.TempDir()
	p := startComposeFixture(t, dir, composeFixtureConfig("127.0.0.1:0", true, true),
		"TEST_COMPOSE_INVALID_DWS_DATABASE_ON_SERVE=1")
	require.Error(t, p.wait(t))
	require.Empty(t, readComposeFile(t, p.stdout))
	require.Contains(t, readComposeFile(t, p.logs), "triggers.dws")
	assertComposeOrder(t, dir, "core:start", "github:start", "dws:serve", "dws:serve:stop", "github:stop", "core:stop")
}

func TestComposeProcessTriggerFailureIsolated(t *testing.T) {
	dir := t.TempDir()
	p := startComposeFixture(t, dir, composeFixtureConfig("127.0.0.1:0", true, true))
	startup := p.startup(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "consumer-ready"), nil, 0o600))
	require.Eventually(t, func() bool {
		return strings.Contains(composeHTTPBody(t, startup.TriggerEndpoints["dws"]+"/status"), `"connection":"ready"`)
	}, 5*time.Second, 20*time.Millisecond)
	githubEvent := awaitComposeEvent(t, dir, "github:start")
	require.NoError(t, syscall.Kill(githubEvent.PID, syscall.SIGTERM))
	require.Eventually(t, func() bool {
		logs, _ := os.ReadFile(p.logs)
		return strings.Contains(string(logs), `"component":"triggers.github"`)
	}, 5*time.Second, 20*time.Millisecond)
	require.NoError(t, p.cmd.Process.Signal(syscall.Signal(0)))
	checkStackStatus(t, startup.Endpoint, "degraded", "ready", "unavailable", "ready")
	require.JSONEq(t, `{"status":"ready"}`, composeHTTPBody(t, startup.Endpoint+"/readyz"))
	require.NoError(t, p.cmd.Process.Signal(syscall.SIGTERM))
	require.NoError(t, p.wait(t), readComposeFile(t, p.logs))
}

func TestComposeProcessCoreFailure(t *testing.T) {
	dir := t.TempDir()
	p := startComposeFixture(t, dir, composeFixtureConfig("127.0.0.1:0", true, true))
	p.startup(t)
	target := awaitComposeEvent(t, dir, "core:start")
	require.NoError(t, syscall.Kill(target.PID, syscall.SIGTERM))
	require.Error(t, p.wait(t))
	require.Contains(t, readComposeFile(t, p.logs), "core exited unexpectedly")
	assertComposeOrder(t, dir, "github:start", "github:stop")
	assertComposeOrder(t, dir, "dws:serve", "dws:serve:stop")
}

func TestComposeProcessForwardsLiveDiagnosticsOnce(t *testing.T) {
	dir := t.TempDir()
	marker := "live-child-diagnostic-marker"
	p := startComposeFixture(t, dir, composeFixtureConfig("127.0.0.1:0", false, false),
		"TEST_COMPOSE_LOG_MARKER="+marker)
	p.startup(t)
	require.Eventually(t, func() bool {
		return strings.Contains(readComposeFile(t, p.logs), marker)
	}, 2*time.Second, 15*time.Millisecond)
	require.NoError(t, p.cmd.Process.Signal(syscall.SIGTERM))
	require.NoError(t, p.wait(t), readComposeFile(t, p.logs))
	require.Equal(t, 1, strings.Count(readComposeFile(t, p.logs), marker))
}

func TestComposeProcessBlockedLogConsumerDoesNotDelayShutdown(t *testing.T) {
	self, err := os.Executable()
	require.NoError(t, err)
	dir := t.TempDir()
	stack := filepath.Join(dir, "stack.yaml")
	require.NoError(t, os.WriteFile(stack, []byte("rootDir: .\n"+composeFixtureConfig("127.0.0.1:0", false, false)), 0o600))
	stdout, err := os.CreateTemp(dir, "stdout-")
	require.NoError(t, err)
	defer stdout.Close()
	stderrReader, stderrWriter, err := os.Pipe()
	require.NoError(t, err)
	defer stderrReader.Close()
	defer stderrWriter.Close()
	require.NoError(t, stderrWriter.SetWriteDeadline(time.Now().Add(100*time.Millisecond)))
	prefilled, err := stderrWriter.Write(make([]byte, 1<<20))
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	require.Positive(t, prefilled)
	require.NoError(t, stderrWriter.SetWriteDeadline(time.Time{}))
	cmd := exec.CommandContext(context.WithoutCancel(t.Context()), self, "compose", "--config", stack)
	cmd.Env = append(os.Environ(), composeFixtureDir+"="+dir, "GORACE=atexit_sleep_ms=0", "TEST_COMPOSE_LOG_MARKER=blocked-log-consumer")
	cmd.Stdout, cmd.Stderr = stdout, stderrWriter
	require.NoError(t, cmd.Start())
	require.NoError(t, stderrWriter.Close())
	p := &composeProcess{cmd: cmd, stdout: stdout.Name(), logs: os.DevNull, done: make(chan struct{})}
	go func() {
		p.err = cmd.Wait()
		close(p.done)
	}()
	t.Cleanup(func() {
		select {
		case <-p.done:
		default:
			_ = cmd.Process.Signal(syscall.SIGTERM)
			select {
			case <-p.done:
			case <-time.After(5 * time.Second):
				_ = cmd.Process.Kill()
				<-p.done
			}
		}
	})
	p.startup(t)
	leader := awaitComposeEvent(t, dir, "core:start")
	require.Equal(t, cmd.Process.Pid, leader.Parent)
	require.NoError(t, syscall.Kill(leader.PID, syscall.SIGTERM))
	select {
	case <-p.done:
		var exitErr *exec.ExitError
		require.ErrorAs(t, p.err, &exitErr)
		require.Equal(t, 1, exitErr.ExitCode())
	case <-time.After(5 * time.Second):
		t.Fatal("Compose waited for the blocked stderr consumer")
	}
	require.ErrorIs(t, syscall.Kill(leader.PID, 0), syscall.ESRCH)
	require.ErrorIs(t, syscall.Kill(-leader.PID, 0), syscall.ESRCH)
	require.NoError(t, stderrReader.SetReadDeadline(time.Now().Add(time.Second)))
	output, err := io.ReadAll(stderrReader)
	require.NoError(t, err, "stderr remained owned by a live process after Compose exited")
	require.GreaterOrEqual(t, len(output), prefilled)
}

func TestComposeProcessReapsGroupAfterCoreLeaderDies(t *testing.T) {
	self, err := os.Executable()
	require.NoError(t, err)
	sentinelDir := t.TempDir()
	sentinel := exec.CommandContext(context.WithoutCancel(t.Context()), self, "group-helper")
	sentinel.Env = append(os.Environ(), composeFixtureDir+"="+sentinelDir, "GORACE=atexit_sleep_ms=0")
	sentinel.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	require.NoError(t, sentinel.Start())
	t.Cleanup(func() {
		_ = sentinel.Process.Kill()
		_ = sentinel.Wait()
	})
	sentinelEvent := awaitComposeEvent(t, sentinelDir, "group-helper:start")
	require.Equal(t, sentinel.Process.Pid, sentinelEvent.PID)

	dir := t.TempDir()
	release := filepath.Join(dir, "group-helper-release")
	process := startComposeFixture(t, dir, composeFixtureConfig("127.0.0.1:0", false, false), "TEST_COMPOSE_CORE_GROUP_HELPER=1")
	t.Cleanup(func() { _ = os.WriteFile(release, nil, 0o600) })
	process.startup(t)
	leader := awaitComposeEvent(t, dir, "core:start")
	helper := awaitComposeEvent(t, dir, "group-helper:start")
	require.Equal(t, process.cmd.Process.Pid, leader.Parent)
	require.Equal(t, leader.PID, helper.Parent)
	group, err := syscall.Getpgid(helper.PID)
	require.NoError(t, err)
	require.Equal(t, leader.PID, group)
	require.NoError(t, syscall.Kill(leader.PID, syscall.SIGKILL))

	require.Error(t, process.wait(t))
	diagnostics := readComposeFile(t, process.logs)
	require.Contains(t, diagnostics, "core exited unexpectedly")
	require.NotContains(t, diagnostics, "cleanup_unknown")
	assertComposeOrder(t, dir, "group-helper:start", "group-helper:stop")
	for _, identity := range []int{leader.PID, helper.PID, -group} {
		require.ErrorIs(t, syscall.Kill(identity, 0), syscall.ESRCH)
	}
	require.NoError(t, sentinel.Process.Signal(syscall.Signal(0)))
	require.Len(t, composeEvents(sentinelDir), 1)
}

func TestComposeProcessCoreFailureDuringStartup(t *testing.T) {
	dir := t.TempDir()
	p := startComposeFixture(t, dir, composeFixtureConfig("127.0.0.1:0", true, true), "TEST_COMPOSE_HOLD_GITHUB_STARTUP=1")
	awaitComposeEvent(t, dir, "github:start")
	target := awaitComposeEvent(t, dir, "core:start")
	require.NoError(t, syscall.Kill(target.PID, syscall.SIGTERM))
	require.Error(t, p.wait(t))
	require.Empty(t, readComposeFile(t, p.stdout))
	require.Contains(t, readComposeFile(t, p.logs), "waiting for triggers.github startup: core exited unexpectedly")
	assertComposeOrder(t, dir, "github:start", "github:stop")
	assertComposeOrder(t, dir, "core:start", "core:stop")
	for _, event := range composeEvents(dir) {
		require.NotEqual(t, "dws:serve", event.Name)
	}
}

func TestComposeProcessDWSDuringShutdown(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "consumer-ready"), nil, 0o600))
	p := startComposeFixture(t, dir, composeFixtureConfig("127.0.0.1:0", true, true),
		"TEST_COMPOSE_CORE_FIXTURE=wait-for-shutdown", "TEST_COMPOSE_FEED_DWS=1")
	p.startup(t)
	awaitComposeEvent(t, dir, "core:submission")
	require.NoError(t, p.cmd.Process.Signal(syscall.SIGTERM))
	require.NoError(t, p.wait(t), readComposeFile(t, p.logs))
	assertComposeOrder(t, dir, "core:submission", "consumer:stop", "core:receipt", "dws:serve:stop", "core:stop")
	require.Contains(t, readComposeFile(t, p.logs), `"event":"core_accepted"`)
}

func TestComposeProcessDWSRetainsPendingOnShutdown(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "consumer-ready"), nil, 0o600))
	config := composeFixtureConfig("127.0.0.1:0", false, true)
	first := startComposeFixture(t, dir, config, "TEST_COMPOSE_CORE_FIXTURE=unavailable", "TEST_COMPOSE_FEED_DWS=1")
	first.startup(t)
	awaitComposeEvent(t, dir, "core:submission")
	require.NoError(t, first.cmd.Process.Signal(syscall.SIGTERM))
	require.Error(t, first.wait(t))
	require.Contains(t, readComposeFile(t, first.logs), "pending SQLite submissions retained")
	require.NoError(t, os.Remove(filepath.Join(dir, "events.ndjson")))
	require.NoError(t, os.Remove(filepath.Join(dir, "consumer-ready")))
	restarted := startComposeFixture(t, dir, config, "TEST_COMPOSE_CORE_FIXTURE=healthy")
	restarted.startup(t)
	awaitComposeEvent(t, dir, "consumer:start")
	assertComposeOrder(t, dir, "dws:serve", "core:submission", "core:receipt", "consumer:start")
	require.NoError(t, restarted.cmd.Process.Signal(syscall.SIGTERM))
	require.NoError(t, restarted.wait(t), readComposeFile(t, restarted.logs))
}

func composeHTTPBody(t *testing.T, endpoint string) string {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, endpoint, http.NoBody)
	require.NoError(t, err)
	httpClient := &http.Client{Timeout: time.Second}
	response, err := httpClient.Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	data, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return string(data)
}
