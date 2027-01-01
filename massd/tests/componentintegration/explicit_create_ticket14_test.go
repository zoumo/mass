package componentintegration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/claude"
	"github.com/zoumo/mass/massd/pkg/runtime/codex"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

func TestTicket14ExplicitClaudeCreateHTTP(t *testing.T) {
	svc, _ := setup(t, nil)
	path, work := fixture.NativeScenario(t, "claude", "explicit-create")
	_, err := svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "explicit"}, Spec: resource.RuntimeSpec{Type: "claude", Config: runtime.Config{"launch": map[string]any{"executable": claudeMock, "scenario": path, "contextSampling": runtime.ContextSamplingDisabled}}}})
	require.NoError(t, err)
	_, err = svc.StartRuntime(fixture.Context(t), "explicit")
	require.NoError(t, err)
	h, err := transport.New(svc, withTestWriteTimeout(transport.Options{}))
	require.NoError(t, err)
	defer h.Shutdown()
	server := httptest.NewServer(h)
	defer server.Close()
	c := fixture.NewRPCClient(t, server.URL, "")
	input := runtime.Input{Content: []events.ContentBlock{events.Text("hello")}}
	got, err := c.CreateSessionV7(fixture.Context(t), resource.Session{
		Metadata: resource.Metadata{Namespace: "default", Name: "first"},
		Spec:     resource.SessionSpec{RuntimeRef: "explicit", SessionSpec: runtime.SessionSpec{Cwd: work}},
	})
	require.NoError(t, err)
	receipt, err := c.SendPromptFromSessionV7(fixture.Context(t), got, input.WithID())
	require.NoError(t, err)
	require.NotEmpty(t, receipt.Submission)
	require.Equal(t, rpcwire.EvidenceYes, receipt.Evidence.Sent)
	ref := resource.SessionRef{NativeID: got.Status.Agent.SessionID}
	require.Eventually(t, func() bool {
		page, e := svc.ListHistoryEvents(ref, store.HistoryQuery{})
		if e != nil {
			return false
		}
		for _, event := range page.Events {
			if event.Type() == "agent.message" {
				return true
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond)
	persisted, err := svc.GetSession(ref)
	require.NoError(t, err)
	raw, err := json.Marshal(persisted)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "initialInput")
	require.NotContains(t, string(raw), "hello")
}

func readCLIPromptReceipt(t *testing.T, stderr string) rpcwire.PromptReceipt {
	t.Helper()
	line, raw, ok := strings.Cut(strings.TrimSpace(stderr), "\n")
	require.True(t, ok, stderr)
	var receipt rpcwire.PromptReceipt
	require.NoError(t, json.Unmarshal([]byte(raw), &receipt))
	require.NoError(t, uuid.Validate(receipt.PromptID))
	require.Equal(t, "promptId: "+receipt.PromptID, line)
	return receipt
}

func TestTicket14ExplicitCreateCLI(t *testing.T) {
	svc, _ := setup(t, nil)
	path, work := fixture.NativeScenario(t, "claude", "explicit-create")
	_, err := svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "claude", Config: runtime.Config{"launch": map[string]any{"executable": claudeMock, "scenario": path, "contextSampling": runtime.ContextSamplingDisabled}}}})
	require.NoError(t, err)
	_, err = svc.StartRuntime(fixture.Context(t), "agent")
	require.NoError(t, err)
	h, err := transport.New(svc, withTestWriteTimeout(transport.Options{}))
	require.NoError(t, err)
	defer h.Shutdown()
	server := httptest.NewServer(h)
	defer server.Close()
	cmd := exec.CommandContext(fixture.Context(t), ctl, "--url", fixture.RPCEndpoint(server.URL), "-o", "json", "session", "create", "first", "-n", "default", "--runtime", "agent", "--cwd", work, "--text", "hello")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	raw, err := cmd.Output()
	require.NoError(t, err, "%s", stderr.String())
	var result rpcwire.SessionV7
	require.NoError(t, json.Unmarshal(raw, &result))
	require.Equal(t, "first", result.Metadata.Name)
	require.NotEmpty(t, result.Status.Agent.SessionID)
	receipt := readCLIPromptReceipt(t, stderr.String())
	require.Equal(t, rpcwire.EvidenceYes, receipt.Evidence.Sent)
	require.Equal(t, rpcwire.EvidenceUnknown, receipt.Evidence.Accepted)
}

// Strict peers consume precisely the supplied block array; rejected creates must
// not advance their native protocol or reserve the target name.
func TestTicket14StructuredCreateAndValidation(t *testing.T) {
	for _, kind := range []string{"claude", "codex"} {
		t.Run(kind, func(t *testing.T) {
			svc, _ := setup(t, nil)
			mode := "explicit-create"
			bin := mock
			if kind == "claude" {
				mode = "explicit-structured"
				bin = claudeMock
			}
			path, work := fixture.NativeScenario(t, kind, mode)
			if kind == "codex" {
				path = fixture.ExpectCodexUserAttempts(t, path, fixture.CodexNoCatchUp, nil)
			}
			_, err := svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: kind, Config: runtime.Config{"launch": map[string]any{"executable": bin, "scenario": path, "contextSampling": runtime.ContextSamplingDisabled}}}})
			require.NoError(t, err)
			_, err = svc.StartRuntime(fixture.Context(t), "agent")
			require.NoError(t, err)
			h, err := transport.New(svc, withTestWriteTimeout(transport.Options{}))
			require.NoError(t, err)
			defer h.Shutdown()
			server := httptest.NewServer(h)
			defer server.Close()
			input := resource.SessionCreateInput{Metadata: resource.Metadata{Namespace: "default", Name: "first"}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: work}}}
			for _, invalid := range []runtime.Input{
				{},
				{Content: []events.ContentBlock{{Image: &events.ContentBlockImage{Data: "aA==", MIMEType: "image/png"}}}},
				{Content: []events.ContentBlock{{Text: &events.ContentBlockText{Text: "hello", Annotations: &events.Annotations{Audience: []string{"user"}}}}}},
			} {
				input.InitialInput = &invalid
				_, err = svc.CreateSessionWithInput(fixture.Context(t), input)
				require.Error(t, err)
				page, e := svc.ListSessions(resource.SessionQuery{})
				require.NoError(t, e)
				require.Empty(t, page.Items)
			}
			initial := []events.ContentBlock{events.Text("hello")}
			if kind == "codex" {
				initial = append(initial, events.Text("second block"))
			}
			input.InitialInput = &runtime.Input{Content: initial}
			inputPath := filepath.Join(t.TempDir(), "input.json")
			raw, err := json.Marshal(input.InitialInput)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(inputPath, raw, 0o600))
			cmd := exec.CommandContext(fixture.Context(t), ctl, "--url", fixture.RPCEndpoint(server.URL), "-o", "json", "session", "create", "first", "-n", "default", "--runtime", "agent", "--cwd", work, "--input-file", inputPath)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			raw, err = cmd.Output()
			require.NoError(t, err, "%s", stderr.String())
			var got rpcwire.SessionV7
			require.NoError(t, json.Unmarshal(raw, &got))
			receipt := readCLIPromptReceipt(t, stderr.String())
			require.Equal(t, rpcwire.EvidenceYes, receipt.Evidence.Sent)
			if kind == "codex" {
				require.Equal(t, "turn-1", receipt.Submission)
				require.Equal(t, rpcwire.EvidenceYes, receipt.Evidence.Accepted)
			} else {
				require.Equal(t, rpcwire.EvidenceUnknown, receipt.Evidence.Accepted)
			}
			ref := resource.SessionRef{NativeID: got.Status.Agent.SessionID}
			require.Eventually(t, func() bool {
				r, e := svc.GetSession(ref)
				if e != nil || r.Status.State != events.Idle {
					return false
				}
				page, e := svc.ListHistoryEvents(ref, store.HistoryQuery{})
				if e != nil {
					return false
				}
				for _, event := range page.Events {
					if event.Type() == "agent.message" {
						return true
					}
				}
				return false
			}, 5*time.Second, 10*time.Millisecond)
			history, err := svc.ListHistoryEvents(ref, store.HistoryQuery{})
			require.NoError(t, err)
			count := 0
			for _, e := range history.Events {
				if e.Type() == "agent.message" {
					count++
					b, err := json.Marshal(e)
					require.NoError(t, err)
					if kind == "claude" {
						require.Equal(t, fixture.ScopedItemID(got.Status.Agent.SessionID, "first-answer:0"), e.ItemID)
						require.Contains(t, string(b), "explicit first answer")
					}
				}
			}
			require.Equal(t, 1, count, "complete native answer is persisted once")
			persisted, err := svc.GetSession(ref)
			require.NoError(t, err)
			raw, err = json.Marshal(persisted)
			require.NoError(t, err)
			require.NotContains(t, string(raw), "initialInput")
			require.NotContains(t, string(raw), "second block")
			var annotated runtime.Input
			require.NoError(t, json.Unmarshal([]byte(`{"content":[{"type":"text","text":"must not be stripped","annotations":{"audience":["user"]}}]}`), &annotated))
			_, err = svc.SendPrompt(fixture.Context(t), ref, annotated)
			var unsupported *runtime.OperationError
			require.ErrorAs(t, err, &unsupported)
			require.Equal(t, "unsupported", unsupported.Code, "normal and initial input must share lossless validation")

			_, err = svc.CloseSession(fixture.Context(t), ref)
			require.NoError(t, err)
		})
	}
}

func TestTicket14ClaimedSessionExposesPreInitPermission(t *testing.T) {
	requests := make(chan events.InteractionRequested, 1)
	svc, _ := setup(t, func(request events.InteractionRequested) (map[string]any, bool) {
		requests <- request
		return nil, false
	})
	path, work := fixture.NativeScenario(t, "claude", "explicit-permission")
	_, err := svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "claude", Config: runtime.Config{"launch": map[string]any{"executable": claudeMock, "scenario": path, "contextSampling": runtime.ContextSamplingDisabled}}}})
	require.NoError(t, err)
	_, err = svc.StartRuntime(fixture.Context(t), "agent")
	require.NoError(t, err)
	result, err := svc.CreateSessionWithInput(fixture.Context(t), resource.SessionCreateInput{
		Metadata:     resource.Metadata{Namespace: "default", Name: "first"},
		Spec:         resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: work}},
		InitialInput: &runtime.Input{Content: []events.ContentBlock{events.Text("hello")}},
	})
	require.NoError(t, err)
	require.NotEmpty(t, result.Status.SessionID)
	require.NotNil(t, result.InitialInputReceipt)
	require.NotEmpty(t, result.InitialInputReceipt.Submission)
	require.Equal(t, runtime.Bool(true), result.InitialInputReceipt.Acceptance.Sent)

	var permission events.InteractionRequested
	select {
	case permission = <-requests:
	case <-fixture.Context(t).Done():
		t.Fatal("pre-init permission was not exposed")
	}
	require.Equal(t, events.InteractionPermission, permission.Request.Kind)
	require.Equal(t, "early-tool", permission.Request.ToolCallID)
	require.NotEmpty(t, permission.Interaction)
	require.True(t, permission.Blocking)

	answered, err := svc.AnswerInteraction(fixture.Context(t), resource.SessionRef{SessionID: result.Status.SessionID}, string(permission.Interaction), map[string]any{
		"outcome":  "selected",
		"optionId": "allow-once",
	})
	require.NoError(t, err)
	require.Equal(t, runtime.Bool(true), answered.Evidence.Sent)
	require.Nil(t, answered.Evidence.NativeAccepted)
	require.Eventually(t, func() bool {
		current, getErr := svc.GetSession(resource.SessionRef{SessionID: result.Status.SessionID})
		return getErr == nil && current.Status.State == events.Idle
	}, 5*time.Second, 10*time.Millisecond)
	_, err = svc.CloseSession(fixture.Context(t), resource.SessionRef{SessionID: result.Status.SessionID})
	require.NoError(t, err)
	_, err = svc.StopRuntime(fixture.Context(t), "agent")
	require.NoError(t, err)
}

func TestTicket14EarlyCompletionContinuedEventsAndResumeNoReplay(t *testing.T) {
	bin := filepath.Join(root, "ticket14-claude-peer")
	linkFixture(t, bin, "claude-continuity")
	evidence := filepath.Join(t.TempDir(), "inputs.jsonl")
	svc, _ := setup(t, nil)
	work, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	configDir := t.TempDir()
	_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "claude", Config: runtime.Config{"launch": map[string]any{"executable": bin, "env": testpeer.RuntimeEnv(map[string]string{"PEER_EVIDENCE": evidence, "EXPLICIT_CREATE": "1", "CLAUDE_CONFIG_DIR": configDir})}}}})
	require.NoError(t, err)
	_, err = svc.StartRuntime(fixture.Context(t), "agent")
	require.NoError(t, err)
	got, err := svc.CreateSessionWithInput(fixture.Context(t), resource.SessionCreateInput{Metadata: resource.Metadata{Namespace: "default", Name: "first"}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: work}}, InitialInput: &runtime.Input{Content: []events.ContentBlock{events.Text("first")}}})
	require.NoError(t, err)
	require.NotNil(t, got.InitialInputReceipt)
	ref := resource.SessionRef{SessionID: got.Status.SessionID}
	require.Eventually(t, func() bool { r, e := svc.GetSession(ref); return e == nil && r.Status.State == events.Idle }, 5*time.Second, 10*time.Millisecond)
	messages := store.HistoryQuery{Types: []string{"agent.message"}}
	var first store.HistoryPage
	require.Eventually(t, func() bool {
		var err error
		first, err = svc.ListHistoryEvents(ref, messages)
		return err == nil && len(first.Events) == 1
	}, 5*time.Second, 10*time.Millisecond)
	require.Len(t, first.Events, 1)
	require.NotEmpty(t, got.InitialInputReceipt.Submission)
	require.Equal(t, "applied", string(got.InitialInputReceipt.Result))
	require.Equal(t, runtime.Bool(true), got.InitialInputReceipt.Acceptance.Sent)
	claudeMeta, ok := first.Events[0].Meta["claude"].(map[string]any)
	require.True(t, ok)
	require.NotContains(t, claudeMeta, "submission", "MASS must preserve SDK metadata without injecting submission")
	require.Equal(t, "assistant", claudeMeta["type"])
	h, err := transport.New(svc, withTestWriteTimeout(transport.Options{}))
	require.NoError(t, err)
	defer h.Shutdown()
	server := httptest.NewServer(h)
	defer server.Close()
	// The observer drains the close, resume and input events together after the RPC returns.
	c, err := client.New(fixture.RPCEndpoint(server.URL), "", client.Options{
		WriteTimeout: time.Second, SubscriptionQueueCapacity: 64,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close()) })
	observer, err := c.Subscribe(fixture.Context(t), resource.SessionRef{NativeID: got.Status.NativeID})
	require.NoError(t, err)
	defer observer.Close()
	var receipt rpcwire.PromptReceipt
	require.NoError(t, fixture.SaveResult(&receipt)(c.SendPromptV7(fixture.Context(t), resource.SessionRef{NativeID: got.Status.NativeID}, (runtime.Input{Content: []events.ContentBlock{events.Text("second")}}).WithID(), nil)))
	require.NotEqual(t, got.InitialInputReceipt.Submission, receipt.Submission)
	var streamed events.SessionEvent
	for {
		e, err := observer.Next(fixture.Context(t))
		require.NoError(t, err)
		if e.Type() == "agent.message" {
			streamed = e
		}
		if state, ok := e.Payload().(events.StateUpdate); ok && state.State == events.Idle {
			break
		}
	}
	var history store.HistoryPage
	require.Eventually(t, func() bool {
		history, err = svc.ListHistoryEvents(ref, messages)
		return err == nil && len(history.Events) == 2 && history.Events[1].EventID == streamed.EventID
	}, 5*time.Second, 10*time.Millisecond)
	require.Len(t, history.Events, 2)
	persisted, err := json.Marshal(rpcwire.ObservedEvent{SessionEvent: history.Events[1]})
	require.NoError(t, err)
	require.NotNil(t, streamed.Native)
	require.Equal(t, "claude", streamed.Native.AgentType)
	wire, err := json.Marshal(rpcwire.ObservedEvent{SessionEvent: streamed.WithoutNative()})
	require.NoError(t, err)
	require.JSONEq(t, string(persisted), string(wire))
	require.Equal(t, fixture.ScopedItemID(got.Status.NativeID, "message-2:0"), history.Events[1].ItemID)
	_, err = svc.CloseSession(fixture.Context(t), ref)
	require.NoError(t, err)
	project := regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(work, "-")
	transcriptDir := filepath.Join(configDir, "projects", project)
	require.NoError(t, os.MkdirAll(transcriptDir, 0o700))
	row, err := json.Marshal(map[string]any{
		"type": "user", "sessionId": got.Status.NativeID, "cwd": work, "uuid": "saved-user",
		"message": map[string]any{"role": "user", "content": "saved"},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(transcriptDir, got.Status.NativeID+".jsonl"), append(row, '\n'), 0o600))
	publicRef := resource.SessionRef{NativeID: got.Status.NativeID}
	_, err = c.ResumeSessionV7(fixture.Context(t), publicRef, resource.SessionResumeV7{})
	require.NoError(t, err)
	resumedReceipt, err := c.SendPromptV7(fixture.Context(t), publicRef, (runtime.Input{Content: []events.ContentBlock{events.Text("resume")}}).WithID(), nil)
	require.NoError(t, err)
	require.Equal(t, rpcwire.EvidenceYes, resumedReceipt.Evidence.Sent)
	var resumedMessage bool
	for {
		e, err := observer.Next(fixture.Context(t))
		require.NoError(t, err)
		if e.Type() == "agent.message" {
			resumedMessage = true
		}
		if state, ok := e.Payload().(events.StateUpdate); ok && state.State == events.Idle && resumedMessage {
			break
		}
	}
	require.True(t, resumedMessage)
	_, err = svc.CloseSession(fixture.Context(t), ref)
	require.NoError(t, err)
	data, err := os.ReadFile(evidence)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	require.Len(t, lines, 3, "resume must not replay create input")
	var a, b, resumedInput map[string]any
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &a))
	require.NoError(t, json.Unmarshal([]byte(lines[1]), &b))
	require.NoError(t, json.Unmarshal([]byte(lines[2]), &resumedInput))
	require.Equal(t, true, a["after_init"])
	require.Equal(t, a["pid"], b["pid"])
	require.Equal(t, "first", a["text"])
	require.Equal(t, "second", b["text"])
	require.Equal(t, "resume", resumedInput["text"])
	require.Equal(t, true, resumedInput["after_init"])
}

func TestTicket14UnrelatedResultsKeepCurrentWorkOpen(t *testing.T) {
	bin := filepath.Join(root, "ticket14-claude-bounds-peer")
	linkFixture(t, bin, "claude-continuity")
	for _, mode := range []string{"initial-foreign", "initial-child"} {
		t.Run(mode, func(t *testing.T) {
			svc, _ := setup(t, nil)
			evidence := filepath.Join(t.TempDir(), "inputs.jsonl")
			work, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "claude", Config: runtime.Config{"launch": map[string]any{"executable": bin, "env": testpeer.RuntimeEnv(map[string]string{"PEER_EVIDENCE": evidence, "EXPLICIT_CREATE": "1"})}}}})
			require.NoError(t, err)
			_, err = svc.StartRuntime(fixture.Context(t), "agent")
			require.NoError(t, err)
			got, err := svc.CreateSessionWithInput(fixture.Context(t), resource.SessionCreateInput{Metadata: resource.Metadata{Namespace: "default", Name: "first"}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: work}}, InitialInput: &runtime.Input{Content: []events.ContentBlock{events.Text(mode)}}})
			require.NoError(t, err)
			require.NotNil(t, got.InitialInputReceipt)
			ref := resource.SessionRef{SessionID: got.Status.SessionID}
			require.Eventually(t, func() bool {
				page, e := svc.ListHistoryEvents(ref, store.HistoryQuery{Types: []string{"agent.message"}})
				if e != nil || len(page.Events) != 1 {
					return false
				}
				state, e := svc.GetSession(ref)
				return e == nil && state.Status.State == events.Running
			}, 5*time.Second, 10*time.Millisecond, "foreign and child results must retain the observed running state")
			const followUp = "generating" // Keep the peer active until Cancel.
			receipt, err := svc.SendPrompt(fixture.Context(t), ref, runtime.Input{Content: []events.ContentBlock{events.Text(followUp)}})
			require.NoError(t, err)
			require.Equal(t, "applied", string(receipt.Result))
			require.Eventually(t, func() bool {
				raw, e := os.ReadFile(evidence)
				return e == nil && strings.Count(string(raw), "\n") == 2 && strings.Contains(string(raw), followUp)
			}, 5*time.Second, 10*time.Millisecond, "SDK must receive the follow-up without a MASS idle wait")
			_, err = svc.Cancel(fixture.Context(t), ref)
			require.NoError(t, err)
			_, err = svc.CloseSession(fixture.Context(t), ref)
			require.NoError(t, err)
			_, err = svc.StopRuntime(fixture.Context(t), "agent")
			require.NoError(t, err)
		})
	}
}

func TestTicket14IdentityCommitOwnsFirstFacts(t *testing.T) {
	for _, kind := range []string{"claude", "codex"} {
		for _, uncertain := range []bool{false, true} {
			name := kind + "/committed"
			if uncertain {
				name = kind + "/unknown"
			}
			t.Run(name, func(t *testing.T) {
				dir := t.TempDir()
				st, err := massdtest.OpenFileStores(dir, false)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, st.Close()) })
				var meta metastore.MetaStore = st.Meta
				if uncertain {
					meta = &unknownIdentity{MetaStore: st.Meta}
				}
				gate := &identityGate{MetaStore: meta, entered: make(chan struct{}), release: make(chan struct{})}
				var once sync.Once
				release := func() { once.Do(func() { close(gate.release) }) }
				defer release()
				svc := service.NewWithOptions(
					gate, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"claude": claude.Factory{}, "codex": codex.Factory{}}),
					service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
				)
				t.Cleanup(func() { require.NoError(t, svc.Shutdown(fixture.Context(t))) })
				bin := mock
				mode := "explicit-create"
				if kind == "claude" {
					bin = claudeMock
					mode = "explicit-structured"
				}
				path, work := fixture.NativeScenario(t, kind, mode)
				if kind == "codex" && uncertain {
					path, work = fixture.CodexIdentityScenario(t, "codex-explicit")
				} else if kind == "codex" {
					path = fixture.ExpectCodexUserAttempts(t, path, fixture.CodexNoCatchUp, nil)
				}
				_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: kind, Config: runtime.Config{"launch": map[string]any{"executable": bin, "scenario": path, "contextSampling": runtime.ContextSamplingDisabled}}}})
				require.NoError(t, err)
				_, err = svc.StartRuntime(fixture.Context(t), "agent")
				require.NoError(t, err)
				initial := []events.ContentBlock{events.Text("hello")}
				if kind == "codex" {
					initial = append(initial, events.Text("second block"))
				}
				input := resource.SessionCreateInput{Metadata: resource.Metadata{Namespace: "default", Name: "first"}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: work}}, InitialInput: &runtime.Input{Content: initial}}
				type result struct {
					value resource.SessionCreated
					err   error
				}
				done := make(chan result, 1)
				go func() { v, e := svc.CreateSessionWithInput(fixture.Context(t), input); done <- result{v, e} }()
				select {
				case <-gate.entered:
				case <-fixture.Context(t).Done():
					t.Fatal("native create never reached identity commit")
				}
				ref := resource.SessionRef{Namespace: "default", Name: "first"}
				_, err = svc.GetSession(ref)
				require.ErrorIs(t, err, store.ErrNotFound)
				_, err = svc.SubscribeEvents(ref)
				require.ErrorIs(t, err, store.ErrNotFound)
				_, err = svc.ListHistoryEvents(ref, store.HistoryQuery{})
				require.ErrorIs(t, err, store.ErrNotFound)
				select {
				case <-done:
					t.Fatal("create returned before durable identity commit")
				default:
				}
				release()
				var got result
				select {
				case got = <-done:
				case <-fixture.Context(t).Done():
					t.Fatal("create did not settle")
				}
				if uncertain {
					require.ErrorContains(t, got.err, "unknown identity commit")
					t.Cleanup(func() {
						_ = svc.ReconcileOpening(fixture.Context(t), "agent", runtime.Address{Namespace: "default", SessionName: "first"})
					})
					require.Nil(t, got.value.InitialInputReceipt, "failed operation must not return a successful receipt")
					_, err = svc.CreateSessionWithInput(fixture.Context(t), input)
					require.ErrorIs(t, err, store.ErrConflict)
					require.NoError(t, svc.ReconcileOpening(fixture.Context(t), "agent", runtime.Address{Namespace: "default", SessionName: "first"}))
				} else {
					require.NoError(t, got.err)
					require.NotNil(t, got.value.InitialInputReceipt)
				}
				wantMessages := 1
				if uncertain {
					wantMessages = 0
				}
				require.Eventually(t, func() bool {
					page, e := svc.ListHistoryEvents(ref, store.HistoryQuery{})
					if e != nil {
						return false
					}
					n := 0
					for _, event := range page.Events {
						if event.Type() == "agent.message" {
							n++
						}
					}
					return n == wantMessages
				}, 5*time.Second, 10*time.Millisecond)
				page, err := svc.ListHistoryEvents(ref, store.HistoryQuery{})
				require.NoError(t, err)
				persisted, err := svc.GetSession(ref)
				require.NoError(t, err)
				if uncertain {
					require.Empty(t, page.Events, "initial input must wait for identity settlement")
				}
				for _, e := range page.Events {
					require.Equal(t, persisted.Status.SessionID, e.SessionID)
					require.Equal(t, "first", e.SessionName)
					require.Equal(t, events.Source{}, e.Source())
				}
				if !uncertain {
					_, err = svc.CloseSession(fixture.Context(t), ref)
					require.NoError(t, err)
				}
			})
		}
	}
}

func TestTicket14CodexLateInitialReceiptKeepsOwner(t *testing.T) {
	bin := fixtureBinary(t, "ticket14-codex-peer")
	for _, stop := range []bool{false, true} {
		t.Run(strconv.FormatBool(stop), func(t *testing.T) {
			dir := t.TempDir()
			release := func() { require.NoError(t, os.WriteFile(filepath.Join(dir, "release"), nil, 0o600)) }
			svc, _ := setup(t, nil)
			// Always release the authored peer before Service cleanup, including failure.
			t.Cleanup(release)
			_, err := svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "codex", Config: runtime.Config{"launch": map[string]any{"executable": bin, "env": testpeer.RuntimeEnv(map[string]string{"EVIDENCE": dir})}}}})
			require.NoError(t, err)
			_, err = svc.StartRuntime(fixture.Context(t), "agent")
			require.NoError(t, err)
			input := resource.SessionCreateInput{Metadata: resource.Metadata{Namespace: "default", Name: "first"}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: dir}}, InitialInput: new((runtime.Input{Content: []events.ContentBlock{events.Text("caller first")}}).WithID())}
			caller, cancel := context.WithCancel(fixture.Context(t))
			defer cancel()
			type createResult struct {
				created resource.SessionCreated
				err     error
			}
			done := make(chan createResult, 1)
			go func() { created, err := svc.CreateSessionWithInput(caller, input); done <- createResult{created, err} }()
			require.Eventually(t, func() bool { _, e := os.Stat(filepath.Join(dir, "dispatched")); return e == nil }, 5*time.Second, 10*time.Millisecond)
			cancel()
			var original resource.SessionCreated
			select {
			case result := <-done:
				require.NoError(t, result.err)
				original = result.created
				require.Equal(t, "native-1", original.Status.NativeID)
				require.Equal(t, original.Metadata.UID, original.Status.SessionID)
				require.NotNil(t, original.InitialInputError)
				require.Equal(t, "outcome_unknown", original.InitialInputError.Code)
			case <-fixture.Context(t).Done():
				t.Fatal("abandoned caller did not return")
			}
			_, err = svc.CreateSessionWithInput(fixture.Context(t), input)
			require.ErrorIs(t, err, store.ErrConflict, "original dispatch reserves its name")
			var stopped chan error
			if stop {
				stopped = make(chan error, 1)
				go func() { _, e := svc.StopRuntime(fixture.Context(t), "agent"); stopped <- e }()
				select {
				case e := <-stopped:
					t.Fatalf("stop returned before late native receipt: %v", e)
				case <-time.After(100 * time.Millisecond):
				}
			}
			release()
			var stopErr error
			if stop {
				select {
				case e := <-stopped:
					stopErr = e
				case <-fixture.Context(t).Done():
					t.Fatal("stop failed to settle late receipt")
				}
			} else {
				input.Metadata.Name = "healthy"
				got, e := svc.CreateSessionWithInput(fixture.Context(t), input)
				require.NoError(t, e)
				require.Equal(t, "native-2", got.Status.NativeID)
				require.Equal(t, got.Metadata.UID, got.Status.SessionID)
				require.Equal(t, "turn-native-2", got.InitialInputReceipt.Submission)
				_, e = svc.CloseSession(fixture.Context(t), resource.SessionRef{SessionID: got.Status.SessionID})
				require.NoError(t, e)
				_, stopErr = svc.StopRuntime(fixture.Context(t), "agent")
			}
			if stopErr != nil {
				// A receipt can race the independent completion observer. A known
				// unsettled close retains the opening for explicit reconciliation;
				// it never authorizes repeating turn/start or replacing the owner.
				var outcome *runtime.OperationError
				require.ErrorAs(t, stopErr, &outcome)
				require.Equal(t, "outcome_unknown", outcome.Code)
				require.Equal(t, "runtime_stop_unsettled", outcome.Reason)
				t.Logf("public Stop retained original opening after receipt: %v", stopErr)
				var reconcileErr error
				require.Eventually(t, func() bool {
					reconcileErr = svc.ReconcileOpening(fixture.Context(t), "agent", runtime.Address{Namespace: "default", SessionName: "first"})
					if reconcileErr != nil && !errors.Is(reconcileErr, runtime.ErrWorkUnsettled) {
						require.NoError(t, reconcileErr)
					}
					return reconcileErr == nil
				}, 5*time.Second, 10*time.Millisecond, "only confirmed WorkUnsettled (no close dispatched) permits another reconciliation: %v", reconcileErr)
				_, err = svc.StopRuntime(fixture.Context(t), "agent")
				require.NoError(t, err)
			}
			settled, err := svc.GetSession(resource.SessionRef{SessionID: original.Status.SessionID})
			require.NoError(t, err)
			require.Equal(t, events.SessionState("offline"), settled.Status.State)
			require.Equal(t, original.Status.NativeID, settled.Status.NativeID)
			raw, err := os.ReadFile(filepath.Join(dir, "pid"))
			require.NoError(t, err)
			pid, err := strconv.Atoi(string(raw))
			require.NoError(t, err)
			require.ErrorIs(t, syscall.Kill(pid, 0), syscall.ESRCH, "owned shared peer reaped after all original receipt/cleanup responsibilities settled")
			require.FileExists(t, filepath.Join(dir, "stdin-closed"))
			raw, err = os.ReadFile(filepath.Join(dir, "wire.jsonl"))
			require.NoError(t, err)
			starts, closes := 0, 0
			for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
				var v struct {
					Method string
					Params map[string]any
				}
				require.NoError(t, json.Unmarshal([]byte(line), &v))
				if v.Method == "turn/start" && v.Params["threadId"] == "native-1" {
					starts++
				}
				if v.Method == "thread/unsubscribe" && v.Params["threadId"] == "native-1" {
					closes++
				}
			}
			require.Equal(t, 1, starts, "never retry unknown first dispatch")
			require.Equal(t, 1, closes, "release only original native identity once")
			t.Logf("resource ledger: peer pid=%d absent (ESRCH); initial dispatch=1, unsubscribe=1", pid)
		})
	}
}
