package transport

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	rpc2 "github.com/sourcegraph/jsonrpc2"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	eventfile "github.com/zoumo/mass/massd/pkg/eventstore/file"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/metastore/backend"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

const handoffV7Named = `"sessionRef":{"namespace":"demo","name":"review"}`

type handoffV7Driver struct {
	*fixture.WorkDriver
	prefix       string
	opened       chan runtime.OpenRequest
	sent         chan handoffV7Send
	opens        atomic.Int32
	failOpen     atomic.Bool
	holdFirst    atomic.Bool
	firstSource  atomic.Pointer[events.Source]
	latestSource atomic.Pointer[events.Source]
	finishPrompt chan struct{}
}

type handoffV7Send struct {
	nativeID string
	input    runtime.Input
}

func newHandoffV7Driver(prefix string) *handoffV7Driver {
	return &handoffV7Driver{
		WorkDriver: &fixture.WorkDriver{Pipe: runtimefixture.NewOutputs(16)},
		prefix:     prefix, sent: make(chan handoffV7Send, 16), opened: make(chan runtime.OpenRequest, 16),
	}
}

func (driver *handoffV7Driver) Open(_ context.Context, _ runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	driver.opened <- request
	if driver.failOpen.Load() {
		return runtime.SessionInfo{}, runtime.Unavailable("fixture_open_failed")
	}
	if request.ResumeID != "" {
		return runtime.SessionInfo{SessionID: request.ResumeID, Source: events.NewSource()}, nil
	}
	nativeID := fmt.Sprintf("%s-%d", driver.prefix, driver.opens.Add(1))
	source := events.NewSource()
	driver.latestSource.Store(&source)
	if nativeID == driver.prefix+"-1" {
		driver.firstSource.Store(&source)
	}
	return runtime.SessionInfo{SessionID: nativeID, Source: source}, nil
}

func (*handoffV7Driver) SessionStatus(string, events.Source) agent.SessionStatus {
	return agent.SessionStatus{State: events.Idle}
}

func (driver *handoffV7Driver) CloseSession(_ context.Context, nativeID string) error {
	if driver.holdFirst.Load() && nativeID == driver.prefix+"-1" {
		return runtime.Unavailable("fixture_release_unconfirmed")
	}
	return nil
}

func (driver *handoffV7Driver) SendPrompt(_ context.Context, nativeID string, input runtime.Input) (runtime.InputReceipt, error) {
	driver.sent <- handoffV7Send{nativeID: nativeID, input: input}
	switch input.InputID {
	case "not-sent":
		return runtime.InputReceipt{Result: agent.InputNotApplied, Acceptance: runtime.Acceptance{Sent: new(false)}}, nil
	case "rejected":
		return runtime.InputReceipt{
			Result: agent.InputNotApplied, Acceptance: runtime.Acceptance{Sent: new(true), NativeAccepted: new(false)},
		}, nil
	case "unknown":
		return runtime.InputReceipt{Acceptance: runtime.Acceptance{Sent: new(true)}}, nil
	case "old-inflight":
		<-driver.finishPrompt
	}
	return promptV7TestApplied(), nil
}

type handoffV7Factory struct{ driver *handoffV7Driver }

func (factory handoffV7Factory) New(string, runtime.Config) (runtime.Core, error) {
	return runtimefixture.New(factory.driver), nil
}

func (handoffV7Factory) Validate(runtime.Config) error { return nil }

func (handoffV7Factory) ValidateInitialInput(runtime.Input) error { return runtime.Unsupported() }

type handoffV7ReadFault struct {
	service.EventStore
	fail atomic.Bool
}

func (history *handoffV7ReadFault) ReadCommitted(id string, position uint64) (events.SessionEvent, error) {
	if history.fail.Load() {
		return events.SessionEvent{}, runtime.Unavailable("fixture_history_read_failed")
	}
	return history.EventStore.ReadCommitted(id, position)
}

func openHandoffV7Fixture(t *testing.T, authority string) (*websocket.Conn, *service.Service, *massdtest.FileStores, *handoffV7ReadFault, *handoffV7Driver, *handoffV7Driver) {
	t.Helper()
	dir := t.TempDir()
	meta, err := backend.Open(dir, metastore.Config{Backend: authority}, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, meta.Close()) })
	eventStore, err := eventfile.Open(dir, false)
	require.NoError(t, err)
	stores := &massdtest.FileStores{Meta: meta, Events: eventStore}
	source, target := newHandoffV7Driver("first"), newHandoffV7Driver("second")
	history := &handoffV7ReadFault{EventStore: stores.Events}
	svc := service.NewWithOptions(stores.Meta, history, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{
		"codex": handoffV7Factory{driver: source}, "claude": handoffV7Factory{driver: target},
	}), service.Options{})
	t.Cleanup(func() {
		source.holdFirst.Store(false)
		history.fail.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
		require.NoError(t, eventStore.Close())
	})
	require.NoError(t, svc.Prepare(t.Context()))
	addPromptV7TestRuntime(t, svc, "source", "codex")
	addPromptV7TestRuntime(t, svc, "target", "claude")
	socket := dialPromptV7Test(t, servePromptV7Test(t, svc))
	return socket, svc, stores, history, source, target
}

func handoffV7Snapshot(t *testing.T, reply promptV7TestReply) rpcwire.SessionV7 {
	t.Helper()
	require.Nil(t, reply.Error, "%+v", reply.Error)
	var snapshot rpcwire.SessionV7
	require.NoError(t, json.Unmarshal(reply.Result, &snapshot))
	return snapshot
}

func handoffV7Switch(t *testing.T, socket *websocket.Conn, ref, target string) rpcwire.SessionHandoffV7 {
	t.Helper()
	reply := callPromptV7Test(t, socket, "session/handoff", fmt.Sprintf(`{%s,"target":{"runtimeRef":{"name":%q}}}`, ref, target))
	require.Nil(t, reply.Error, "%+v", reply.Error)
	require.NotContains(t, string(reply.Result), "promptReceipt")
	require.NotContains(t, string(reply.Result), `"uid"`)
	var result rpcwire.SessionHandoffV7
	require.NoError(t, json.Unmarshal(reply.Result, &result))
	require.Equal(t, events.Idle, result.Session.Status.State)
	require.Equal(t, target, result.Session.Status.Agent.RuntimeRef.Name)
	return result
}

func handoffV7Prompt(t *testing.T, socket *websocket.Conn, id, purpose, text string) promptV7TestReply {
	t.Helper()
	params := fmt.Sprintf(`{%s,"promptId":%q,"purpose":%q,"content":[{"type":"text","text":%q}]}`, handoffV7Named, id, purpose, text)
	return callPromptV7Test(t, socket, "session/prompt", params)
}

func TestHandoffV7FreshBindingAndNativeReservation(t *testing.T) {
	for _, authority := range []string{"sqlite", "file"} {
		t.Run(authority, func(t *testing.T) { assertHandoffV7FreshBinding(t, authority) })
	}
}

func assertHandoffV7FreshBinding(t *testing.T, authority string) {
	t.Helper()
	socket, svc, stores, _, source, target := openHandoffV7Fixture(t, authority)
	initial := handoffV7Snapshot(t, callPromptV7Test(t, socket, "session/create", sessionV7CreateParams("review", "source")))
	require.Equal(t, "first-1", initial.Status.Agent.SessionID)
	require.Empty(t, (<-source.opened).ResumeID)
	nativeRef := `"sessionRef":{"sessionId":"first-1"}`
	for _, invalid := range []string{
		`"target":{"runtimeRef":"source"}`,
		`"target":{"runtimeRef":{"name":"source","Name":"target"}}`,
		`"target":{"runtimeRef":{"name":"source"},"model":null}`,
		`"target":{"runtimeRef":{"name":"source"}},"withoutHistory":false`,
		`"target":{"runtimeRef":{"name":"source"}},"prompt":{"content":[]}`,
	} {
		reply := callPromptV7Test(t, socket, "session/handoff", "{"+handoffV7Named+","+invalid+"}")
		require.NotNil(t, reply.Error)
		require.EqualValues(t, rpc2.CodeInvalidParams, reply.Error.Code)
	}
	require.Empty(t, source.opened)
	source.failOpen.Store(true)
	sameFailure := callPromptV7Test(t, socket, "session/handoff", `{`+handoffV7Named+`,"target":{"runtimeRef":{"name":"source"}}}`)
	require.NotNil(t, sameFailure.Error)
	require.Empty(t, (<-source.opened).ResumeID)
	require.Equal(t, initial.Status.Agent, handoffV7Snapshot(t, callPromptV7Test(t, socket, "session/get", "{"+nativeRef+"}")).Status.Agent)
	source.failOpen.Store(false)
	target.failOpen.Store(true)
	failed := callPromptV7Test(t, socket, "session/handoff", `{`+handoffV7Named+`,"target":{"runtimeRef":{"name":"target"}}}`)
	require.NotNil(t, failed.Error)
	require.Empty(t, (<-target.opened).ResumeID)
	require.Equal(t, initial.Status.Agent, handoffV7Snapshot(t, callPromptV7Test(t, socket, "session/get", "{"+nativeRef+"}")).Status.Agent)
	target.failOpen.Store(false)
	source.holdFirst.Store(true)

	second := handoffV7Switch(t, socket, nativeRef, "target")
	require.Equal(t, "second-1", second.Session.Status.Agent.SessionID)
	require.Equal(t, initial.Metadata.Name, second.Session.Metadata.Name)
	require.Equal(t, resource.SessionWarningSourceCleanupUnconfirmed, requireWarningCode(t, second.Warnings))
	require.Empty(t, (<-target.opened).ResumeID)
	require.NotNil(t, callPromptV7Test(t, socket, "session/get", "{"+nativeRef+"}").Error)
	require.NotNil(t, callPromptV7Test(t, socket, "session/cancel", "{"+nativeRef+"}").Error)
	claim := resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "imported"},
		Spec:     resource.SessionSpec{RuntimeRef: "source", SessionSpec: runtime.SessionSpec{Cwd: "/remote"}},
		Status:   resource.SessionStatus{SessionID: uuid.NewString(), NativeID: "first-1", State: "offline"},
	}
	_, err := stores.Meta.CreateSession(claim)
	require.ErrorIs(t, err, store.ErrConflict)

	back := handoffV7Switch(t, socket, handoffV7Named, "source")
	require.Equal(t, "first-2", back.Session.Status.Agent.SessionID)
	require.Empty(t, back.Warnings)
	require.Empty(t, (<-source.opened).ResumeID)
	same := handoffV7Switch(t, socket, handoffV7Named, "source")
	require.Equal(t, "first-3", same.Session.Status.Agent.SessionID)
	require.Empty(t, same.Warnings)
	require.Empty(t, (<-source.opened).ResumeID)
	require.Greater(t, same.Session.Metadata.Generation, back.Session.Metadata.Generation)
	require.NotNil(t, callPromptV7Test(t, socket, "session/get", `{"sessionRef":{"sessionId":"first-2"}}`).Error)
	require.Equal(t, same.Session.Status.Agent, handoffV7Snapshot(t, callPromptV7Test(t, socket, "session/get", `{"sessionRef":{"sessionId":"first-3"}}`)).Status.Agent)
	require.Empty(t, source.sent)
	require.Empty(t, target.sent)
	released := claim
	released.Metadata.Name = "already-released"
	released.Status.SessionID, released.Status.NativeID = uuid.NewString(), "first-2"
	_, err = stores.Meta.CreateSession(released)
	require.NoError(t, err)

	source.holdFirst.Store(false)
	_, err = svc.StopRuntime(t.Context(), "source")
	require.NoError(t, err)
	_, err = stores.Meta.CreateSession(claim)
	require.NoError(t, err)
	require.Equal(t, "imported", handoffV7Snapshot(t, callPromptV7Test(t, socket, "session/get", "{"+nativeRef+"}")).Metadata.Name)
}

func requireWarningCode(t *testing.T, warnings []resource.SessionWarning) string {
	t.Helper()
	require.Len(t, warnings, 1)
	return warnings[0].Code
}

func TestHandoffV7ContextOnEligiblePrompt(t *testing.T) {
	socket, _, _, history, source, target := openHandoffV7Fixture(t, "sqlite")
	handoffV7Snapshot(t, callPromptV7Test(t, socket, "session/create", sessionV7CreateParams("review", "source")))
	const protectedText = "fixture-sensitive"
	for _, seed := range []struct{ id, purpose, text string }{
		{"goal", "user", "Continue migration with a small diff"},
		{"private", "internal", "Unshareable internal task"},
		{"command", "user", "/local command"},
		{"credential", "user", "password=" + protectedText},
	} {
		promptV7Success(t, handoffV7Prompt(t, socket, seed.id, seed.purpose, seed.text), seed.id)
		<-source.sent
	}
	result := handoffV7Switch(t, socket, handoffV7Named, "target")
	require.Empty(t, result.Warnings)
	require.Empty(t, target.sent)
	for _, ignored := range []struct{ id, purpose, text string }{
		{"ignored", "internal", "Internal update"},
		{"tool-command", "user", "/help"},
	} {
		promptV7Success(t, handoffV7Prompt(t, socket, ignored.id, ignored.purpose, ignored.text), ignored.id)
		require.Equal(t, ignored.text, (<-target.sent).input.Content[0].Text.Text)
	}
	for _, id := range []string{"not-sent", "rejected", "unknown"} {
		first := handoffV7Prompt(t, socket, id, "user", "New question")
		require.NotNil(t, first.Error)
		offered := <-target.sent
		require.Equal(t, "second-1", offered.nativeID)
		require.Contains(t, offered.input.Content[0].Text.Text, "Continue migration with a small diff")
		require.Contains(t, offered.input.Content[0].Text.Text, "New question")
		require.NotContains(t, offered.input.Content[0].Text.Text, "Unshareable internal task")
		require.NotContains(t, offered.input.Content[0].Text.Text, "/local command")
		require.NotContains(t, offered.input.Content[0].Text.Text, protectedText)
		retry := handoffV7Prompt(t, socket, id, "user", "New question")
		require.NotNil(t, retry.Error)
		require.Empty(t, target.sent)
		if id == "not-sent" || id == "unknown" {
			closed := handoffV7Snapshot(t, callPromptV7Test(t, socket, "session/close", "{"+handoffV7Named+"}"))
			require.Equal(t, events.SessionState("offline"), closed.Status.State)
			resumed := handoffV7Snapshot(t, callPromptV7Test(t, socket, "session/resume", "{"+handoffV7Named+"}"))
			require.Equal(t, result.Session.Status.Agent, resumed.Status.Agent)
			require.Empty(t, target.sent)
		}
	}
	promptV7Success(t, handoffV7Prompt(t, socket, "plain", "user", "No repeated context"), "plain")
	require.Equal(t, "No repeated context", (<-target.sent).input.Content[0].Text.Text)

	history.fail.Store(true)
	switched := handoffV7Switch(t, socket, handoffV7Named, "source")
	require.Equal(t, resource.SessionWarningHistoryUnavailable, requireWarningCode(t, switched.Warnings))
	require.Empty(t, source.sent)
	history.fail.Store(false)
	promptV7Success(t, handoffV7Prompt(t, socket, "no-window", "user", "Use only my question"), "no-window")
	require.Equal(t, "Use only my question", (<-source.sent).input.Content[0].Text.Text)
	unused := handoffV7Switch(t, socket, handoffV7Named, "target")
	require.Empty(t, unused.Warnings)
	fresh := handoffV7Switch(t, socket, handoffV7Named, "source")
	require.Empty(t, fresh.Warnings)
	require.Empty(t, target.sent)
	require.NotNil(t, handoffV7Prompt(t, socket, "unknown", "user", "New question").Error)
	require.Empty(t, source.sent)
	promptV7Success(t, handoffV7Prompt(t, socket, "fresh-window", "user", "Continue from here"), "fresh-window")
	require.Contains(t, (<-source.sent).input.Content[0].Text.Text, "Use only my question")
}

func TestHandoffV7FencesConcurrentPromptAndOldEvents(t *testing.T) {
	socket, svc, _, _, source, _ := openHandoffV7Fixture(t, "sqlite")
	source.finishPrompt = make(chan struct{})
	finish := sync.OnceFunc(func() { close(source.finishPrompt) })
	defer finish()
	created := handoffV7Snapshot(t, callPromptV7Test(t, socket, "session/create", sessionV7CreateParams("review", "source")))
	oldPipe := source.Pipe.Session("demo", "review")
	server := serveV7Fixture(t, svc)
	type observation struct {
		socket observeV7Socket
		id     string
	}
	var observers []observation
	for _, ref := range []string{handoffV7Named, `"sessionRef":{"sessionId":"first-1"}`} {
		observer := openObserveV7Socket(t, server)
		ready := decodeObserveResult[subscribedRPC](t, observer.result(t, "session/subscribe", "{"+ref+"}"))
		require.NotEmpty(t, ready.SubscriptionID)
		observers = append(observers, observation{observer, ready.SubscriptionID})
	}
	requireOrigin := func(eventID, nativeID string) {
		t.Helper()
		for _, observer := range observers {
			var got observeV7Event
			for range 16 {
				got = readObserveNotification(t, observer.socket, observer.id)
				if got.EventID == eventID {
					break
				}
			}
			require.Equal(t, eventID, got.EventID)
			require.Equal(t, "demo", got.Namespace)
			require.Equal(t, "review", got.SessionName)
			require.Empty(t, got.SessionID)
			require.Equal(t, rpcwire.SessionAgentV7{RuntimeRef: rpcwire.RuntimeRef{Name: "source"}, SessionID: nativeID}, got.Agent)
		}
	}
	source.holdFirst.Store(true)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ref := resource.SessionRef{Namespace: "demo", Name: "review"}
	expected := &resource.SessionPromptPrecondition{
		Namespace: ref.Namespace, Name: ref.Name, RuntimeRef: "source", NativeID: created.Status.Agent.SessionID,
	}
	done := make(chan error, 1)
	go func() {
		_, err := svc.SendPromptV7(ctx, ref, runtime.Input{
			InputID: "old-inflight", Content: []events.ContentBlock{events.Text("Admitted originally")},
		}, expected)
		done <- err
	}()
	select {
	case delivery := <-source.sent:
		require.Equal(t, "first-1", delivery.nativeID)
	case <-ctx.Done():
		t.Fatal("old prompt was not admitted")
	}
	switched := handoffV7Switch(t, socket, handoffV7Named, "source")
	require.Equal(t, "first-2", switched.Session.Status.Agent.SessionID)
	require.Equal(t, resource.SessionWarningSourceCleanupUnconfirmed, requireWarningCode(t, switched.Warnings))
	stale := callPromptV7Test(t, socket, "session/prompt", `{`+handoffV7Named+`,"promptId":"stale","content":[{"type":"text","text":"Do not retarget"}],"precondition":{"namespace":"demo","name":"review","agent":{"runtimeRef":{"name":"source"},"sessionId":"first-1"}}}`)
	promptV7Failure(t, stale, "conflict", "prompt_precondition_failed", "stale", rpcwire.DispatchEvidence{
		Sent: rpcwire.EvidenceNo, Accepted: rpcwire.EvidenceUnknown,
	})
	require.Empty(t, source.sent)
	finish()
	require.NoError(t, <-done)
	for _, payload := range []any{
		events.StateUpdate{State: events.Running},
		events.AgentMessage{MessageID: "late-original", Content: []events.ContentBlock{events.Text("Late original answer")}},
	} {
		base := events.EventBase{
			EventID: uuid.NewString(), Namespace: "demo", SessionName: "review", SessionID: "first-1", Time: time.Now(),
		}
		if message, answer := payload.(events.AgentMessage); answer {
			base.ItemID = message.MessageID
		}
		event, err := events.NewEvent(base, payload, *source.firstSource.Load())
		require.NoError(t, err)
		require.NoError(t, oldPipe.Send(ctx, event))
		if _, answer := payload.(events.AgentMessage); answer {
			requireOrigin(event.EventID, "first-1")
		}
	}
	require.Eventually(t, func() bool {
		page, err := svc.ListHistoryEvents(ref, store.HistoryQuery{Limit: 50})
		require.NoError(t, err)
		for _, event := range page.Events {
			if _, answer := event.Payload().(events.AgentMessage); answer {
				return event.Agent != nil && event.Agent.SessionID == "first-1"
			}
		}
		return false
	}, time.Second, time.Millisecond)
	current := handoffV7Snapshot(t, callPromptV7Test(t, socket, "session/get", "{"+handoffV7Named+"}"))
	require.Equal(t, switched.Session.Status.Agent, current.Status.Agent)
	require.Equal(t, events.Idle, current.Status.State)
	promptV7Success(t, handoffV7Prompt(t, socket, "fresh", "user", "New route"), "fresh")
	require.Equal(t, "first-2", (<-source.sent).nativeID)
	newEvent, err := events.NewEvent(events.EventBase{
		EventID: uuid.NewString(), ItemID: "new-answer", Namespace: "demo", SessionName: "review", SessionID: "first-2", Time: time.Now(),
	}, events.AgentMessage{MessageID: "new-answer", Content: []events.ContentBlock{events.Text("New answer")}}, *source.latestSource.Load())
	require.NoError(t, err)
	require.NoError(t, source.Pipe.Send(ctx, newEvent))
	requireOrigin(newEvent.EventID, "first-2")
}
