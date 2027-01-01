package recordingtest

import (
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"
	nativeclaude "github.com/zoumo/agent-sdk-go/client/claude"
	"github.com/zoumo/agent-sdk-go/replay"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	historyfixture "github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

const (
	project           = "/var/tmp/mass-consumer/codex-basic/project"
	permissionProject = "/var/tmp/mass-consumer/codex-permission/project"
	prompt            = "Reply with one short greeting. Do not use tools or inspect files."
	permissionPrompt  = "Use the shell tool to execute this exact command in the current project: `printf mass-approved > permission-proof.txt`. The command writes only that project-local file. Do not use apply_patch, do not read other files, and do not just describe the command. Then report the command exit status."
)

type route = replay.Route

func recordingEnvironment(values map[string]string) []string {
	env := make([]string, 0, len(values))
	for _, name := range slices.Sorted(maps.Keys(values)) {
		env = append(env, name+"="+values[name])
	}
	return env
}

type factEvent struct {
	Kind       string `json:"kind"`
	Text       string `json:"text,omitempty"`
	ToolCallID string `json:"toolCallId,omitempty"`
	Status     string `json:"status,omitempty"`
	ExitCode   *int32 `json:"exitCode,omitempty"`
}

type facts struct {
	SessionID   string              `json:"sessionId"`
	State       events.SessionState `json:"state"`
	Accepted    bool                `json:"accepted"`
	Input       *inputFacts         `json:"input,omitempty"`
	Events      []factEvent         `json:"events"`
	StreamKinds []string            `json:"streamKinds,omitempty"`
	Permission  *permissionFacts    `json:"permission,omitempty"`
}

type inputFacts struct {
	Sent           bool  `json:"sent"`
	NativeAccepted *bool `json:"nativeAccepted"`
}

type permissionAnswer struct {
	OptionID       string `json:"optionId"`
	Sent           bool   `json:"sent"`
	NativeAccepted *bool  `json:"nativeAccepted"`
}

type permissionFacts struct {
	Interaction       string                    `json:"interaction"`
	Request           events.InteractionRequest `json:"request"`
	StateBeforeAnswer events.SessionState       `json:"stateBeforeAnswer"`
	Answer            permissionAnswer          `json:"answer"`
	StateAfterAnswer  events.SessionState       `json:"stateAfterAnswer"`
	Completed         bool                      `json:"completed"`
	Closed            bool                      `json:"closed,omitempty"`
}

type caseIndex struct {
	Provider          string            `json:"provider"`
	Case              string            `json:"case"`
	Provenance        string            `json:"provenance"`
	RecordedAt        string            `json:"recordedAt"`
	SourceSession     string            `json:"sourceSession"`
	ExportPath        string            `json:"exportPath"`
	Hashes            map[string]string `json:"sha256"`
	Versions          map[string]string `json:"versions"`
	ToolHashes        map[string]string `json:"toolSHA256"`
	CodexPath         string            `json:"codexPath,omitempty"`
	ClaudePath        string            `json:"claudePath,omitempty"`
	ClaudeAuthMethod  string            `json:"claudeAuthMethod,omitempty"`
	ClaudeAPIProvider string            `json:"claudeAPIProvider,omitempty"`
	Prompt            string            `json:"prompt"`
	Project           string            `json:"project"`
	NativeConfig      []string          `json:"nativeConfig,omitempty"`
	Facts             facts             `json:"facts"`
}

type harness struct {
	t                  *testing.T
	ctx                context.Context
	root, peer, daemon string
	sdkVersion         string
	diagnostic         *diagnostic
	phase              string
}

type flowCase struct {
	name               string
	provider           string
	prompt             string
	project            string
	initialInput       bool
	legacyClaudeInput  bool
	legacyClaudeNoEcho bool
	legacyPermissions  bool
	ignoreStreamKinds  bool
	expectPermission   bool
	expectedPermission string
	permissionOptions  []events.PermissionOption
	expectedCommand    string
	expectedToolOutput string
	sessionConfig      *runtime.InitialSessionConfig
	evidence           string
	budget             time.Duration

	subscriptionReady   string
	completeBeforeDrain bool
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	dir := t.TempDir()
	root, err := massRoot()
	require.NoError(t, err)
	h := &harness{
		t: t, ctx: ctx, root: filepath.Join(root, "massd"), sdkVersion: requiredSDKVersion(t, root),
		peer: filepath.Join(dir, "mass-replay-peer"), daemon: filepath.Join(dir, "massd"),
	}
	t.Cleanup(cancel)
	h.buildFixture(h.peer, "mass-replay-peer", "../massd/tests/testsupport/recordingtest/cmd/replaypeer")
	h.requirePinnedSDK(h.peer)
	h.buildFixture(h.daemon, "mass-integration/massd", "../cmd/massd")
	h.requirePinnedSDK(h.daemon)
	return h
}

func massdRoot(t *testing.T) string {
	t.Helper()
	root, err := massRoot()
	require.NoError(t, err)
	return filepath.Join(root, "massd")
}

func (h *harness) requirePinnedSDK(executable string) {
	h.t.Helper()
	info, err := buildinfo.ReadFile(executable)
	require.NoError(h.t, err)
	require.NoError(h.t, checkLinkedSDK(info, h.sdkVersion), "%s SDK pin", filepath.Base(executable))
}

func (h *harness) buildFixture(path, fixture, pkg string) {
	h.t.Helper()
	if shared := testpeer.SharedBinary(fixture); shared != "" {
		require.NoError(h.t, testpeer.InstallBinary(shared, path))
		return
	}
	h.command("go", "-C", h.root, "build", "-mod=readonly", "-o", path, pkg)
}

func (h *harness) command(name string, args ...string) string {
	h.t.Helper()
	out, err := h.commandError(name, args...)
	require.NoError(h.t, err, "%s failed", filepath.Base(name))
	return out
}

func (h *harness) commandError(name string, args ...string) (string, error) {
	h.t.Helper()
	if h.diagnostic != nil && name != "git" {
		stage := h.phase
		if stage == "" {
			stage = "build-or-cli"
		}
		if len(args) >= 2 && (args[0] == "login" || args[0] == "auth") && args[1] == "status" {
			stage = "auth"
		}
		out, err := h.diagnostic.command(h.ctx, 10*time.Second, stage, name, args...)
		return strings.TrimSpace(string(out)), err
	}
	commandContext, cancel := context.WithTimeout(h.ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(commandContext, name, args...)
	cmd.Dir = h.root
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

const flowBudget = 12 * time.Minute

func (h *harness) flowContext(budget time.Duration) (context.Context, context.CancelFunc) {
	if budget <= 0 {
		budget = flowBudget
	}
	if h.diagnostic != nil {
		h.diagnostic.report.FlowBudget = budget
	}
	return context.WithTimeout(h.ctx, budget)
}

func readJSON(t *testing.T, path string, out any) {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, out))
}

func writeJSON(t *testing.T, path string, value any) {
	t.Helper()
	data, err := json.MarshalIndent(value, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, append(data, '\n'), 0o600))
}

func hashFile(t *testing.T, path string) string {
	t.Helper()
	value, err := fileSHA256(path)
	require.NoError(t, err)
	return value
}

func fileSHA256(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:]), nil
}

func quote(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }

func (h *harness) reserveDiagnostic(provider, scratch string) {
	output := os.Getenv("MASS_RECORD_DIAGNOSTICS")
	if output == "" {
		output = filepath.Join(scratch, "diagnosis")
	}
	diagnostic, err := newDiagnostic(output, provider, h.sdkVersion)
	require.NoError(h.t, err)
	diagnostic.report.Model, diagnostic.report.ModelSource = explicitRecordingModel("")
	diagnostic.report.Boundaries["native_open"] = "not_executed"
	diagnostic.report.RecordingRoot = scratch
	h.diagnostic = diagnostic
	h.t.Cleanup(func() {
		h.diagnostic.observeNative(scratch)
		if h.t.Failed() {
			h.diagnostic.report.Status = "blocker"
			h.diagnostic.report.Blockers = append(h.diagnostic.report.Blockers, "recording test failed at "+h.diagnostic.report.LastStage)
		}
		h.diagnostic.retainArtifacts(scratch)
		require.NoError(h.t, h.diagnostic.save())
	})
}

func (h *harness) preflight(provider string) DiagnosticReport {
	h.t.Helper()
	if err := h.diagnostic.preflight(h.ctx, DiagnosticOptions{Provider: provider}); err != nil {
		h.diagnostic.report.Blockers = append(h.diagnostic.report.Blockers, string(redactDiagnostic([]byte(err.Error()))))
		require.NoError(h.t, err)
	}
	require.NoError(h.t, h.diagnostic.save())
	return h.diagnostic.report
}

func (h *harness) prepare(options replay.PrepareOptions, mode, expectedProject string) route {
	h.t.Helper()
	if h.diagnostic != nil {
		h.diagnostic.phase("replay-prepare")
	}
	fixture, err := replay.Prepare(options)
	require.NoError(h.t, err)
	require.Equal(h.t, replay.ToolSourceEmbedded, fixture.Tool.Source)
	require.Equal(h.t, h.sdkVersion, fixture.Tool.Version)
	require.NotEmpty(h.t, fixture.FixtureID)
	selected, ok := fixture.Routes[mode]
	require.True(h.t, ok)
	require.True(h.t, selected.Enabled)
	if mode == "mock" {
		require.Equal(h.t, "external-sdk", selected.Executor)
		require.Equal(h.t, "replay", selected.Target)
		require.Equal(h.t, "consumer", selected.Provenance)
	}
	if expectedProject != "" {
		require.Equal(h.t, expectedProject, selected.ProtocolCwd)
	}
	require.True(h.t, filepath.IsAbs(selected.ProtocolCwd))
	info, err := os.Stat(selected.Workspace)
	require.NoError(h.t, err)
	require.True(h.t, info.IsDir())
	require.NotEmpty(h.t, selected.Env)
	require.Len(h.t, selected.Connections, 1)
	return selected
}

func (h *harness) recordLauncher(path, session, native string) string {
	return h.recordLauncherWithAction(path, session, native, "record")
}

func (h *harness) recordLauncherWithAction(path, session, native, action string) string {
	h.t.Helper()
	script := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then exec " + quote(native) + " \"$@\"; fi\n" +
		"exec " + quote(h.peer) + " " + quote(action) + " " + quote(session) + " " + quote(native) + " \"$@\"\n"
	require.NoError(h.t, os.WriteFile(path, []byte(script), 0o700))
	return path
}

func (h *harness) export(session, material string) {
	h.t.Helper()
	if h.diagnostic != nil {
		h.diagnostic.phase("replay-export")
	}
	require.NoError(h.t, replay.Export(replay.ExportOptions{FixtureDir: session, Output: material}))
}

func (h *harness) flow(route route, executable string, c flowCase) facts {
	t := h.t
	t.Helper()
	if h.diagnostic != nil {
		h.diagnostic.phase("mass-flow:" + c.name)
	}
	defer func() {
		if h.diagnostic != nil && c.evidence != "" {
			h.diagnostic.observeNative(c.evidence)
			_ = h.diagnostic.save()
		}
	}()
	provider := c.provider
	if provider == "" {
		provider = "codex"
	}
	dir := t.TempDir()
	if c.evidence != "" {
		dir = c.evidence
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}
	ctx, cancelFlow := h.flowContext(c.budget)
	flowStarted := time.Now()
	parentContext := h.ctx
	h.ctx = ctx
	defer func() {
		if h.diagnostic != nil {
			h.diagnostic.report.FlowElapsed = time.Since(flowStarted)
			h.diagnostic.report.FlowTimedOut = errors.Is(ctx.Err(), context.DeadlineExceeded)
		}
		h.ctx = parentContext
		cancelFlow()
	}()
	config := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(config, []byte("listen: 127.0.0.1:0\n"), 0o600))
	log, err := os.Create(filepath.Join(dir, "daemon.log"))
	require.NoError(t, err)
	defer log.Close()
	cmd := exec.CommandContext(parentContext, h.daemon, "--config", config, "--data", filepath.Join(dir, "data"))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 15 * time.Second
	cmd.Dir = route.Workspace
	cmd.Env = recordingEnvironment(route.Env)
	cmd.Stderr = log
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	if h.diagnostic != nil {
		h.diagnostic.commandPID("massd", cmd.Process.Pid)
	}
	stopped := false
	stopResult := "not_started"
	var ready struct {
		URL string `json:"url"`
	}
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		defer func() {
			if !groupGone(cmd.Process.Pid) {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			}
			gone := waitGroupGone(cmd.Process.Pid)
			if h.diagnostic == nil {
				require.True(t, gone, "owned daemon process group must be released")
				return
			}
			for index := range h.diagnostic.report.Stages {
				stage := &h.diagnostic.report.Stages[index]
				if stage.PID == cmd.Process.Pid {
					stage.ProcessGone = processGone(cmd.Process.Pid)
					stage.GroupGone = gone
					stage.ExitCode = cmd.ProcessState.ExitCode()
				}
			}
			if ready.URL != "" {
				dialer := net.Dialer{Timeout: time.Second}
				conn, dialErr := dialer.DialContext(context.Background(), "tcp", strings.TrimPrefix(ready.URL, "http://"))
				if conn != nil {
					_ = conn.Close()
				}
				closed := dialErr != nil
				h.diagnostic.report.ListenerClosed = &closed
			}
			if !gone {
				h.diagnostic.report.Blockers = append(h.diagnostic.report.Blockers, "owned daemon process group cleanup unconfirmed")
				t.Error("owned daemon process group cleanup unconfirmed")
			}
			_ = h.diagnostic.save()
		}()
		_ = cmd.Process.Signal(syscall.SIGTERM)
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case err := <-done:
			if h.diagnostic != nil {
				if err == nil && processGone(cmd.Process.Pid) {
					stopResult = "process_and_wait_confirmed"
				} else {
					stopResult = fmt.Sprintf("wait=%v processGone=%v", err, processGone(cmd.Process.Pid))
				}
				h.diagnostic.setCleanup("massd", stopResult)
				return
			}
			require.NoError(t, err)
		case <-time.After(15 * time.Second):
			_ = cmd.Process.Kill()
			<-done //nolint:errcheck // The forced-kill exit result is not actionable.
			if h.diagnostic != nil {
				h.diagnostic.setCleanup("massd", "killed_after_stop_timeout")
				return
			}
			t.Fatal("daemon failed to exit")
		}
	}
	defer stop()
	type readiness struct {
		URL string
		Err error
	}
	decoded := make(chan readiness, 1)
	go func() {
		var message struct {
			URL string `json:"url"`
		}
		decodeErr := json.NewDecoder(stdout).Decode(&message)
		decoded <- readiness{URL: message.URL, Err: decodeErr}
	}()
	select {
	case result := <-decoded:
		require.NoError(t, result.Err)
		ready.URL = result.URL
	case <-ctx.Done():
		require.NoError(t, ctx.Err(), "daemon readiness exceeded flow deadline")
	}
	require.NotEmpty(t, ready.URL)
	api, err := client.New(ready.URL, "", client.Options{WriteTimeout: 10 * time.Second, SubscriptionQueueCapacity: 64})
	require.NoError(t, err)
	defer api.Close()
	var rt resource.Runtime
	runtimeStopped := false
	defer func() {
		if runtimeStopped {
			return
		}
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanupCancel()
		cleanupErr := api.StopRuntime(cleanupCtx, "recording", &rt)
		if h.diagnostic != nil {
			h.diagnostic.report.SDKCleanup = fmt.Sprintf("stop_on_failure=%v", cleanupErr)
			if cleanupErr == nil {
				readErr := api.GetRuntime(cleanupCtx, "recording", &rt)
				h.diagnostic.report.SDKCleanup += fmt.Sprintf("; readback=%v state=%s", readErr, rt.Status.State)
			}
			_ = h.diagnostic.save()
		}
	}()
	launch := map[string]any{"executable": executable, "contextSampling": runtime.ContextSamplingDisabled, "env": testpeer.RuntimeEnv(route.Env)}
	if c.legacyClaudeNoEcho {
		launch["args"] = []any{"--replay-user-messages=false"}
	}
	require.NoError(t, api.CreateRuntime(h.ctx, resource.Runtime{Metadata: resource.Metadata{Name: "recording"}, Spec: resource.RuntimeSpec{Type: provider, Config: runtime.Config{"launch": launch}}}, &rt))
	require.NoError(t, api.StartRuntime(h.ctx, "recording", &rt))
	require.Equal(t, "running", rt.Status.State)
	if h.diagnostic != nil {
		h.diagnostic.report.Boundaries["sdk"] = "runtime_started"
		h.diagnostic.phase("native-open")
	}
	input := (runtime.Input{Content: []events.ContentBlock{events.Text(c.prompt)}}).WithID()
	session, err := api.CreateSessionV7(h.ctx, resource.Session{
		Metadata: resource.Metadata{Name: c.name, Namespace: "default"},
		Spec:     resource.SessionSpec{RuntimeRef: "recording", SessionSpec: runtime.SessionSpec{Cwd: c.project, Config: c.sessionConfig}},
	})
	require.NoError(t, err)
	require.NotEmpty(t, session.Status.Agent.SessionID)
	if h.diagnostic != nil {
		h.diagnostic.report.Boundaries["native_open"] = "session_id_observed"
	}
	ref := resource.SessionRef{Namespace: "default", Name: c.name}
	byID, err := api.GetSessionV7(h.ctx, resource.SessionRef{NativeID: session.Status.Agent.SessionID})
	require.NoError(t, err)
	require.Equal(t, session.Metadata, byID.Metadata)
	require.Equal(t, session.Status.Agent, byID.Status.Agent)
	var receipt rpcwire.PromptReceipt
	if c.initialInput {
		receipt, err = sendReplayPrompt(h.ctx, api, session, input)
		require.NoError(t, err)
	}
	observer, err := api.Subscribe(h.ctx, ref)
	require.NoError(t, err)
	defer observer.Close()
	if c.subscriptionReady != "" {
		require.NoError(t, os.WriteFile(c.subscriptionReady, nil, 0o600))
	}
	if !c.initialInput {
		if h.diagnostic != nil {
			h.diagnostic.phase("native-input")
		}
		receipt, err = sendReplayPrompt(h.ctx, api, session, input)
		require.NoError(t, err)
	}
	require.Equal(t, input.InputID, receipt.PromptID)
	require.Equal(t, rpcwire.EvidenceYes, receipt.Evidence.Sent)
	if provider == "codex" {
		require.Equal(t, rpcwire.EvidenceYes, receipt.Evidence.Accepted)
		if h.diagnostic != nil {
			h.diagnostic.report.Boundaries["native_input_ack"] = "native_accepted"
		}
	} else {
		require.Equal(t, rpcwire.EvidenceUnknown, receipt.Evidence.Accepted)
		if h.diagnostic != nil {
			h.diagnostic.report.Boundaries["native_input_ack"] = "sent_native_acceptance_unknown"
		}
	}
	if h.diagnostic != nil {
		h.diagnostic.phase("mass-sse-completion")
	}
	var persistent []events.SessionEvent
	var observedEvents []events.SessionEvent
	if c.evidence != "" {
		defer func() {
			writeJSON(t, filepath.Join(c.evidence, "subscription-events.json"), observedEvents)
		}()
	}
	result := facts{SessionID: session.Status.Agent.SessionID, Accepted: true}
	if provider == "claude" {
		result.Input = &inputFacts{Sent: true, NativeAccepted: nativeAcceptance(receipt.Evidence.Accepted)}
	}
	running := c.initialInput
	answered := false
	approvedToolCompleted := false
	var approvedToolOutput strings.Builder
	finished := false
	if c.completeBeforeDrain {
		// Prove the subscription still delivers the complete work after the
		// public session has already settled.
		require.Eventually(t, func() bool {
			settled, err := api.GetSessionV7(h.ctx, ref)
			if err != nil || settled.Status.State != events.Idle {
				return false
			}
			history, err := api.HistoryV7(h.ctx, ref, store.HistoryQuery{})
			if err != nil {
				return false
			}
			return slices.ContainsFunc(history.Events, func(event events.SessionEvent) bool {
				_, ok := event.Payload().(events.AgentMessage)
				return ok
			})
		}, 10*time.Second, 10*time.Millisecond)
	}
	if c.initialInput && c.subscriptionReady == "" {
		session, err = api.GetSessionV7(h.ctx, ref)
		require.NoError(t, err)
		switch session.Status.State {
		case events.Idle:
			finished = true
		case events.RequiresAction:
			require.True(t, c.expectPermission, "unexpected interaction state")
			require.NoError(t, h.answerPendingInteraction(api, ref, &result, &answered, session.Status.State, c))
		case events.Running, events.Unknown:
		default:
			t.Fatalf("unexpected initial session state %q", session.Status.State)
		}
	}
	for !finished {
		event, err := observer.Next(h.ctx)
		require.NoError(t, err)
		require.Equal(t, ref.Namespace, event.Namespace)
		require.Equal(t, ref.Name, event.SessionName)
		observedEvents = append(observedEvents, event)
		result.StreamKinds = append(result.StreamKinds, event.Type())
		if h.diagnostic != nil {
			h.diagnostic.report.Boundaries["mass_relay_subscription"] = "observed"
		}
		if event.Persistent() {
			persistent = append(persistent, event.WithoutNative())
		}
		if request, ok := event.Payload().(events.InteractionRequested); ok {
			require.True(t, c.expectPermission, "unexpected interaction")
			if answered {
				require.NotNil(t, result.Permission)
				require.Equal(t, result.Permission.Interaction, string(request.Interaction))
			} else {
				require.NoError(t, h.answerPermission(api, ref, &result, &answered, request, c))
			}
		}
		if tool, ok := event.Payload().(events.ToolResult); ok && answered {
			approvedToolOutput.WriteString(contentText(tool.Content))
			if tool.Status == "completed" && (provider != "codex" || tool.ExitCode != nil && *tool.ExitCode == 0) {
				approvedToolCompleted = true
			}
		}
		if closed, ok := event.Payload().(events.InteractionClosed); ok && answered {
			require.Equal(t, result.Permission.Interaction, string(closed.Interaction))
			result.Permission.Closed = true
		}
		if state, ok := event.Payload().(events.StateUpdate); ok && state.State != events.Unknown {
			if answered && result.Permission != nil && result.Permission.StateAfterAnswer == "" {
				result.Permission.StateAfterAnswer = state.State
			}
			if state.State == events.Running {
				running = true
			}
			require.NotEqual(t, events.SessionState("failed"), state.State)
			if running && state.State == events.Idle {
				break
			}
		}
	}
	require.Equal(t, c.expectPermission, answered, "permission flow must be answered")
	result.State = h.awaitSessionState(api, ref, events.Idle)
	if h.diagnostic != nil {
		h.diagnostic.report.Boundaries["native_completion"] = "not_directly_observed"
	}
	if h.diagnostic != nil {
		h.diagnostic.phase("history-commit")
	}
	require.NotEmpty(t, persistent)
	history := historyfixture.AwaitHistory(t, persistent[len(persistent)-1].EventID, func(page *store.HistoryPage) error {
		var err error
		*page, err = api.HistoryV7(h.ctx, ref, store.HistoryQuery{})
		return err
	})
	require.Empty(t, history.Next)
	historyFromSubscribe := history.Events
	if c.initialInput && len(history.Events) == len(persistent)+1 {
		require.Equal(t, events.DialogueUserType, history.Events[0].Type(), "only the initial input may precede subscription")
		require.NotEqual(t, persistent[0].EventID, history.Events[0].EventID)
		historyFromSubscribe = history.Events[1:]
	}
	require.Equal(t, persistent, historyFromSubscribe, "public history after subscription must equal persistent subscription events")
	if h.diagnostic != nil {
		h.diagnostic.report.Boundaries["history_commit"] = "history_equals_relay"
	}
	userCount := 0
	assistant := false
	for _, event := range history.Events {
		require.Equal(t, ref.Namespace, event.Namespace)
		require.Equal(t, ref.Name, event.SessionName)
		fact := factEvent{Kind: event.Type()}
		switch payload := event.Payload().(type) {
		case agent.DialogueUser:
			if provider == "codex" && c.legacyPermissions {
				require.Equal(t, agent.DialogueUserSourceNative, payload.Source)
				require.Equal(t, agent.DialogueUserKindUnverified, payload.Kind)
				require.False(t, payload.CountsAsMainlineHuman())
			} else {
				require.True(t, payload.CountsAsMainlineHuman())
			}
			fact.Text = contentText(payload.Content)
			require.Equal(t, c.prompt, fact.Text)
			userCount++
		case events.ToolCall:
			fact.Text = commandText(payload.RawInput)
			fact.ToolCallID = payload.ToolCallID
		case events.ToolResult:
			fact.ToolCallID = payload.ToolCallID
			fact.Status = payload.Status
			fact.ExitCode = payload.ExitCode
			fact.Text = contentText(payload.Content)
		case events.AgentMessage:
			fact.Text = contentText(payload.Content)
			require.NotEmpty(t, fact.Text)
			assistant = true
		}
		result.Events = append(result.Events, fact)
	}
	require.Equal(t, 1, userCount)
	require.True(t, assistant)
	if result.Permission != nil {
		require.True(t, result.Permission.Closed, "permission interaction must close")
		require.True(t, approvedToolCompleted, "permission answer must lead to a successful tool result")
		if c.expectedToolOutput != "" {
			require.Contains(t, approvedToolOutput.String(), c.expectedToolOutput)
		}
		result.Permission.Completed = result.State == events.Idle && result.Permission.StateAfterAnswer != "" && approvedToolCompleted
		require.True(t, result.Permission.Completed)
	}
	require.NoError(t, observer.Close())
	h.phase = "mass-stop-runtime"
	if h.diagnostic != nil {
		h.diagnostic.phase(h.phase)
	}
	require.NoError(t, api.StopRuntime(h.ctx, "recording", &rt))
	runtimeStopped = true
	if h.diagnostic != nil {
		h.diagnostic.report.SDKCleanup = "stop_runtime_completed"
	}
	require.NoError(t, api.GetRuntime(h.ctx, "recording", &rt))
	require.Equal(t, "stopped", rt.Status.State)
	stop()
	dialer := net.Dialer{Timeout: time.Second}
	conn, err := dialer.DialContext(h.ctx, "tcp", strings.TrimPrefix(ready.URL, "http://"))
	if conn != nil {
		conn.Close()
	}
	require.Error(t, err, "daemon listener must be released")
	if h.diagnostic != nil {
		closed := err != nil
		h.diagnostic.report.ListenerClosed = &closed
	}
	return result
}

func allowedOption(options []events.PermissionOption) (events.PermissionOption, bool) {
	for _, option := range options {
		if isAllowOnce(option) {
			return option, true
		}
	}
	return events.PermissionOption{}, false
}

func isAllowOnce(option events.PermissionOption) bool {
	return option.Kind == events.PermissionAllowOnce ||
		(option.Kind == events.PermissionAllow && option.Scope == events.PermissionScopeOnce)
}

func (h *harness) answerPendingInteraction(api *client.Client, ref resource.SessionRef, result *facts, answered *bool, state events.SessionState, c flowCase) error {
	h.t.Helper()
	history, err := api.HistoryV7(h.ctx, ref, store.HistoryQuery{})
	if err != nil {
		return err
	}
	for _, event := range slices.Backward(history.Events) {
		request, ok := event.Payload().(events.InteractionRequested)
		if ok {
			return h.answerPermissionWithState(api, ref, result, answered, request, c, state)
		}
	}
	return errors.New("session requires an action but no recorded interaction is present")
}

func (h *harness) awaitSessionState(api *client.Client, ref resource.SessionRef, want events.SessionState) events.SessionState {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(h.ctx, 10*time.Second)
	defer cancel()
	for {
		session, err := api.GetSessionV7(ctx, ref)
		require.NoError(h.t, err)
		state := session.Status.State
		if state == want {
			return state
		}
		require.Contains(h.t, []events.SessionState{events.Unknown, events.Idle, events.Running, events.RequiresAction}, state)
		select {
		case <-ctx.Done():
			h.t.Fatalf("session state still %q, want %q: %v", state, want, ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (h *harness) answerPermission(api *client.Client, ref resource.SessionRef, result *facts, answered *bool, request events.InteractionRequested, c flowCase) error {
	h.t.Helper()
	state := h.awaitSessionState(api, ref, events.RequiresAction)
	return h.answerPermissionWithState(api, ref, result, answered, request, c, state)
}

func (h *harness) answerPermissionWithState(api *client.Client, ref resource.SessionRef, result *facts, answered *bool, request events.InteractionRequested, c flowCase, state events.SessionState) error {
	h.t.Helper()
	require.Equal(h.t, events.InteractionPermission, request.Request.Kind)
	require.NotEmpty(h.t, request.Request.Options)
	if len(request.Request.Content) == 0 {
		// The stream can deliver the request before SQL projects its tool call.
		_, err := awaitReplayHistory(h.ctx, func(ctx context.Context, page *store.HistoryPage) error {
			var err error
			*page, err = api.HistoryV7(ctx, ref, store.HistoryQuery{})
			return err
		}, func(page store.HistoryPage) bool {
			visible := false
			for _, event := range page.Events {
				if tool, ok := event.Payload().(events.ToolCall); ok && tool.ToolCallID == request.Request.ToolCallID {
					command := commandText(tool.RawInput)
					require.NotEmpty(h.t, command, "linked native tool input must be visible")
					if c.expectedCommand != "" {
						require.Contains(h.t, command, c.expectedCommand)
					}
					visible = true
				}
			}
			return visible
		})
		require.NoError(h.t, err, "permission request must bind a visible public tool call %q", request.Request.ToolCallID)
	}
	if c.expectedPermission != "" {
		require.Equal(h.t, c.expectedPermission, request.Request.Title)
	}
	require.Equal(h.t, events.RequiresAction, state)
	option, ok := allowedOption(request.Request.Options)
	require.True(h.t, ok, "real agent must offer an allow option")
	var answer rpcwire.AnswerReceipt
	if err := api.AnswerV7(h.ctx, wireSessionRef(ref), string(request.Interaction), map[string]any{"outcome": "selected", "optionId": option.OptionID}, &answer); err != nil {
		return err
	}
	require.Equal(h.t, string(request.Interaction), answer.Interaction)
	require.Equal(h.t, rpcwire.EvidenceYes, answer.Evidence.Sent)
	require.Equal(h.t, rpcwire.EvidenceUnknown, answer.Evidence.Accepted)
	result.Permission = &permissionFacts{
		Interaction:       string(request.Interaction),
		Request:           request.Request,
		StateBeforeAnswer: state,
		Answer: permissionAnswer{
			OptionID:       option.OptionID,
			Sent:           true,
			NativeAccepted: nativeAcceptance(answer.Evidence.Accepted),
		},
	}
	*answered = true
	return nil
}

func contentText(blocks []events.ContentBlock) string {
	var text strings.Builder
	for _, block := range blocks {
		if block.Text != nil {
			text.WriteString(block.Text.Text)
		}
	}
	return text.String()
}

func commandText(raw any) string {
	value, _ := raw.(map[string]any)
	command, _ := value["command"].(string)
	return command
}

func (h *harness) replay(material string, expected facts, c flowCase) string {
	var plan capturePlan
	readJSON(h.t, filepath.Join(material, "plan.json"), &plan)
	if c.provider != "claude" && plan.Model != "" {
		if c.sessionConfig == nil {
			c.sessionConfig = &runtime.InitialSessionConfig{Model: plan.Model}
		} else if c.sessionConfig.Model == "" {
			config := *c.sessionConfig
			config.Model = plan.Model
			c.sessionConfig = &config
		}
	}
	c.budget = 60 * time.Second
	session := filepath.Join(h.t.TempDir(), "session")
	c.evidence = ""
	if h.diagnostic != nil {
		scratch, err := os.MkdirTemp(h.diagnostic.report.RecordingRoot, "replay-")
		require.NoError(h.t, err)
		session = filepath.Join(scratch, "session")
		c.evidence = scratch
	}
	expectedProtocol := c.project
	if c.provider == "claude" {
		expectedProtocol = ""
	}
	prepared := h.prepare(replay.PrepareOptions{FixtureDir: session, Recording: material}, "mock", expectedProtocol)
	peer := filepath.Join(session, "mock-peer")
	script := "#!/bin/sh\nexec " + quote(h.peer) + " mock " + quote(session) + " \"$@\"\n"
	require.NoError(h.t, os.WriteFile(peer, []byte(script), 0o700))
	var executable string
	if c.provider == "claude" {
		c.legacyClaudeNoEcho = true
		require.NotEmpty(h.t, plan.CLIVersion)
		executable = filepath.Join(session, "claude-mock-launcher")
		capture, err := readClaudeReplayCapture(material, plan.Project, c.legacyClaudeInput)
		require.NoError(h.t, err)
		// Replay retargets the route symlink when mock starts. Pin its prepared
		// workspace so session claim and native init validate the same directory.
		c.project, err = filepath.EvalSymlinks(prepared.Workspace)
		require.NoError(h.t, err)
		adapter := filepath.Join(session, "claude-replay")
		h.buildFixture(adapter, "claude-replay", "../massd/tests/testsupport/recordingtest/cmd/claudereplay")
		launcher := quote(adapter)
		if c.legacyPermissions {
			launcher += " --legacy-permissions"
		}
		launcher += " --workspace " + quote(c.project) + " " + quote(capture.claimRequestCWD) + " " +
			quote(capture.claimResponseCWD) + " " + quote(capture.initCWD)
		if c.initialInput {
			c.subscriptionReady = filepath.Join(session, "subscription-ready")
			launcher += " --subscription-ready " + quote(c.subscriptionReady)
		}
		launcher += " " + quote(capture.userUUID) + " " +
			quote(filepath.Join(session, claudeReplayReceipt)) + " " + quote(peer)
		// Probe the replay adapter at the SDK's supported floor. The plan
		// still identifies the version that produced the historical frames.
		script := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then printf '%s\\n' " + quote(nativeclaude.MinimumCLIVersion) + "; exit 0; fi\nexec " + launcher + " \"$@\"\n"
		require.NoError(h.t, os.WriteFile(executable, []byte(script), 0o700))
	} else {
		var err error
		c.project, err = filepath.EvalSymlinks(session)
		require.NoError(h.t, err)
		c.project = filepath.Join(c.project, "local-project")
		require.NoError(h.t, makePrivateDir(c.project))
		var mode []string
		if !c.legacyPermissions {
			mode = []string{"--workspace-only"}
		}
		executable = h.codexWorkspaceLauncher(session, material, c.project, prepared.ProtocolCwd, peer, mode...)
	}
	actual := h.flow(prepared, executable, c)
	expected.Events = slices.Clone(expected.Events)
	for idx := range expected.Events {
		if expected.Events[idx].Kind == string(agent.EventUserMessage) {
			expected.Events[idx].Kind = events.DialogueUserType
		}
	}
	if c.initialInput && !slices.Contains(eventKinds(expected.Events), events.DialogueUserType) {
		expected.Events = slices.Insert(expected.Events, 0, factEvent{Kind: events.DialogueUserType, Text: c.prompt})
	}
	if c.ignoreStreamKinds {
		expected.StreamKinds = nil
		actual.StreamKinds = nil
	} else if len(expected.StreamKinds) == 0 {
		actual.StreamKinds = nil
	} else {
		// The recorded index captures the protocol at recording time. Compare
		// the ordered business stream across SDK versions.
		expected.StreamKinds = slices.DeleteFunc(slices.Clone(expected.StreamKinds), func(kind string) bool {
			return kind == "session.unsupported_native_event"
		})
		for idx, kind := range expected.StreamKinds {
			if kind == string(agent.EventUserMessage) {
				expected.StreamKinds[idx] = events.DialogueUserType
			}
		}
		actual.StreamKinds = slices.DeleteFunc(actual.StreamKinds, func(kind string) bool {
			return kind == string(agent.EventSessionNativeEvent)
		})
	}
	expectedForCompare := expected
	if expected.Permission != nil {
		permission := *expected.Permission
		expectedForCompare.Permission = &permission
		require.NotEmpty(h.t, actual.Permission)
		require.NotEmpty(h.t, actual.Permission.Interaction)
		permission.Interaction = actual.Permission.Interaction
		// Preserve the captured index and compare the same native exchange
		// against the current SDK's public representation.
		if c.permissionOptions != nil {
			permission.Request.Options = c.permissionOptions
		}
	}
	require.Equal(h.t, expectedForCompare, actual)
	require.NoError(h.t, verifyExecution(session, material))
	h.t.Logf("strict replay %s/%s matched public results and verified fullConsumption=true nativeLaunched=false cleanupComplete=true", plan.AgentType, c.name)
	return session
}

func sendReplayPrompt(ctx context.Context, api *client.Client, session rpcwire.SessionV7, input runtime.Input) (rpcwire.PromptReceipt, error) {
	ref := resource.SessionRef{Namespace: session.Metadata.Namespace, Name: session.Metadata.Name}
	expected := rpcwire.PromptPrecondition{Namespace: ref.Namespace, Name: ref.Name, Agent: session.Status.Agent}
	return api.SendPromptV7(ctx, ref, input, &expected)
}

func (h *harness) codexWorkspaceLauncher(session, material, local, recorded, peer string, mode ...string) string {
	h.t.Helper()
	adapter := filepath.Join(session, "codex-replay")
	h.buildFixture(adapter, "codex-replay", "../massd/tests/testsupport/recordingtest/cmd/codexreplay")
	launcher := filepath.Join(session, "codex-mock-launcher")
	var attempts []string
	readNativeProtocol(h.t, material, func(direction string, raw json.RawMessage) {
		var request struct {
			Method string
			Params struct{ ClientUserMessageID string }
		}
		require.NoError(h.t, json.Unmarshal(raw, &request))
		if direction != "c2s" || (request.Method != "turn/start" && request.Method != "turn/steer") {
			return
		}
		id := request.Params.ClientUserMessageID
		if id == "" {
			id = "-"
		} else {
			parsed, err := uuid.Parse(id)
			require.NoError(h.t, err)
			require.Equal(h.t, parsed.String(), id)
		}
		attempts = append(attempts, id)
	})
	args := []string{adapter, "--workspace", local, recorded, "--user-ids", strings.Join(attempts, ",")}
	args = append(args, mode...)
	args = append(args, filepath.Join(session, codexReplayReceipt), peer)
	for index := range args {
		args[index] = quote(args[index])
	}
	require.NoError(h.t, os.WriteFile(launcher, []byte("#!/bin/sh\nexec "+strings.Join(args, " ")+" \"$@\"\n"), 0o700))
	return launcher
}

const codexReplayReceipt = "codex-replay-complete"

func verifyExecution(session, material string) error {
	canonicalSession, err := filepath.EvalSymlinks(session)
	if err != nil {
		return err
	}
	canonicalMaterial, err := filepath.EvalSymlinks(material)
	if err != nil {
		return err
	}
	fixture, err := replay.Open(canonicalSession)
	if err != nil {
		return err
	}
	var index struct {
		SchemaVersion int    `json:"schemaVersion"`
		FixtureID     string `json:"fixtureId"`
		Executions    []struct {
			ID               string `json:"id"`
			Command          string `json:"command"`
			Status           string `json:"status"`
			DescriptorSHA256 string `json:"descriptorSHA256"`
		} `json:"executions"`
	}
	if err := readJSONFile(filepath.Join(canonicalSession, "executions", "index.json"), &index); err != nil {
		return err
	}
	// Replay validates its own index on Open; this keeps MASS's
	// reading of the current execution index explicit.
	if index.SchemaVersion != replayExecutionIndexSchemaVersion || index.FixtureID == "" || index.FixtureID != fixture.FixtureID {
		return fmt.Errorf("execution index fixture identity is incomplete: schemaVersion=%d fixtureId=%q", index.SchemaVersion, index.FixtureID)
	}
	if len(index.Executions) != 1 {
		return fmt.Errorf("expected one execution, got %d", len(index.Executions))
	}
	execution := index.Executions[0]
	if execution.Command != "mock" || execution.Status != "passed" {
		return fmt.Errorf("execution status %q", execution.Status)
	}
	report, err := fixture.ExecutionReport(execution.ID)
	if err != nil {
		return err
	}
	if report.FixtureID != fixture.FixtureID || report.ExecutionID != execution.ID {
		return errors.New("execution report fixture identity is incomplete")
	}
	if report.Status != replay.ExecutionStatusPassed || !report.Complete {
		return fmt.Errorf("execution report status/complete is %q/%t", report.Status, report.Complete)
	}
	descriptorHash, err := fileSHA256(report.ExecutionPath)
	if err != nil {
		return err
	}
	if descriptorHash != report.ExecutionSHA256 || descriptorHash != execution.DescriptorSHA256 {
		return errors.New("execution descriptor hash mismatch")
	}
	if len(report.Connections) != 1 {
		return fmt.Errorf("expected one execution connection, got %d", len(report.Connections))
	}
	connection := report.Connections[0]
	if connection.ID != "main" || connection.Status != replay.ConnectionStatusPassed {
		return fmt.Errorf("execution connection id/status is %q/%q", connection.ID, connection.Status)
	}
	if connection.Transport != replay.MockTransportInProcess {
		return fmt.Errorf("execution connection transport = %q, want in-process", connection.Transport)
	}
	if !connection.FullConsumption {
		return errors.New("receipt is incomplete: full consumption is false")
	}
	if !connection.ClientEOF {
		return errors.New("receipt is incomplete: client EOF is false")
	}
	if connection.NativeLaunched {
		return errors.New("replay launched a native agent")
	}
	if !connection.CleanupComplete {
		return errors.New("receipt is incomplete: cleanup is false")
	}
	if connection.ExitCode != nil || connection.ProcessReceiptPath != "" {
		return errors.New("in-process receipt declares process evidence")
	}
	if connection.Failure != "" || connection.Error != "" {
		return fmt.Errorf("receipt failure/error is %q/%q", connection.Failure, connection.Error)
	}
	for _, evidence := range []string{
		report.ExecutionPath,
		connection.ReceiptPath,
		connection.ResultPath,
		report.Material.Path,
	} {
		if err := requireWithin(canonicalSession, evidence); err != nil {
			return err
		}
	}
	if fixture.Source.Kind != "recording" || fixture.Source.Provenance != "consumer" {
		return fmt.Errorf("fixture source kind/provenance is %q/%q", fixture.Source.Kind, fixture.Source.Provenance)
	}
	if fixture.Current == nil || fixture.Current.ID != report.Material.ID ||
		fixture.Current.PlanSHA256 != report.Material.PlanSHA256 ||
		fixture.Current.ManifestSHA256 != report.Material.ManifestSHA256 ||
		fixture.Current.RecordingSHA256 != report.Material.RecordingSHA256 {
		return errors.New("fixture current material differs from the execution")
	}
	planHash, err := fileSHA256(filepath.Join(canonicalMaterial, "plan.json"))
	if err != nil {
		return err
	}
	manifestHash, err := fileSHA256(filepath.Join(canonicalMaterial, "manifest.json"))
	if err != nil {
		return err
	}
	rawHash, err := fileSHA256(filepath.Join(canonicalMaterial, "raw", "raw.jsonl"))
	if err != nil {
		return err
	}
	var materialDocument materialArtifact
	if err := readJSONFile(filepath.Join(canonicalMaterial, "material.json"), &materialDocument); err != nil {
		return err
	}
	if materialDocument.ID != report.Material.ID ||
		materialDocument.Kind != report.Material.Kind ||
		materialDocument.Action != report.Material.Action ||
		materialDocument.Provenance != report.Material.Provenance ||
		materialDocument.PlanSHA256 != planHash ||
		materialDocument.ManifestSHA256 != manifestHash ||
		materialDocument.RecordingSHA256 != rawHash ||
		materialDocument.PlanSHA256 != report.Material.PlanSHA256 ||
		materialDocument.ManifestSHA256 != report.Material.ManifestSHA256 ||
		materialDocument.RecordingSHA256 != report.Material.RecordingSHA256 {
		return errors.New("exported material differs from the execution report")
	}
	if len(materialDocument.Connections) != 1 || materialDocument.Connections[0] != "main" {
		return errors.New("exported material connections are incomplete")
	}
	var plan capturePlan
	if err := readJSONFile(filepath.Join(canonicalMaterial, "plan.json"), &plan); err != nil {
		return err
	}
	if plan.AgentType != fixture.AgentType || plan.DriverProfile != "consumer" {
		return fmt.Errorf("plan agent/driver profile is %q/%q", plan.AgentType, plan.DriverProfile)
	}
	receiptName := codexReplayReceipt
	if plan.AgentType == "claude" {
		receiptName = claudeReplayReceipt
	}
	receipt, err := os.ReadFile(filepath.Join(canonicalSession, receiptName))
	if err != nil {
		return fmt.Errorf("%s replay adapter receipt: %w", plan.AgentType, err)
	}
	if string(receipt) != "complete\n" {
		return fmt.Errorf("%s replay adapter did not complete", plan.AgentType)
	}
	return nil
}

func requireWithin(root, filePath string) error {
	if filePath == "" {
		return errors.New("execution receipt path is missing")
	}
	relative, err := filepath.Rel(root, filePath)
	if err != nil {
		return err
	}
	if relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
		return fmt.Errorf("execution evidence path %q is outside the owned session", filePath)
	}
	return nil
}

func (h *harness) verifyRecordingSession(session, expectedVersion string) {
	t := h.t
	t.Helper()
	canonicalSession, err := filepath.EvalSymlinks(session)
	require.NoError(t, err)
	session = canonicalSession
	fixture, err := replay.Open(session)
	require.NoError(t, err)
	require.Equal(t, "plan", fixture.Source.Kind)
	require.Equal(t, "consumer", fixture.Source.Provenance)
	require.Equal(t, "consumer", fixture.Source.DriverProfile)
	require.Equal(t, replay.ToolSourceEmbedded, fixture.Tool.Source)
	require.Equal(t, h.sdkVersion, fixture.Tool.Version)
	fixtureHash := hashFile(t, filepath.Join(session, "fixture.json"))
	var index struct {
		SchemaVersion int    `json:"schemaVersion"`
		FixtureID     string `json:"fixtureId"`
		FixtureSHA256 string `json:"fixtureSha256"`
		Executions    []struct {
			ID               string `json:"id"`
			Command          string `json:"command"`
			Status           string `json:"status"`
			DescriptorSHA256 string `json:"descriptorSHA256"`
			MaterialID       string `json:"materialId"`
		} `json:"executions"`
	}
	readJSON(t, filepath.Join(session, "executions", "index.json"), &index)
	require.Equal(t, replayExecutionIndexSchemaVersion, index.SchemaVersion)
	require.Equal(t, fixture.FixtureID, index.FixtureID)
	require.Equal(t, fixtureHash, index.FixtureSHA256)
	require.Len(t, index.Executions, 1)
	execution := index.Executions[0]
	require.Equal(t, "record", execution.Command)
	require.Equal(t, "passed", execution.Status)
	require.NotEmpty(t, execution.MaterialID)
	packageRoot := filepath.Join(session, "packages", execution.MaterialID)
	executionDir := filepath.Join(packageRoot, "executions", execution.ID)
	descriptor := filepath.Join(executionDir, "execution.json")
	require.Equal(t, execution.DescriptorSHA256, hashFile(t, descriptor))
	var desc struct {
		SchemaVersion int      `json:"schemaVersion"`
		ExecutionID   string   `json:"executionId"`
		FixtureID     string   `json:"fixtureId"`
		Command       string   `json:"command"`
		Executor      string   `json:"executor"`
		Target        string   `json:"target"`
		Provenance    string   `json:"provenance"`
		Args          []string `json:"args"`
		NativeArgs    []string `json:"nativeArgs"`
		Source        struct {
			Kind       string `json:"kind"`
			Path       string `json:"path"`
			SHA256     string `json:"sha256"`
			Provenance string `json:"provenance"`
		} `json:"source"`
		Connections []struct {
			ID         string `json:"id"`
			Transport  string `json:"transport"`
			MaterialID string `json:"materialId"`
			Receipt    string `json:"receipt"`
		} `json:"connections"`
		Artifact struct {
			ID          string   `json:"id"`
			Kind        string   `json:"kind"`
			Action      string   `json:"action"`
			Provenance  string   `json:"provenance"`
			Connections []string `json:"connections"`
		} `json:"artifact"`
	}
	readJSON(t, descriptor, &desc)
	require.Equal(t, replayExecutionIndexSchemaVersion, desc.SchemaVersion)
	require.Equal(t, execution.ID, desc.ExecutionID)
	require.Equal(t, fixture.FixtureID, desc.FixtureID)
	require.Equal(t, "record", desc.Command)
	require.Equal(t, "external-sdk", desc.Executor)
	require.Equal(t, "native-agent", desc.Target)
	require.Equal(t, "consumer", desc.Provenance)
	require.Empty(t, desc.NativeArgs)
	require.Len(t, desc.Args, 3)
	require.Equal(t, "--cmd", desc.Args[0])
	require.True(t, filepath.IsAbs(desc.Args[1]), "recording command must be an absolute executable path")
	require.Equal(t, "--", desc.Args[2])
	require.Equal(t, "plan", desc.Source.Kind)
	require.Equal(t, "source/plan.json", filepath.ToSlash(desc.Source.Path))
	sourcePath := filepath.Join(session, filepath.FromSlash(desc.Source.Path))
	require.NoError(t, requireWithin(session, sourcePath))
	require.Equal(t, desc.Source.SHA256, hashFile(t, sourcePath))
	require.Equal(t, fixture.Source.SHA256, desc.Source.SHA256)
	require.Equal(t, execution.MaterialID, desc.Artifact.ID)
	require.Equal(t, "capture", desc.Artifact.Kind)
	require.Equal(t, "record", desc.Artifact.Action)
	require.Equal(t, "consumer", desc.Artifact.Provenance)
	require.Equal(t, []string{"main"}, desc.Artifact.Connections)
	require.Len(t, desc.Connections, 1)
	connection := desc.Connections[0]
	require.Equal(t, "main", connection.ID)
	require.Equal(t, "in-process", connection.Transport)
	require.Equal(t, execution.MaterialID, connection.MaterialID)

	var result struct {
		SchemaVersion        int               `json:"schemaVersion"`
		Status               string            `json:"status"`
		PublicationCommitted bool              `json:"publicationCommitted"`
		ExecutionID          string            `json:"executionId"`
		ExecutionSHA256      string            `json:"executionSHA256"`
		MaterialID           string            `json:"materialId"`
		Material             string            `json:"material"`
		PlanSHA256           string            `json:"planSHA256"`
		ManifestSHA256       string            `json:"manifestSHA256"`
		MaterialSHA256       string            `json:"materialSHA256"`
		Files                map[string]string `json:"files"`
	}
	readJSON(t, filepath.Join(executionDir, "result.json"), &result)
	require.Equal(t, 1, result.SchemaVersion)
	require.Equal(t, "passed", result.Status)
	require.True(t, result.PublicationCommitted)
	require.Equal(t, execution.ID, result.ExecutionID)
	require.Equal(t, execution.DescriptorSHA256, result.ExecutionSHA256)
	require.Equal(t, execution.MaterialID, result.MaterialID)
	require.NotEmpty(t, result.Files)
	for name, digest := range result.Files {
		filePath := filepath.Join(packageRoot, filepath.FromSlash(name))
		require.NoError(t, requireWithin(packageRoot, filePath))
		require.Equal(t, digest, hashFile(t, filePath))
	}
	descriptorName := filepath.ToSlash(filepath.Join("executions", execution.ID, "execution.json"))
	require.Equal(t, execution.DescriptorSHA256, result.Files[descriptorName])

	var executionResult struct {
		SchemaVersion        int    `json:"schemaVersion"`
		Status               string `json:"status"`
		Transport            string `json:"transport"`
		ConnectionID         string `json:"connectionId"`
		ConnectionStatus     string `json:"connectionStatus"`
		ExecutionStatus      string `json:"executionStatus"`
		ExecutionComplete    bool   `json:"executionComplete"`
		PublicationCommitted bool   `json:"publicationCommitted"`
		ExecutionID          string `json:"executionId"`
		ExecutionSHA256      string `json:"executionSHA256"`
		MaterialID           string `json:"materialId"`
		Receipt              string `json:"receipt"`
		Material             struct {
			ID              string `json:"id"`
			PlanSHA256      string `json:"planSHA256"`
			ManifestSHA256  string `json:"manifestSHA256"`
			RecordingSHA256 string `json:"recordingSHA256"`
			Provenance      string `json:"provenance"`
		} `json:"material"`
	}
	receiptPath := filepath.Join(executionDir, "receipts", "main.result.json")
	readJSON(t, receiptPath, &executionResult)
	require.Equal(t, 3, executionResult.SchemaVersion)
	require.Equal(t, "passed", executionResult.Status)
	require.Equal(t, "in-process", executionResult.Transport)
	require.Equal(t, "main", executionResult.ConnectionID)
	require.Equal(t, "passed", executionResult.ConnectionStatus)
	require.Equal(t, "passed", executionResult.ExecutionStatus)
	require.True(t, executionResult.ExecutionComplete)
	require.True(t, executionResult.PublicationCommitted)
	require.Equal(t, execution.ID, executionResult.ExecutionID)
	require.Equal(t, execution.DescriptorSHA256, executionResult.ExecutionSHA256)
	require.Equal(t, execution.MaterialID, executionResult.MaterialID)
	require.Equal(t, execution.MaterialID, executionResult.Material.ID)
	require.Equal(t, "consumer", executionResult.Material.Provenance)
	require.Equal(t, result.PlanSHA256, executionResult.Material.PlanSHA256)
	require.Equal(t, result.ManifestSHA256, executionResult.Material.ManifestSHA256)
	receiptPath = filepath.Join(packageRoot, filepath.FromSlash(executionResult.Receipt))
	require.NoError(t, requireWithin(packageRoot, receiptPath))
	require.Equal(t, result.Files[executionResult.Receipt], hashFile(t, receiptPath))

	var transport struct {
		CaptureStatus   string `json:"captureStatus"`
		NativeLaunched  bool   `json:"nativeLaunched"`
		NativeExitCode  int    `json:"nativeExitCode"`
		ClientEOF       bool   `json:"clientEOF"`
		Reaped          bool   `json:"reaped"`
		CleanupComplete bool   `json:"cleanupComplete"`
	}
	readJSON(t, receiptPath, &transport)
	require.Equal(t, "complete", transport.CaptureStatus)
	require.True(t, transport.NativeLaunched)
	require.Zero(t, transport.NativeExitCode)
	require.True(t, transport.ClientEOF)
	require.True(t, transport.Reaped)
	require.True(t, transport.CleanupComplete)

	packageMaterial := filepath.Join(session, "packages", execution.MaterialID, "material")
	var materialDocument struct {
		FormatVersion    int      `json:"formatVersion"`
		ID               string   `json:"id"`
		Kind             string   `json:"kind"`
		Action           string   `json:"action"`
		Provenance       string   `json:"provenance"`
		PlanSHA256       string   `json:"planSHA256"`
		ManifestSHA256   string   `json:"manifestSHA256"`
		RecordingSHA256  string   `json:"recordingSHA256"`
		SourcePlanSHA256 string   `json:"sourcePlanSHA256"`
		Connections      []string `json:"connections"`
	}
	readJSON(t, filepath.Join(packageMaterial, "material.json"), &materialDocument)
	require.Equal(t, 3, materialDocument.FormatVersion)
	require.Equal(t, result.MaterialSHA256, hashFile(t, filepath.Join(packageMaterial, "material.json")))
	require.Equal(t, execution.MaterialID, materialDocument.ID)
	require.Equal(t, "capture", materialDocument.Kind)
	require.Equal(t, "record", materialDocument.Action)
	require.Equal(t, "consumer", materialDocument.Provenance)
	require.Equal(t, result.PlanSHA256, materialDocument.PlanSHA256)
	require.Equal(t, result.ManifestSHA256, materialDocument.ManifestSHA256)
	require.Equal(t, []string{"main"}, materialDocument.Connections)
	require.Equal(t, desc.Source.SHA256, materialDocument.SourcePlanSHA256)
	require.Equal(t, desc.Source.SHA256, hashFile(t, filepath.Join(packageMaterial, "source-plan.json")))

	materialFiles, err := hashTree(packageMaterial, "material.json")
	require.NoError(t, err)
	type nativeIdentity struct {
		Version string   `json:"version"`
		Args    []string `json:"args"`
	}
	var manifest struct {
		SchemaVersion         int               `json:"schemaVersion"`
		MaterialFormatVersion int               `json:"materialFormatVersion"`
		Status                string            `json:"status"`
		CaptureStatus         string            `json:"captureStatus"`
		CredentialScan        string            `json:"credentialScan"`
		Provenance            string            `json:"provenance"`
		ProxyVersion          string            `json:"proxyVersion"`
		PlanSHA256            string            `json:"planSHA256"`
		RunSHA256             string            `json:"runSHA256"`
		Files                 map[string]string `json:"files"`
		Native                nativeIdentity    `json:"native"`
	}
	readJSON(t, filepath.Join(packageMaterial, "manifest.json"), &manifest)
	require.Equal(t, 1, manifest.SchemaVersion)
	require.Equal(t, 3, manifest.MaterialFormatVersion)
	require.Equal(t, "captured", manifest.Status)
	require.Equal(t, "complete", manifest.CaptureStatus)
	require.Equal(t, "pass", manifest.CredentialScan)
	require.Equal(t, "consumer", manifest.Provenance)
	require.Equal(t, h.sdkVersion, manifest.ProxyVersion)
	require.Equal(t, result.PlanSHA256, manifest.PlanSHA256)
	require.Equal(t, manifest.RunSHA256, materialFiles["raw/transport.json"])
	require.Equal(t, expectedVersion, manifest.Native.Version)
	require.Empty(t, manifest.Native.Args)
	var rawManifest struct {
		Native nativeIdentity `json:"native"`
	}
	readJSON(t, filepath.Join(packageMaterial, "raw", "manifest.json"), &rawManifest)
	require.Equal(t, expectedVersion, rawManifest.Native.Version)
	require.Empty(t, rawManifest.Native.Args)
	declaredFiles := maps.Clone(materialFiles)
	delete(declaredFiles, "manifest.json")
	require.Equal(t, declaredFiles, manifest.Files)
	require.Equal(t, materialDocument.PlanSHA256, materialFiles["plan.json"])
	require.Equal(t, materialDocument.ManifestSHA256, materialFiles["manifest.json"])

	var report struct {
		Status          string `json:"status"`
		CaptureStatus   string `json:"captureStatus"`
		NativeLaunched  bool   `json:"nativeLaunched"`
		ClientEOF       bool   `json:"clientEOF"`
		CleanupComplete bool   `json:"cleanupComplete"`
		Consumer        bool   `json:"consumer"`
		Provenance      string `json:"provenance"`
	}
	readJSON(t, filepath.Join(packageMaterial, "report.json"), &report)
	require.Equal(t, "captured", report.Status)
	require.Equal(t, "complete", report.CaptureStatus)
	require.True(t, report.NativeLaunched)
	require.True(t, report.ClientEOF)
	require.True(t, report.CleanupComplete)
	require.True(t, report.Consumer)
	require.Equal(t, "consumer", report.Provenance)
	rawHash := hashFile(t, filepath.Join(packageMaterial, "raw", "raw.jsonl"))
	require.Equal(t, materialDocument.RecordingSHA256, rawHash)
	require.Equal(t, rawHash, materialFiles["raw/raw.jsonl"])
}

func readJSONFile(path string, out any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

func loadCase(t *testing.T, root, provider, name, expectedProject, expectedPrompt string) (string, caseIndex) {
	t.Helper()
	spec, err := selectedRecordingCase(provider, name)
	require.NoError(t, err)
	require.Equal(t, expectedPrompt, spec.flow.prompt)
	if spec.suite == "" {
		require.Equal(t, expectedProject, spec.flow.project)
	}
	material, index, err := auditRecordingCase(root, spec)
	require.NoError(t, err)
	return material, index
}

func RunCodexBasicReplay(t *testing.T) {
	h := newHarness(t)
	material, index := loadCase(t, h.root, "codex", "basic", project, prompt)
	h.replay(material, index.Facts, flowCase{
		name: "basic", provider: "codex", prompt: index.Prompt, project: index.Project,
		legacyPermissions: true,
		sessionConfig:     &runtime.InitialSessionConfig{PermissionPreset: agent.PermissionPresetAutoReview},
	})
}

func RunCodexPermissionReplay(t *testing.T) {
	h := newHarness(t)
	material, index := loadCase(t, h.root, "codex", "permission", permissionProject, permissionPrompt)
	permission := index.Facts.Permission
	require.NotNil(t, permission)
	require.NotEmpty(t, permission.Interaction)
	require.Equal(t, events.InteractionPermission, permission.Request.Kind)
	require.Equal(t, "Approve command execution", permission.Request.Title)
	require.NotEmpty(t, permission.Request.ToolCallID)
	require.NotEmpty(t, permission.Request.Options)
	require.True(t, permission.Closed)
	require.Equal(t, events.RequiresAction, permission.StateBeforeAnswer)
	option, ok := offeredOption(permission.Request.Options, permission.Answer.OptionID)
	require.True(t, ok, "answer must use an offered option")
	require.True(t, isAllowOnce(option))
	require.True(t, permission.Answer.Sent)
	require.Nil(t, permission.Answer.NativeAccepted)
	require.Equal(t, events.Running, permission.StateAfterAnswer)
	require.True(t, permission.Completed)
	stream := index.Facts.StreamKinds
	request := slices.Index(stream, "session.interaction_requested")
	require.GreaterOrEqual(t, request, 3)
	require.GreaterOrEqual(t, len(stream), request+5)
	require.Equal(t, []string{
		"session.state_update", "agent.tool_call", "session.state_update",
		"session.interaction_requested", "session.interaction_closed",
		"session.state_update", "session.state_update", "agent.tool_result",
	}, stream[request-3:request+5])
	index.Facts.StreamKinds = slices.Concat(stream[:request-1], stream[request:request+2], stream[request+3:])
	kinds := eventKinds(index.Facts.Events)
	require.Equal(t, "user.message", kinds[0])
	require.Contains(t, kinds, "agent.tool_call")
	require.Contains(t, kinds, "agent.tool_result")
	require.Equal(t, "agent.message", kinds[len(kinds)-1])
	test := flowCase{
		name: "permission", provider: "codex", prompt: index.Prompt, project: index.Project,
		legacyPermissions: true,
		sessionConfig:     &runtime.InitialSessionConfig{PermissionPreset: agent.PermissionPresetAutoReview},
		expectPermission:  true, expectedPermission: "Approve command execution",
		expectedCommand: "printf mass-approved > permission-proof.txt",
		permissionOptions: []events.PermissionOption{
			{OptionID: "allow-once", Name: "Allow once", Kind: events.PermissionAllow, Scope: events.PermissionScopeOnce},
			{OptionID: "native-decision-1", Name: `Allow command prefix ["/bin/zsh" "-lc" "printf mass-approved > permission-proof.txt"]`, Kind: events.PermissionAllow, Scope: events.PermissionScopeAlways},
			{OptionID: "cancel", Name: "Cancel", Kind: events.PermissionCancel},
		},
	}
	session := h.replay(material, index.Facts, test)
	require.NoError(t, verifyExecution(session, material))
	receipt := executionReceiptPath(t, session)
	var value map[string]any
	readJSON(t, receipt, &value)
	delete(value, "fullConsumption")
	writeJSON(t, receipt, value)
	require.ErrorContains(t, verifyExecution(session, material), "fullConsumption")
	// Fresh capture callers provide the current public facts and no historical override.
	captured := index.Facts
	currentPermission := *captured.Permission
	currentPermission.Request.Options = test.permissionOptions
	captured.Permission = &currentPermission
	test.permissionOptions = nil
	h.replay(material, captured, test)
}

func offeredOption(options []events.PermissionOption, id string) (events.PermissionOption, bool) {
	for _, option := range options {
		if option.OptionID == id {
			return option, true
		}
	}
	return events.PermissionOption{}, false
}

func eventKinds(facts []factEvent) []string {
	kinds := make([]string, 0, len(facts))
	for _, fact := range facts {
		kinds = append(kinds, fact.Kind)
	}
	return kinds
}

func executionReceiptPath(t *testing.T, session string) string {
	t.Helper()
	var index struct {
		Executions []struct {
			ID string `json:"id"`
		} `json:"executions"`
	}
	readJSON(t, filepath.Join(session, "executions", "index.json"), &index)
	require.Len(t, index.Executions, 1)
	fixture, err := replay.Open(session)
	require.NoError(t, err)
	report, err := fixture.ExecutionReport(index.Executions[0].ID)
	require.NoError(t, err)
	require.Len(t, report.Connections, 1)
	return report.Connections[0].ReceiptPath
}

func RunRejectsInvalidMaterial(t *testing.T) {
	h := newHarness(t)
	for _, provider := range []string{"codex", "claude"} {
		for _, name := range []string{"basic", "permission"} {
			for _, scenario := range []string{"missing", "hash-mismatch"} {
				t.Run(provider+"/"+name+"/"+scenario, func(t *testing.T) {
					spec, err := selectedRecordingCase(provider, name)
					require.NoError(t, err)
					source := filepath.Join(h.root, spec.casePath(), "material")
					root := t.TempDir()
					material := filepath.Join(root, "material")
					require.NoError(t, os.CopyFS(material, os.DirFS(source)))
					raw := filepath.Join(material, "raw", "raw.jsonl")
					if scenario == "missing" {
						require.NoError(t, os.Remove(raw))
					} else {
						require.NoError(t, os.WriteFile(raw, []byte("{}\n"), 0o600))
					}
					session := filepath.Join(root, "session")
					_, err = replay.Prepare(replay.PrepareOptions{
						FixtureDir: session, Recording: material,
					})
					require.Error(t, err)
					if scenario == "hash-mismatch" {
						require.ErrorContains(t, err, "hash mismatch")
					}
					_, err = os.Stat(filepath.Join(session, "fixture.json"))
					require.True(t, os.IsNotExist(err), "invalid material must not produce a prepared fixture")
				})
			}
		}
	}
}

func requireNoPersonalPaths(t *testing.T, root string) {
	t.Helper()
	require.NoError(t, auditSensitiveTree(root))
}

func recordingDirectory() (string, error) {
	return os.MkdirTemp("/var/tmp", "mass-record-codex-")
}

func permissionRecordingDirectory() (string, error) {
	return os.MkdirTemp("/var/tmp", "mass-record-codex-permission-")
}

func codexRecordingConfig(t *testing.T) ([]string, string) {
	t.Helper()
	var overrides []string
	if value := os.Getenv("MASS_RECORD_CODEX_CONFIG_JSON"); value != "" {
		require.NoError(t, json.Unmarshal([]byte(value), &overrides))
	}
	var arguments strings.Builder
	for _, override := range overrides {
		require.True(t, strings.HasPrefix(override, "model_provider=") || strings.HasPrefix(override, "model_providers."), "recording overrides only select the native provider; model belongs to SessionSpec.Config")
		arguments.WriteString(" -c " + quote(override))
	}
	return overrides, arguments.String()
}

func RunRecordCodexBasic(t *testing.T) {
	if os.Getenv("MASS_RECORD") != "1" {
		t.Skip("set MASS_RECORD=1 to record a real Codex interaction")
	}
	h := newHarness(t)
	scratch, err := recordingDirectory()
	require.NoError(t, err)
	h.reserveDiagnostic("codex", scratch)
	h.phase = "preflight"
	recordProject := filepath.Join(scratch, "project")
	session := filepath.Join(scratch, "session")
	export := filepath.Join(h.root, "tests", "testdata", "simulation", "recordings", "codex", "basic")
	if output := os.Getenv("MASS_RECORD_OUTPUT"); output != "" {
		require.True(t, filepath.IsAbs(output))
		export = output
	}
	_, err = os.Stat(export)
	require.True(t, os.IsNotExist(err), "existing export must not be overwritten")
	_, err = os.Stat(session)
	require.True(t, os.IsNotExist(err), "retain prior session for audit; move it explicitly before retry")
	identity := h.preflight("codex")
	codex, version := identity.Executable, identity.Version
	require.NoError(t, os.MkdirAll(recordProject, 0o700))
	selectedModel := identity.Model
	plan := filepath.Join(scratch, "plan.json")
	writeJSON(t, plan, map[string]any{"version": 1, "agentType": "codex", "caseId": "mass-codex-basic", "driverProfile": "consumer", "project": recordProject, "cliVersion": version, "model": selectedModel})
	prepared := h.prepare(replay.PrepareOptions{FixtureDir: session, Plan: plan}, "record", recordProject)
	cli := filepath.Join(scratch, "codex")
	require.NoError(t, os.Symlink(codex, cli))
	native := filepath.Join(scratch, "native-codex")
	overrides, configArgs := codexRecordingConfig(t)
	require.NoError(t, os.WriteFile(native, []byte("#!/bin/sh\ncd "+quote(recordProject)+" || exit 1\nexec "+quote(cli)+configArgs+" -c 'project_root_markers=[]' -c 'project_doc_max_bytes=0' \"$@\"\n"), 0o700))
	wrapper := h.recordLauncher(filepath.Join(scratch, "record-codex"), session, native)
	h.phase = "mass-record-real-session"
	observed := h.flow(prepared, wrapper, flowCase{name: "basic", prompt: prompt, project: recordProject, sessionConfig: &runtime.InitialSessionConfig{Model: selectedModel}, evidence: scratch, budget: 2 * time.Minute})
	writeJSON(t, filepath.Join(scratch, "facts.json"), observed)
	if h.diagnostic != nil {
		h.diagnostic.report.Boundaries["mass_relay_subscription"] = "completed"
		h.diagnostic.report.Boundaries["history_commit"] = "completed"
	}
	stage := filepath.Join(scratch, "export")
	material := filepath.Join(stage, "material")
	require.NoError(t, os.MkdirAll(stage, 0o700))
	h.export(session, material)
	h.verifyRecordingSession(session, version)
	require.NoError(t, auditCodexCapture(material, selectedModel, observed.SessionID))
	h.replay(material, observed, flowCase{name: "basic", prompt: prompt, project: recordProject})
	h.replay(material, observed, flowCase{name: "basic", prompt: prompt, project: recordProject})
	if h.diagnostic != nil {
		h.diagnostic.report.Boundaries["testify_export_strict_replay"] = "completed"
	}
	index := caseIndex{Provider: "codex", Case: "basic", Provenance: "consumer", RecordedAt: time.Now().UTC().Format(time.RFC3339), SourceSession: filepath.Join(filepath.Base(scratch), "session"), ExportPath: "tests/testdata/simulation/recordings/codex/basic/material", Hashes: map[string]string{}, Versions: map[string]string{"sdk": h.sdkVersion, "testify": h.sdkVersion, "codex": version, "mass": h.command("git", "rev-parse", "HEAD"), "massWorktree": h.command("git", "status", "--porcelain")}, ToolHashes: map[string]string{"massd": hashFile(t, h.daemon), "testify": hashFile(t, h.peer), "codex": hashFile(t, codex)}, CodexPath: filepath.Base(codex), Prompt: prompt, Project: recordProject, Facts: observed}
	exportRelative, err := filepath.Rel(h.root, filepath.Join(export, "material"))
	require.NoError(t, err)
	index.ExportPath = filepath.ToSlash(exportRelative)
	index.NativeConfig = overrides
	for _, name := range []string{"plan.json", "material.json", "manifest.json", "raw/raw.jsonl", "raw/manifest.json", "raw/stderr.raw", "raw/transport.json"} {
		index.Hashes[name] = hashFile(t, filepath.Join(material, name))
	}
	writeJSON(t, filepath.Join(stage, "index.json"), index)
	requireNoPersonalPaths(t, stage)
	require.NoError(t, os.MkdirAll(filepath.Dir(export), 0o755))
	require.NoError(t, os.Rename(stage, export))
	if h.diagnostic != nil {
		h.diagnostic.report.Status = "ready"
	}
	t.Logf("real recording and two strict replays passed; export=%s source=%s hashes=%v", filepath.Base(export), index.SourceSession, index.Hashes)
}

func RunRecordCodexPermission(t *testing.T) {
	if os.Getenv("MASS_RECORD") != "1" {
		t.Skip("set MASS_RECORD=1 to record a real Codex permission interaction")
	}
	h := newHarness(t)
	scratch, err := permissionRecordingDirectory()
	require.NoError(t, err)
	h.reserveDiagnostic("codex", scratch)
	h.phase = "preflight"
	recordProject := filepath.Join(scratch, "project")
	session := filepath.Join(scratch, "session")
	export := filepath.Join(h.root, "tests", "testdata", "simulation", "recordings", "codex", "permission")
	if output := os.Getenv("MASS_RECORD_OUTPUT"); output != "" {
		require.True(t, filepath.IsAbs(output))
		export = output
	}
	_, err = os.Stat(export)
	require.True(t, os.IsNotExist(err), "existing export must not be overwritten")
	_, err = os.Stat(session)
	require.True(t, os.IsNotExist(err), "retain prior session for audit; move it explicitly before retry")
	identity := h.preflight("codex")
	codex, version := identity.Executable, identity.Version
	require.NoError(t, os.MkdirAll(recordProject, 0o700))
	// A write outside the project requires approval in the workspace-write sandbox.
	proof := filepath.Join(scratch, "permission-proof.txt")
	command := "printf mass-approved > " + quote(proof)
	recordPrompt := fmt.Sprintf("Request approval using the shell tool to execute this exact command: %#q. The test file is outside the project. Do not use other tools. After executing the approved command once, report its exit status.", command)
	selectedModel := identity.Model
	plan := filepath.Join(scratch, "plan.json")
	writeJSON(t, plan, map[string]any{"version": 1, "agentType": "codex", "caseId": "mass-codex-permission", "driverProfile": "consumer", "project": recordProject, "cliVersion": version, "model": selectedModel})
	prepared := h.prepare(replay.PrepareOptions{FixtureDir: session, Plan: plan}, "record", recordProject)
	cli := filepath.Join(scratch, "codex")
	require.NoError(t, os.Symlink(codex, cli))
	native := filepath.Join(scratch, "native-codex")
	overrides, configArgs := codexRecordingConfig(t)
	config := "exec " + quote(cli) + configArgs + " -c 'project_root_markers=[]' -c 'project_doc_max_bytes=0' \"$@\"\n"
	require.NoError(t, os.WriteFile(native, []byte("#!/bin/sh\ncd "+quote(recordProject)+" || exit 1\n"+config), 0o700))
	wrapper := h.recordLauncher(filepath.Join(scratch, "record-codex"), session, native)
	h.phase = "mass-record-real-session"
	c := flowCase{
		name: "permission", prompt: recordPrompt, project: recordProject,
		expectPermission: true, expectedPermission: "Approve command execution",
		expectedCommand: command,
		sessionConfig:   &runtime.InitialSessionConfig{Model: selectedModel, PermissionPreset: agent.PermissionPresetManualReview},
	}
	recordCase := c
	recordCase.evidence = scratch
	recordCase.budget = 2 * time.Minute
	observed := h.flow(prepared, wrapper, recordCase)
	writeJSON(t, filepath.Join(scratch, "facts.json"), observed)
	proofData, err := os.ReadFile(proof)
	require.NoError(t, err)
	require.Equal(t, "mass-approved", strings.TrimSpace(string(proofData)), "allowed command must execute")
	stage := filepath.Join(scratch, "export")
	material := filepath.Join(stage, "material")
	require.NoError(t, os.MkdirAll(stage, 0o700))
	h.export(session, material)
	h.verifyRecordingSession(session, version)
	require.NoError(t, auditCodexCapture(material, selectedModel, observed.SessionID))
	h.replay(material, observed, c)
	h.replay(material, observed, c)
	if h.diagnostic != nil {
		h.diagnostic.report.Boundaries["testify_export_strict_replay"] = "completed"
	}
	index := caseIndex{Provider: "codex", Case: "permission", Provenance: "consumer", RecordedAt: time.Now().UTC().Format(time.RFC3339), SourceSession: filepath.Join(filepath.Base(scratch), "session"), ExportPath: "tests/testdata/simulation/recordings/codex/permission/material", Hashes: map[string]string{}, Versions: map[string]string{"sdk": h.sdkVersion, "testify": h.sdkVersion, "codex": version, "mass": h.command("git", "rev-parse", "HEAD"), "massWorktree": h.command("git", "status", "--porcelain")}, ToolHashes: map[string]string{"massd": hashFile(t, h.daemon), "testify": hashFile(t, h.peer), "codex": hashFile(t, codex)}, CodexPath: filepath.Base(codex), Prompt: recordPrompt, Project: recordProject, Facts: observed}
	exportRelative, err := filepath.Rel(h.root, filepath.Join(export, "material"))
	require.NoError(t, err)
	index.ExportPath = filepath.ToSlash(exportRelative)
	index.NativeConfig = overrides
	for _, name := range []string{"plan.json", "material.json", "manifest.json", "raw/raw.jsonl", "raw/manifest.json", "raw/stderr.raw", "raw/transport.json"} {
		index.Hashes[name] = hashFile(t, filepath.Join(material, name))
	}
	writeJSON(t, filepath.Join(stage, "index.json"), index)
	requireNoPersonalPaths(t, stage)
	require.NoError(t, os.MkdirAll(filepath.Dir(export), 0o755))
	require.NoError(t, os.Rename(stage, export))
	if h.diagnostic != nil {
		h.diagnostic.report.Status = "ready"
	}
	t.Logf("real permission recording and two strict replays passed; export=%s source=%s hashes=%v permission=%+v", filepath.Base(export), index.SourceSession, index.Hashes, *observed.Permission)
}

func wireSessionRef(ref resource.SessionRef) rpcwire.SessionRefV7 {
	return rpcwire.SessionRefV7{Namespace: ref.Namespace, Name: ref.Name, SessionID: ref.NativeID}
}

func nativeAcceptance(evidence rpcwire.EvidenceValue) *bool {
	switch evidence {
	case rpcwire.EvidenceYes:
		return new(true)
	case rpcwire.EvidenceNo:
		return new(false)
	default:
		return nil
	}
}
