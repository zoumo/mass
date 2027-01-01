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
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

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

// The public runtime stream proves terminal observation before the authored
// peer releases its response. No scheduling delay stands in for that ordering.
type ticket20TerminalFactory struct {
	runtime.CoreFactory
	resume  <-chan struct{}
	release string
	seen    chan events.SessionEvent
}

func (f ticket20TerminalFactory) New(name string, config runtime.Config) (runtime.Core, error) {
	d, err := f.CoreFactory.New(name, config)
	if err != nil {
		return nil, err
	}
	return ticket20TerminalCore{Core: d, resume: f.resume, release: f.release, seen: f.seen}, nil
}

type ticket20TerminalCore struct {
	runtime.Core
	resume  <-chan struct{}
	release string
	seen    chan events.SessionEvent
}

func (d ticket20TerminalCore) NewSession(address runtime.Address) runtime.Session {
	session := d.Core.NewSession(address)
	if d.resume != nil {
		select {
		case <-d.resume:
		default:
			return session
		}
	}
	return &ticket20TerminalSession{session, d}
}

type ticket20TerminalSession struct {
	runtime.Session
	owner ticket20TerminalCore
}

func (session *ticket20TerminalSession) Events() events.Stream {
	d := session.owner
	stream := session.Session.Events()
	return ticket20TerminalStream{Stream: stream, release: d.release, seen: d.seen}
}

type ticket20TerminalStream struct {
	events.Stream
	release string
	seen    chan events.SessionEvent
}

func (s ticket20TerminalStream) Next(ctx context.Context) (events.StreamItem, error) {
	e, err := s.Stream.Next(ctx)
	state, ok := e.Event.Payload().(events.StateUpdate)
	terminal := ok && state.State == events.Idle
	observe := e.Event.Type() == "agent.message"
	if s.release != "" {
		observe = terminal && state.StopReason != "" || observe
	}
	if err == nil && observe {
		s.seen <- e.Event
		if terminal && s.release != "" {
			err = os.WriteFile(s.release, nil, 0o600)
		}
	}
	return e, err
}

func TestTicket20ExplicitResumeRPC(t *testing.T) {
	bin := fixtureBinary(t, "ticket14-recovery-peer")
	for _, scenario := range []struct{ kind, mode string }{{"claude", "early-terminal"}, {"codex", "early-terminal"}, {"codex", "terminal-before-receipt"}} {
		t.Run(scenario.kind+"/"+scenario.mode, func(t *testing.T) {
			kind := scenario.kind
			work, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			native := t.TempDir()
			st, err := massdtest.OpenFileStores(t.TempDir(), false)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, st.Close()) })

			factories := map[string]runtime.CoreFactory{"claude": claude.Factory{}, "codex": codex.Factory{}}
			resume := make(chan struct{})
			seen := make(chan events.SessionEvent, 2)
			if scenario.mode == "terminal-before-receipt" {
				release := filepath.Join(native, "release-receipt")
				factories[kind] = ticket20TerminalFactory{CoreFactory: factories[kind], resume: resume, release: release, seen: seen}
				// Release a gated peer even when a public assertion fails.
				defer func() { assert.NoError(t, os.WriteFile(release, nil, 0o600)) }()
			}
			config := t.TempDir()
			key := regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(work, "-")
			project := filepath.Join(config, "projects", key)
			require.NoError(t, os.MkdirAll(project, 0o700))
			svc := service.NewWithOptions(
				st.Meta, st.Events, runtime.NewCoreRegistry(factories),
				service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
			)
			t.Cleanup(func() {
				cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				assert.NoError(t, svc.Shutdown(cleanup))
			})
			env := map[string]string{"PEER_KIND": kind, "PEER_DIR": native, "WORK_DIR": work, "RESUME_INPUT_MODE": scenario.mode, "CLAUDE_CONFIG_DIR": config, "SAVED_TRANSCRIPT_DIR": project}
			_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: kind, Config: runtime.Config{"launch": map[string]any{"executable": bin, "env": testpeer.RuntimeEnv(env)}}}})
			require.NoError(t, err)
			_, err = svc.StartRuntime(fixture.Context(t), "agent")
			require.NoError(t, err)
			first := runtime.Input{Content: []events.ContentBlock{events.Text("first create input")}}
			created, err := svc.CreateSessionWithInput(fixture.Context(t), resource.SessionCreateInput{Metadata: resource.Metadata{Namespace: "default", Name: "original"}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: work}}, InitialInput: &first})
			require.NoError(t, err)
			ref := resource.SessionRef{SessionID: created.Status.SessionID}
			wait := func(n int) store.HistoryPage {
				var page store.HistoryPage
				require.Eventually(t, func() bool {
					page, err = svc.ListHistoryEvents(ref, store.HistoryQuery{Types: []string{"agent.message"}})
					if err != nil || len(page.Events) != n {
						return false
					}
					r, e := svc.GetSession(ref)
					return e == nil && r.Status.State == events.Idle
				}, 5*time.Second, 10*time.Millisecond)
				return page
			}
			before := wait(1)
			_, err = svc.CloseSession(fixture.Context(t), ref)
			require.NoError(t, err)
			h, err := transport.New(svc, withTestWriteTimeout(transport.Options{}))
			require.NoError(t, err)
			t.Cleanup(h.Shutdown)
			server := httptest.NewServer(h)
			t.Cleanup(server.Close)
			c, err := client.New(fixture.RPCEndpoint(server.URL), "", client.Options{
				WriteTimeout: time.Second, SubscriptionQueueCapacity: 32,
			})
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, c.Close()) })
			observer, err := c.Subscribe(fixture.Context(t), resource.SessionRef{NativeID: created.Status.NativeID})
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, observer.Close()) })
			originalWire, err := os.ReadFile(filepath.Join(native, "wire.jsonl"))
			require.NoError(t, err)
			for _, invalid := range []string{`{"content":[]}`, `null`, `{"content":[{"type":"image","data":"aA==","mimeType":"image/png"}]}`, `{"content":[{"type":"text","text":"not sent","annotations":{"audience":["user"]}}]}`} {
				params, e := json.Marshal(map[string]any{
					"session": ref,
					"prompt":  json.RawMessage(invalid),
				})
				require.NoError(t, e)
				response := fixture.CallRawRPC(t, fixture.RPCEndpoint(server.URL), "", "session/resume", params)
				require.NotNil(t, response.Error)
				wire, e := os.ReadFile(filepath.Join(native, "wire.jsonl"))
				require.NoError(t, e)
				require.Equal(t, originalWire, wire, "invalid/unsupported input must not restore a native connection")
			}
			if scenario.mode == "terminal-before-receipt" {
				require.NoFileExists(t, filepath.Join(native, "release-receipt"))
			}
			close(resume)
			wireRef := resource.SessionRef{NativeID: created.Status.NativeID}
			got, err := c.ResumeSessionV7(fixture.Context(t), wireRef, resource.SessionResumeV7{})
			require.NoError(t, err)
			require.Equal(t, wireRef.NativeID, got.Status.Agent.SessionID)
			receipt, err := c.SendPromptV7(fixture.Context(t), wireRef, (runtime.Input{Content: []events.ContentBlock{events.Text("new resume input")}}).WithID(), nil)
			require.NoError(t, err)
			require.NotEmpty(t, receipt.Submission)
			require.Equal(t, rpcwire.EvidenceYes, receipt.Evidence.Sent)
			if kind == "claude" {
				require.Equal(t, rpcwire.EvidenceUnknown, receipt.Evidence.Accepted)
			} else {
				require.Equal(t, rpcwire.EvidenceYes, receipt.Evidence.Accepted)
			}
			var runtimeMessage events.SessionEvent
			if scenario.mode == "terminal-before-receipt" {
				require.FileExists(t, filepath.Join(native, "receipt-gated"), "peer must hold the resume receipt until the public stream observes completion")
				require.Equal(t, "turn-2", receipt.Submission)
				for _, typ := range []string{"agent.message", "session.state_update"} {
					select {
					case observed := <-seen:
						require.Equal(t, typ, observed.Type())
						require.Equal(t, got.Status.Agent.SessionID, observed.SessionID)
						if typ == "agent.message" {
							runtimeMessage = observed
						}
					default:
						t.Fatal("resume receipt returned without observing answer and terminal on the public runtime stream")
					}
				}
			}
			after := wait(2)
			if scenario.mode == "terminal-before-receipt" {
				require.Equal(t, fixture.ScopedItemID(got.Status.Agent.SessionID, runtimeMessage.ItemID), after.Events[1].ItemID)
				require.Equal(t, runtimeMessage.Payload(), after.Events[1].Payload())
			}
			require.Equal(t, before.Events[0], after.Events[0])
			require.Equal(t, events.Text("new resume input"), after.Events[1].Payload().(events.AgentMessage).Content[0])
			for {
				streamed, e := observer.Next(fixture.Context(t))
				require.NoError(t, e)
				if streamed.Type() != "agent.message" {
					continue
				}
				persisted, e := json.Marshal(rpcwire.ObservedEvent{SessionEvent: after.Events[1]})
				require.NoError(t, e)
				require.NotNil(t, streamed.Native)
				require.Equal(t, kind, streamed.Native.AgentType)
				wire, e := json.Marshal(rpcwire.ObservedEvent{SessionEvent: streamed.WithoutNative()})
				require.NoError(t, e)
				require.JSONEq(t, string(persisted), string(wire))
				require.Equal(t, events.Source{}, streamed.Source())
				break
			}
			_, err = svc.SendPrompt(fixture.Context(t), ref, runtime.Input{Content: []events.ContentBlock{events.Text("continued input")}})
			require.NoError(t, err, "early terminal must not be reset when installing receipt")
			wait(3)
			_, err = svc.CloseSession(fixture.Context(t), ref)
			require.NoError(t, err)
			wire, err := os.ReadFile(filepath.Join(native, "wire.jsonl"))
			require.NoError(t, err)
			var texts []string
			for line := range strings.SplitSeq(strings.TrimSpace(string(wire)), "\n") {
				var call fixture.NativeCall
				require.NoError(t, json.Unmarshal([]byte(line), &call))
				if call.Method == "input" {
					texts = append(texts, call.Params["text"].(string))
				}
			}
			require.Equal(t, []string{"first create input", "new resume input", "continued input"}, texts)
		})
	}
}

type ticket20Fixture struct {
	svc             *service.Service
	data, native    string
	work, nativeID  string
	runtimeResource resource.Runtime
	ref             resource.SessionRef
	close           func()
	wrapFactory     func(runtime.CoreFactory) runtime.CoreFactory
	wrapMetadata    func(metastore.MetaStore) metastore.MetaStore
}

func ticket20Open(t *testing.T, f *ticket20Fixture, create bool) {
	t.Helper()
	st, err := massdtest.OpenFileStores(f.data, false)
	require.NoError(t, err)
	closeStore := sync.OnceFunc(func() { assert.NoError(t, st.Close()) })
	t.Cleanup(closeStore)
	factories := map[string]runtime.CoreFactory{"claude": claude.Factory{}, "codex": codex.Factory{}}
	if f.wrapFactory != nil {
		for kind, factory := range factories {
			factories[kind] = f.wrapFactory(factory)
		}
	}
	var meta metastore.MetaStore = st.Meta
	if f.wrapMetadata != nil {
		meta = f.wrapMetadata(meta)
	}
	f.svc = service.NewWithOptions(
		meta, st.Events, runtime.NewCoreRegistry(factories),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	svc := f.svc
	closeService := sync.OnceFunc(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		assert.NoError(t, svc.Shutdown(cleanup))
	})
	t.Cleanup(closeService)
	f.close = func() { closeService(); closeStore() }
	if create {
		_, err = svc.CreateRuntime(f.runtimeResource)
		require.NoError(t, err)
	}
	_, err = svc.StartRuntime(fixture.Context(t), "agent")
	require.NoError(t, err)
}

func ticket20Setup(t *testing.T, kind, mode string) *ticket20Fixture {
	t.Helper()
	f := &ticket20Fixture{data: t.TempDir(), native: t.TempDir()}
	var err error
	f.work, err = filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	config := t.TempDir()
	key := regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(f.work, "-")
	project := filepath.Join(config, "projects", key)
	require.NoError(t, os.MkdirAll(project, 0o700))
	env := map[string]string{"PEER_KIND": kind, "PEER_DIR": f.native, "WORK_DIR": f.work, "RESUME_INPUT_MODE": mode, "CLAUDE_CONFIG_DIR": config, "SAVED_TRANSCRIPT_DIR": project}
	f.runtimeResource = resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: kind, Config: runtime.Config{"launch": map[string]any{"executable": fixtureBinary(t, "ticket14-recovery-peer"), "env": testpeer.RuntimeEnv(env)}}}}
	ticket20Open(t, f, true)
	first := runtime.Input{Content: []events.ContentBlock{events.Text("original input")}}
	created, err := f.svc.CreateSessionWithInput(fixture.Context(t), resource.SessionCreateInput{Metadata: resource.Metadata{Namespace: "default", Name: "original"}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: f.work}}, InitialInput: &first})
	require.NoError(t, err)
	require.NotEmpty(t, created.Status.SessionID)
	f.ref = resource.SessionRef{SessionID: created.Status.SessionID}
	f.nativeID = created.Status.NativeID
	require.NotEqual(t, f.ref.SessionID, f.nativeID)
	ticket20Wait(t, f, 1)
	_, err = f.svc.CloseSession(fixture.Context(t), f.ref)
	require.NoError(t, err)
	return f
}

func ticket20Wait(t *testing.T, f *ticket20Fixture, n int) store.HistoryPage {
	t.Helper()
	var page store.HistoryPage
	var state resource.Session
	var err error
	require.Eventually(t, func() bool {
		page, err = f.svc.ListHistoryEvents(f.ref, store.HistoryQuery{Types: []string{"agent.message"}})
		if err != nil || len(page.Events) != n {
			return false
		}
		state, err = f.svc.GetSession(f.ref)
		return err == nil && state.Status.State == events.Idle
	}, 5*time.Second, 10*time.Millisecond, "expected %d durable answers and idle", n)
	return page
}

func ticket20Wire(t *testing.T, f *ticket20Fixture) []fixture.NativeCall {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.native, "wire.jsonl"))
	require.NoError(t, err)
	var calls []fixture.NativeCall
	for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		var call fixture.NativeCall
		require.NoError(t, json.Unmarshal([]byte(line), &call))
		calls = append(calls, call)
	}
	return calls
}

func ticket20Released(t *testing.T, f *ticket20Fixture) {
	t.Helper()
	opened, released := map[int]bool{}, map[int]bool{}
	for _, call := range ticket20Wire(t, f) {
		if call.Method == "opened" {
			opened[call.PID] = true
		}
		if call.Method == "released" {
			released[call.PID] = true
		}
	}
	require.Equal(t, opened, released)
	for pid := range opened {
		require.ErrorIs(t, syscall.Kill(pid, 0), syscall.ESRCH, "owned peer %d remains", pid)
	}
}

func TestTicket20ResumeIdentityMismatchFailsBeforeInput(t *testing.T) {
	for _, mode := range []string{"wrong-id", "wrong-cwd"} {
		t.Run(mode, func(t *testing.T) {
			f := ticket20Setup(t, "claude", mode)
			before, err := f.svc.ListHistoryEvents(f.ref, store.HistoryQuery{})
			require.NoError(t, err)
			subscription, err := f.svc.SubscribeEvents(f.ref)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, subscription.Close()) })
			got, err := f.svc.ResumeSessionWithOptions(fixture.Context(t), f.ref, resource.SessionResume{Prompt: &runtime.Input{Content: []events.ContentBlock{events.Text("already sent")}}})
			require.Error(t, err)
			var op *runtime.OperationError
			require.ErrorAs(t, err, &op)
			require.Equal(t, "native_rejected", op.Code)
			require.Equal(t, "resume_identity_conflict", op.Reason)
			require.ErrorIs(t, err, runtime.ErrResourcesReleased)
			require.Nil(t, got.PromptReceipt)
			state, err := f.svc.GetSession(f.ref)
			require.NoError(t, err)
			require.Equal(t, f.ref.SessionID, state.Status.SessionID)
			require.Equal(t, events.SessionState("offline"), state.Status.State)
			after, err := f.svc.ListHistoryEvents(f.ref, store.HistoryQuery{})
			require.NoError(t, err)
			require.Equal(t, before, after, "pre-identity terminal facts must not escape a mismatch")
			select {
			case event := <-subscription.Events():
				t.Fatalf("unverified event published: %s", event.Type())
			default:
			}
			var texts []string
			var opened int
			for _, call := range ticket20Wire(t, f) {
				switch call.Method {
				case "input":
					texts = append(texts, call.Params["text"].(string))
				case "opened":
					opened++
				}
			}
			require.Equal(t, 2, opened, "both original open and rejected resume must reach the native peer")
			require.Equal(t, []string{"original input"}, texts, "identity mismatch must be rejected before input dispatch")
			ticket20Released(t, f)
			f.close()
		})
	}
}

func TestTicket20StructuredCLIAndDurableRecoveryNeverReplay(t *testing.T) {
	for _, kind := range []string{"claude", "codex"} {
		t.Run(kind, func(t *testing.T) {
			f := ticket20Setup(t, kind, "early-terminal")
			h, err := transport.New(f.svc, withTestWriteTimeout(transport.Options{}))
			require.NoError(t, err)
			t.Cleanup(h.Shutdown)
			server := httptest.NewServer(h)
			t.Cleanup(server.Close)
			path := filepath.Join(t.TempDir(), "new-input.json")
			input := `{"content":[{"type":"text","text":"new explicit input"}]}`
			expectedBlocks := 1
			if kind == "codex" {
				input = `{"content":[{"type":"text","text":"new "},{"type":"text","text":"explicit input"}]}`
				expectedBlocks = 2
			}
			require.NoError(t, os.WriteFile(path, []byte(input), 0o600))
			args := []string{"--url", fixture.RPCEndpoint(server.URL), "-o", "json", "session", "resume", "original", "-n", "default", "--input-file", path}
			cmd := exec.CommandContext(fixture.Context(t), ctl, args...)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			raw, err := cmd.Output()
			require.NoError(t, err, "%s", stderr.String())
			var resumed rpcwire.SessionV7
			require.NoError(t, json.Unmarshal(raw, &resumed))
			require.Equal(t, f.nativeID, resumed.Status.Agent.SessionID)
			receipt := readCLIPromptReceipt(t, stderr.String())
			before := ticket20Wait(t, f, 2)
			require.Equal(t, events.Text("new explicit input"), before.Events[1].Payload().(events.AgentMessage).Content[0])
			var original runtime.Input
			require.NoError(t, json.Unmarshal([]byte(input), &original))
			original.InputID = receipt.PromptID
			retry := fixture.NewRPCClient(t, server.URL, "")
			known, err := retry.SendPromptFromSessionV7(fixture.Context(t), resumed, original)
			require.NoError(t, err)
			require.Equal(t, receipt, known)
			for _, call := range ticket20Wire(t, f) {
				if call.Method == "input" && call.Params["text"] == "new explicit input" {
					if kind == "claude" {
						require.Equal(t, "new explicit input", call.Params["content"])
						continue
					}
					blocks := call.Params["content"].([]any)
					require.Len(t, blocks, expectedBlocks, "supported input must not be flattened")
					if kind == "codex" {
						require.Equal(t, "new ", blocks[0].(map[string]any)["text"])
						require.Equal(t, "explicit input", blocks[1].(map[string]any)["text"])
					}
				}
			}
			_, err = f.svc.CloseSession(fixture.Context(t), f.ref)
			require.NoError(t, err)
			f.close()
			ticket20Open(t, f, false)
			durable, err := f.svc.ListHistoryEvents(f.ref, store.HistoryQuery{Types: []string{"agent.message"}})
			require.NoError(t, err)
			require.Equal(t, before, durable)
			h2, err := transport.New(f.svc, withTestWriteTimeout(transport.Options{}))
			require.NoError(t, err)
			t.Cleanup(h2.Shutdown)
			server2 := httptest.NewServer(h2)
			t.Cleanup(server2.Close)
			emptyClient := fixture.NewRPCClient(t, server2.URL, "")
			err = fixture.DiscardResult(emptyClient.ResumeSessionV7(fixture.Context(t), resource.SessionRef{NativeID: f.nativeID}, resource.SessionResumeV7{}))
			require.NoError(t, err)
			_, err = f.svc.SendPrompt(fixture.Context(t), f.ref, runtime.Input{Content: []events.ContentBlock{events.Text("after restart")}})
			require.NoError(t, err)
			ticket20Wait(t, f, 3)
			_, err = f.svc.CloseSession(fixture.Context(t), f.ref)
			require.NoError(t, err)
			// The generated client carries explicit input by ID as well as CLI's name route.
			c := fixture.NewRPCClient(t, server2.URL, "")
			wireRef := resource.SessionRef{NativeID: f.nativeID}
			require.NoError(t, fixture.DiscardResult(c.ResumeSessionV7(fixture.Context(t), wireRef, resource.SessionResumeV7{})))
			receipt, err = c.SendPromptV7(fixture.Context(t), wireRef, (runtime.Input{Content: []events.ContentBlock{events.Text("second opt-in")}}).WithID(), nil)
			require.NoError(t, err)
			require.NotEmpty(t, receipt.PromptID)
			ticket20Wait(t, f, 4)
			_, err = f.svc.CloseSession(fixture.Context(t), f.ref)
			require.NoError(t, err)
			f.close()

			// Import actual native saved history into a new durable MASS authority.
			f.data = t.TempDir()

			ticket20Open(t, f, true)
			accepted, err := f.svc.LoadSession(fixture.Context(t), resource.SessionLoad{Metadata: resource.Metadata{Namespace: "default", Name: "imported"}, RuntimeRef: "agent", Cwd: f.work, SessionID: f.nativeID})
			require.NoError(t, err)
			require.Equal(t, f.nativeID, accepted.Session.Status.NativeID)
			require.NotEqual(t, f.ref.SessionID, accepted.Session.Status.SessionID)
			f.ref = resource.SessionRef{SessionID: accepted.Session.Status.SessionID}
			var state resource.Session
			require.Eventually(t, func() bool {
				state, err = f.svc.GetSession(f.ref)
				return err == nil && (state.Status.HistoryLoad.Phase == "completed" || state.Status.HistoryLoad.Phase == "failed")
			}, 5*time.Second, 10*time.Millisecond)
			require.Equal(t, "completed", state.Status.HistoryLoad.Phase, "%+v", state.Status.HistoryLoad)
			require.True(t, state.Status.HistoryLoad.DeliveryCompleted)
			page := awaitServiceHistory(t, f.svc, f.ref, state.Status.HistoryLoad.LastCommittedEventID)
			require.Len(t, page.Events, 8)
			for i, text := range []string{"original input", "new explicit input", "after restart", "second opt-in"} {
				require.Equal(t, events.Text(text), page.Events[2*i].Payload().(agent.DialogueUser).Content[0])
				require.Equal(t, events.Text(text), page.Events[2*i+1].Payload().(events.AgentMessage).Content[0])
			}
			_, err = f.svc.SendPrompt(fixture.Context(t), f.ref, runtime.Input{Content: []events.ContentBlock{events.Text("after native load")}})
			require.NoError(t, err)
			ticket20Wait(t, f, 5)
			f.close()
			var texts []string
			for _, call := range ticket20Wire(t, f) {
				if call.Method == "input" {
					require.Equal(t, f.nativeID, call.Params["sessionId"])
					texts = append(texts, call.Params["text"].(string))
				}
			}
			require.Equal(t, []string{"original input", "new explicit input", "after restart", "second opt-in", "after native load"}, texts)
			ticket20Released(t, f)
		})
	}
}

func TestTicket20ResumeCallerAbandonRetainsStopOwnership(t *testing.T) {
	for _, stop := range []string{"Stop", "Shutdown"} {
		t.Run(stop, func(t *testing.T) {
			f := ticket20Setup(t, "claude", "hold-init")
			before, err := f.svc.ListHistoryEvents(f.ref, store.HistoryQuery{})
			require.NoError(t, err)
			caller, cancel := context.WithCancel(fixture.Context(t))
			t.Cleanup(cancel)
			result := make(chan error, 1)
			go func() {
				_, e := f.svc.ResumeSessionWithOptions(caller, f.ref, resource.SessionResume{Prompt: &runtime.Input{Content: []events.ContentBlock{events.Text("new pending input")}}})
				result <- e
			}()
			require.Eventually(t, func() bool {
				opened := 0
				for _, call := range ticket20Wire(t, f) {
					if call.Method == "opened" {
						opened++
					}
				}
				return opened == 2
			}, 5*time.Second, 10*time.Millisecond)
			cancel()
			select {
			case err = <-result:
				var op *runtime.OperationError
				require.ErrorAs(t, err, &op)
				require.Equal(t, "lifecycle_wait_abandoned", op.Reason)
			case <-fixture.Context(t).Done():
				t.Fatal("caller failed to abandon wait")
			}
			_, err = f.svc.SendPrompt(fixture.Context(t), f.ref, runtime.Input{Content: []events.ContentBlock{events.Text("must not send")}})
			require.Error(t, err)
			if stop == "Stop" {
				_, err = f.svc.StopRuntime(fixture.Context(t), "agent")
			} else {
				err = f.svc.Shutdown(fixture.Context(t))
			}
			require.NoError(t, err)
			state, err := f.svc.GetSession(f.ref)
			require.NoError(t, err)
			require.Equal(t, f.ref.SessionID, state.Status.SessionID)
			require.Equal(t, events.SessionState("offline"), state.Status.State)
			after, err := f.svc.ListHistoryEvents(f.ref, store.HistoryQuery{})
			require.NoError(t, err)
			require.Equal(t, before, after)
			f.close()
			ticket20Released(t, f)
		})
	}
}

// This provider supports ordinary restoration but rejects explicit input
// both before startup and when the Core is already running.
type (
	ticket20OrdinaryDriver  struct{ runtime.Core }
	ticket20OrdinaryFactory struct{ runtime.CoreFactory }
)

func (ticket20OrdinaryFactory) ValidateInitialInput(runtime.Input) error {
	return runtime.Unsupported()
}

func (ticket20OrdinaryDriver) ValidateInitialInput(runtime.Input) error {
	return runtime.Unsupported()
}

func (f ticket20OrdinaryFactory) New(name string, config runtime.Config) (runtime.Core, error) {
	driver, err := f.CoreFactory.New(name, config)
	return ticket20OrdinaryDriver{driver}, err
}

func TestTicket20UnsupportedCapabilityHasNoNativeSideEffects(t *testing.T) {
	for _, kind := range []string{"claude", "codex"} {
		t.Run(kind, func(t *testing.T) {
			f := ticket20Setup(t, kind, "")
			f.close()
			f.wrapFactory = func(factory runtime.CoreFactory) runtime.CoreFactory { return ticket20OrdinaryFactory{factory} }
			ticket20Open(t, f, false)
			before, err := f.svc.GetSession(f.ref)
			require.NoError(t, err)
			wire, err := os.ReadFile(filepath.Join(f.native, "wire.jsonl"))
			require.NoError(t, err)
			_, err = f.svc.ResumeSessionWithOptions(fixture.Context(t), f.ref, resource.SessionResume{Prompt: &runtime.Input{Content: []events.ContentBlock{events.Text("must not dispatch")}}})
			var op *runtime.OperationError
			require.ErrorAs(t, err, &op)
			require.Equal(t, "unsupported", op.Code)
			after, err := f.svc.GetSession(f.ref)
			require.NoError(t, err)
			require.Equal(t, before, after)
			actual, err := os.ReadFile(filepath.Join(f.native, "wire.jsonl"))
			require.NoError(t, err)
			require.Equal(t, wire, actual)
			_, err = f.svc.ResumeSession(fixture.Context(t), f.ref)
			require.NoError(t, err, "ordinary restoration must remain available")
			f.close()
			ticket20Released(t, f)
		})
	}
}

func TestTicket20ClaudeZeroInputResumeUsesNativeIdentity(t *testing.T) {
	f := ticket20Setup(t, "claude", "identity-only")
	before, err := os.ReadFile(filepath.Join(f.native, "wire.jsonl"))
	require.NoError(t, err)
	resumed, err := f.svc.ResumeSession(fixture.Context(t), f.ref)
	require.NoError(t, err)
	require.Equal(t, f.ref.SessionID, resumed.Status.SessionID)
	require.Equal(t, events.Unknown, resumed.Status.State)
	current, err := f.svc.GetSession(f.ref)
	require.NoError(t, err)
	require.Equal(t, events.Unknown, current.Status.State)
	after, err := os.ReadFile(filepath.Join(f.native, "wire.jsonl"))
	require.NoError(t, err)
	require.NotEqual(t, before, after, "resume must open and verify its native identity")
	for _, call := range ticket20Wire(t, f) {
		if call.Method == "input" {
			require.Equal(t, "original input", call.Params["text"], "zero-input resume must not dispatch a hidden prompt")
		}
	}
	_, err = f.svc.CloseSession(fixture.Context(t), f.ref)
	require.NoError(t, err)
	f.close()
	ticket20Released(t, f)
}

type ticket20ResumeCommit struct {
	metastore.MetaStore
	once             sync.Once
	entered, release chan struct{}
	fail             bool
}

func (m *ticket20ResumeCommit) UpdateSession(session resource.Session) (resource.Session, error) {
	var err error
	if session.Status.AppliedGeneration != 0 {
		m.once.Do(func() {
			close(m.entered)
			<-m.release
			if m.fail {
				err = errors.New("injected resume identity commit failure")
			}
		})
	}
	if err != nil {
		return session, err
	}
	return m.MetaStore.UpdateSession(session)
}

func TestTicket20ResumeCommitGatesFactsAndReceipt(t *testing.T) {
	for _, kind := range []string{"claude", "codex"} {
		for _, fail := range []bool{false, true} {
			name := kind + "/committed"
			if fail {
				name = kind + "/failed"
			}
			t.Run(name, func(t *testing.T) {
				f := ticket20Setup(t, kind, "early-terminal")
				if fail {
					archived, err := f.svc.ArchiveSession(f.ref)
					require.NoError(t, err)
					require.True(t, archived.Spec.Archived)
				}
				f.close()
				gate := &ticket20ResumeCommit{entered: make(chan struct{}), release: make(chan struct{}), fail: fail}
				release := sync.OnceFunc(func() { close(gate.release) })
				seen := make(chan events.SessionEvent, 2)
				f.wrapFactory = func(factory runtime.CoreFactory) runtime.CoreFactory {
					return ticket20TerminalFactory{CoreFactory: factory, seen: seen}
				}
				f.wrapMetadata = func(meta metastore.MetaStore) metastore.MetaStore { gate.MetaStore = meta; return gate }
				ticket20Open(t, f, false)
				// Release before Service/store cleanup even when an assertion fails.
				t.Cleanup(release)
				before, err := f.svc.ListHistoryEvents(f.ref, store.HistoryQuery{})
				require.NoError(t, err)
				sub, err := f.svc.SubscribeEvents(f.ref)
				require.NoError(t, err)
				t.Cleanup(func() { assert.NoError(t, sub.Close()) })
				type outcome struct {
					value resource.SessionTransition
					err   error
				}
				done := make(chan outcome, 1)
				go func() {
					value, e := f.svc.ResumeSessionWithOptions(fixture.Context(t), f.ref, resource.SessionResume{Prompt: &runtime.Input{Content: []events.ContentBlock{events.Text("before commit")}}})
					done <- outcome{value, e}
				}()
				select {
				case <-gate.entered:
				case <-fixture.Context(t).Done():
					t.Fatal("resume never reached binding commit")
				}
				select {
				case <-seen:
					t.Fatal("input reached the native stream before commit")
				default:
				}
				page, err := f.svc.ListHistoryEvents(f.ref, store.HistoryQuery{})
				require.NoError(t, err)
				require.Equal(t, before, page)
				select {
				case <-done:
					t.Fatal("receipt escaped before commit")
				default:
				}
				select {
				case <-sub.Events():
					t.Fatal("fact escaped before commit")
				default:
				}
				release()
				var got outcome
				select {
				case got = <-done:
				case <-fixture.Context(t).Done():
					t.Fatal("resume did not settle")
				}
				if fail {
					t.Cleanup(func() {
						cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
						defer cancel()
						// An assertion failure must still settle the owned unpublished
						// facts before Service and authority cleanup run.
						_ = f.svc.ReconcileOpening(cleanup, "agent", runtime.Address{Namespace: "default", SessionName: "original"})
					})
					require.ErrorContains(t, got.err, "injected resume identity commit failure")
					require.Nil(t, got.value.PromptReceipt)
					stored, err := f.svc.GetSession(f.ref)
					require.NoError(t, err)
					require.True(t, stored.Spec.Archived)
					_, err = f.svc.UnarchiveSession(f.ref)
					require.NoError(t, err)
					require.NoError(t, f.svc.ReconcileOpening(fixture.Context(t), "agent", runtime.Address{Namespace: "default", SessionName: "original"}))
					stored, err = f.svc.GetSession(f.ref)
					require.NoError(t, err)
					require.False(t, stored.Spec.Archived)
					resumed, err := f.svc.ResumeSession(fixture.Context(t), f.ref)
					require.NoError(t, err)
					require.Equal(t, f.ref.SessionID, resumed.Status.SessionID)
				} else {
					require.NoError(t, got.err)
					require.NotNil(t, got.value.PromptReceipt)
				}
				wantMessages := 2
				if fail {
					wantMessages = 1
				}
				require.Eventually(t, func() bool {
					page, err = f.svc.ListHistoryEvents(f.ref, store.HistoryQuery{Types: []string{"agent.message"}})
					return err == nil && len(page.Events) == wantMessages
				}, 5*time.Second, 10*time.Millisecond)
				if !fail {
					require.Equal(t, events.Text("before commit"), page.Events[1].Payload().(events.AgentMessage).Content[0])
				}
				f.close()
				ticket20Released(t, f)
			})
		}
	}
}
