package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

type typedSessionDriver struct {
	pipe *runtimefixture.Outputs

	mu            sync.Mutex
	next          int
	openInputs    []runtime.Input
	resumeInputs  []runtime.Input
	promptTargets []resource.Session
	resumePrompts []string
	plainOpens    int
	plainResumes  int
	resumeErr     error
	lastSource    events.Source
	meta          interface {
		ListSessions(resource.SessionQuery) (resource.SessionPage, error)
	}
}

func (d *typedSessionDriver) Outputs() *runtimefixture.Outputs { return d.pipe }
func (*typedSessionDriver) Start(context.Context) (agent.Capabilities, error) {
	return agent.Capabilities{}, nil
}

func (d *typedSessionDriver) OpenSession(_ context.Context, _ runtime.Address, spec runtime.SessionSpec) (runtime.SessionInfo, error) {
	d.mu.Lock()
	d.plainOpens++
	d.mu.Unlock()
	return d.nativeSession(spec), nil
}

func (*typedSessionDriver) ValidateInitialInput(input runtime.Input) error {
	_, err := runtime.CopyInput(input)
	return err
}

func (d *typedSessionDriver) OpenSessionWithInput(_ context.Context, _ runtime.Address, spec runtime.SessionSpec, input runtime.Input) (runtime.SessionInfo, error) {
	copied, err := runtime.CopyInput(input)
	if err != nil {
		return runtime.SessionInfo{}, err
	}
	d.mu.Lock()
	d.openInputs = append(d.openInputs, copied)
	d.mu.Unlock()
	session := d.nativeSession(spec)
	session.InitialInputReceipt = &runtime.InputReceipt{
		Submission: "typed-create",
		Acceptance: runtime.Acceptance{Sent: runtime.Bool(true)},
	}
	return session, nil
}

func (d *typedSessionDriver) ResumeSession(_ context.Context, id string, _ runtime.Address, spec runtime.SessionSpec) (runtime.SessionInfo, error) {
	d.mu.Lock()
	d.plainResumes++
	d.resumePrompts = append(d.resumePrompts, spec.SystemPrompt)
	err := d.resumeErr
	d.mu.Unlock()
	if err != nil {
		return runtime.SessionInfo{}, err
	}
	session := d.nativeSession(spec)
	session.SessionID = id
	return session, nil
}

func (d *typedSessionDriver) nativeSession(spec runtime.SessionSpec) runtime.SessionInfo {
	source := events.NewSource()
	d.mu.Lock()
	d.next++
	id := fmt.Sprintf("typed/%d ?#", d.next)
	d.lastSource = source
	d.mu.Unlock()
	return runtime.SessionInfo{
		SessionID:      id,
		Capabilities:   agent.Capabilities{},
		EffectiveTools: agent.EffectiveTools{Elicitation: spec.SDKOpenOptions().Tools.ElicitationEnabled()},
		Source:         source,
	}
}

func (*typedSessionDriver) Replay(context.Context, string, runtime.Address, runtime.SessionSpec, string) error {
	return nil
}
func (*typedSessionDriver) CancelHistoryLoad(context.Context, string, string) error { return nil }
func (d *typedSessionDriver) SendPrompt(_ context.Context, nativeID string, input runtime.Input) (runtime.InputReceipt, error) {
	page, err := d.meta.ListSessions(resource.SessionQuery{Archive: resource.SessionArchiveAll})
	if err != nil {
		return runtime.InputReceipt{}, err
	}
	var committed resource.Session
	for _, session := range page.Items {
		if session.Status.NativeID == nativeID {
			committed = session
			break
		}
	}
	if committed.Metadata.UID == "" {
		return runtime.InputReceipt{}, errors.New("input dispatched before committing Session identity")
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	d.resumeInputs = append(d.resumeInputs, input)
	d.promptTargets = append(d.promptTargets, committed)
	switch input.Content[0].Text.Text {
	case "rejected":
		return runtime.InputReceipt{Result: agent.InputNotApplied, Acceptance: runtime.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(false)}}, &runtime.OperationError{Code: "native_rejected", Reason: "refused", Message: "Rejected"}
	case "timeout":
		return runtime.InputReceipt{Submission: "uncertain", Acceptance: runtime.Acceptance{Sent: runtime.Bool(true)}}, &runtime.OperationError{Code: "outcome_unknown", Reason: "timeout", Message: "Timed out"}
	case "missing":
		return runtime.InputReceipt{}, nil
	}
	return runtime.InputReceipt{Submission: "typed-resume", Result: agent.InputApplied, Acceptance: runtime.Acceptance{Sent: runtime.Bool(true)}}, nil
}

func (*typedSessionDriver) Cancel(context.Context, string) (runtime.CancelReceipt, error) {
	return runtime.CancelReceipt{Result: "noActiveWork"}, nil
}

func (*typedSessionDriver) AnswerInteraction(context.Context, string, string, any) (runtime.Acceptance, error) {
	return runtime.Acceptance{}, errors.New("unexpected answer")
}
func (*typedSessionDriver) CloseSession(context.Context, string) error { return nil }
func (d *typedSessionDriver) Stop(context.Context) error {
	d.pipe.End(nil)
	return nil
}

type typedSessionFactory struct{ driver *typedSessionDriver }

func (typedSessionFactory) Validate(runtime.Config) error { return nil }

func (f typedSessionFactory) ValidateInitialInput(input runtime.Input) error {
	return f.driver.ValidateInitialInput(input)
}

func (f typedSessionFactory) New(string, runtime.Config) (runtime.Core, error) {
	return runtimefixture.New(f.driver), nil
}

func newTypedSessionServer(t *testing.T) (*httptest.Server, *typedSessionDriver, *massdtest.FileStores) {
	t.Helper()
	svc, driver, st := newTypedSessionService(t)
	endpoint, err := transport.New(svc, withTestWriteTimeout(transport.Options{Token: "test-token"}))
	require.NoError(t, err)
	httpServer := httptest.NewServer(endpoint)
	t.Cleanup(func() {
		endpoint.Shutdown()
		httpServer.Close()
	})
	return httpServer, driver, st
}

func newTypedSessionService(t *testing.T) (*service.Service, *typedSessionDriver, *massdtest.FileStores) {
	t.Helper()
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	driver := &typedSessionDriver{pipe: runtimefixture.NewOutputs(32), meta: st.Meta}
	svc := service.NewWithOptions(
		st.Meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{
			"fixture": typedSessionFactory{driver: driver},
		}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	_, err = svc.CreateRuntime(resource.Runtime{
		Metadata: resource.Metadata{Name: "agent"},
		Spec:     resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}},
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
		require.NoError(t, st.Close())
	})
	return svc, driver, st
}

func TestClientSessionAnnotations(t *testing.T) {
	server, _, _ := newTypedSessionServer(t)
	wsClient := newTestClient(t, websocketURL(server), "test-token")
	t.Cleanup(func() { _ = wsClient.Close() })
	ctx := t.Context()
	titleKey := resource.SessionTitleAnnotation
	request := resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "one", Annotations: map[string]string{titleKey: "原 标题", "keep": "value"}, Labels: map[string]string{"app": "demo"}},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/work"}},
	}
	var created resource.Session
	require.NoError(t, wsClient.CreateSession(ctx, request, &created))
	require.Equal(t, request.Metadata.Annotations, created.Metadata.Annotations)
	require.Equal(t, request.Metadata.Labels, created.Metadata.Labels)

	initial := runtime.Input{Content: []events.ContentBlock{events.Text("explicit initial input")}}
	request.Metadata.Name = "two"
	var withInput resource.SessionCreated
	require.NoError(t, wsClient.CreateSessionWithInput(ctx, resource.SessionCreateInput{
		Metadata: request.Metadata, Spec: request.Spec, InitialInput: new(initial.WithID()),
	}, &withInput))
	require.Equal(t, request.Metadata.Annotations, withInput.Metadata.Annotations)
	require.Equal(t, request.Metadata.Labels, withInput.Metadata.Labels)
	require.Equal(t, "typed-resume", withInput.InitialInputReceipt.Submission)

	var read resource.Session
	require.NoError(t, wsClient.GetSession(ctx, resource.SessionRef{SessionID: created.Status.SessionID}, &read))
	require.Equal(t, request.Metadata.Annotations, read.Metadata.Annotations)
	require.Equal(t, request.Metadata.Labels, read.Metadata.Labels)
}

func clientTestSessionID(nativeID string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(nativeID)).String()
}

func setClientFixtureOwner(t *testing.T, stores *massdtest.FileStores) resource.SessionRecovery {
	t.Helper()
	owner, err := stores.Meta.GetRuntime("agent")
	require.NoError(t, err)
	return resource.SessionRecovery{RuntimeUID: owner.Metadata.UID}
}

func TestClientResumeOutcomeEvidence(t *testing.T) {
	server, driver, st := newTypedSessionServer(t)
	ws := newTestClient(t, websocketURL(server), "test-token")
	t.Cleanup(func() { _ = ws.Close() })
	for _, tc := range []struct {
		name, code, reason string
		input              bool
		failure            error
	}{
		{name: "missing", code: "conflict", reason: runtime.ResumeReasonRecoveryMaterialMissing, failure: errors.Join(runtime.ErrResourcesReleased, runtime.ErrRecoveryMaterialMissing)},
		{name: "capacity", code: "conflict", reason: runtime.ResumeReasonCapacity, failure: errors.Join(runtime.ErrResourcesReleased, runtime.ErrResumeCapacity)},
		{name: "runtime", code: "conflict", reason: runtime.ResumeReasonRuntimeUnavailable, failure: errors.Join(runtime.ErrResourcesReleased, runtime.ErrResumeUnavailable)},
		{
			name: "unconfirmed-restore", code: "outcome_unknown", reason: "operation_unconfirmed", input: true,
			failure: errors.Join(runtime.ErrResourcesReleased, runtime.ErrRecoveryMaterialMissing, &runtime.OperationError{
				Code: "outcome_unknown", Reason: "operation_unconfirmed", Message: "Session restore was not verified",
			}),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := st.Meta.CreateSession(resource.Session{
				Metadata: resource.Metadata{Namespace: "demo", Name: tc.name},
				Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/work"}},
				Status:   resource.SessionStatus{State: events.Unknown, SessionID: clientTestSessionID(tc.name), NativeID: tc.name},
				Recovery: setClientFixtureOwner(t, st),
			})
			require.NoError(t, err)
			driver.mu.Lock()
			driver.resumeErr = tc.failure
			driver.mu.Unlock()
			ref := resource.SessionRef{SessionID: clientTestSessionID(tc.name)}
			var result resource.SessionTransition
			if tc.input {
				input := runtime.Input{Content: []events.ContentBlock{events.Text("new input")}}
				err = ws.ResumeSessionWithOptions(t.Context(), ref, resource.SessionResume{Prompt: new(input.WithID())}, &result)
			} else {
				err = ws.ResumeSession(t.Context(), ref, &result.Session)
			}
			var public *runtime.OperationError
			require.ErrorAs(t, err, &public)
			require.Equal(t, tc.code, public.Code)
			require.Equal(t, tc.reason, public.Reason)
			require.Nil(t, result.PromptReceipt)
		})
	}
}

func TestClientSessionLifecycleAndHistory(t *testing.T) {
	httpServer, driver, st := newTypedSessionServer(t)
	wsClient := newTestClient(t, websocketURL(httpServer), "test-token")
	t.Cleanup(func() { _ = wsClient.Close() })

	initial := runtime.Input{Content: []events.ContentBlock{events.Text("create input")}}
	var created resource.SessionCreated
	require.NoError(t, wsClient.CreateSessionWithInput(t.Context(), resource.SessionCreateInput{
		Metadata:     resource.Metadata{Namespace: "demo", Name: "one"},
		Spec:         resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/work"}},
		InitialInput: new(initial.WithID()),
	}, &created))
	require.NotNil(t, created.InitialInputReceipt)
	require.Equal(t, "typed-resume", created.InitialInputReceipt.Submission)
	require.Equal(t, runtime.Bool(true), created.InitialInputReceipt.Acceptance.Sent)
	driver.mu.Lock()
	require.Empty(t, driver.openInputs)
	require.Len(t, driver.resumeInputs, 1)
	require.Equal(t, created.Status.SessionID, driver.promptTargets[0].Status.SessionID)
	require.Equal(t, created.Metadata.UID, driver.promptTargets[0].Metadata.UID)
	require.Equal(t, created.InitialInputReceipt.InputID, driver.resumeInputs[0].InputID)
	require.NotEmpty(t, created.InitialInputReceipt.InputID)
	require.Equal(t, agent.UserInputPurposeUser, driver.resumeInputs[0].Purpose)
	require.Equal(t, initial.Content, driver.resumeInputs[0].Content)
	driver.mu.Unlock()

	var byID resource.Session
	require.NoError(t, wsClient.GetSession(t.Context(), resource.SessionRef{SessionID: created.Status.SessionID}, &byID))
	require.Equal(t, created.Session, byID)
	var byName resource.Session
	require.NoError(t, wsClient.GetSession(t.Context(), resource.SessionRef{Namespace: "demo", Name: "one"}, &byName))
	require.Equal(t, created.Session, byName)

	var second resource.Session
	require.NoError(t, wsClient.CreateSession(t.Context(), resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "two"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/work"}},
	}, &second))
	require.Equal(t, events.Unknown, second.Status.State)
	driver.mu.Lock()
	require.Equal(t, 2, driver.plainOpens)
	driver.mu.Unlock()

	var firstPage resource.SessionPage
	require.NoError(t, wsClient.ListSessions(t.Context(), resource.SessionQuery{Namespace: "demo", Limit: 1}, &firstPage))
	require.Len(t, firstPage.Items, 1)
	require.NotEmpty(t, firstPage.Next)
	var secondPage resource.SessionPage
	require.NoError(t, wsClient.ListSessions(t.Context(), resource.SessionQuery{
		Namespace: "demo", After: firstPage.Next, Limit: 1,
	}, &secondPage))
	require.Len(t, secondPage.Items, 1)
	require.NotEqual(t, firstPage.Items[0].Status.SessionID, secondPage.Items[0].Status.SessionID)

	nameRef := resource.SessionRef{Namespace: "demo", Name: "one"}
	idRef := resource.SessionRef{SessionID: created.Status.SessionID}
	var archived resource.Session
	require.NoError(t, wsClient.ArchiveSession(t.Context(), nameRef, &archived))
	require.True(t, archived.Spec.Archived)
	var again resource.Session
	require.NoError(t, wsClient.ArchiveSession(t.Context(), idRef, &again))
	require.Equal(t, archived, again)
	var archivePage resource.SessionPage
	require.NoError(t, wsClient.ListSessions(t.Context(), resource.SessionQuery{Archive: resource.SessionArchiveOnly}, &archivePage))
	require.Equal(t, []resource.Session{archived}, archivePage.Items)
	require.NoError(t, wsClient.ListSessions(t.Context(), resource.SessionQuery{Archive: resource.SessionArchiveAll}, &archivePage))
	require.Equal(t, []resource.Session{archived, second}, archivePage.Items)
	archivePage = resource.SessionPage{}
	require.NoError(t, wsClient.ListSessions(t.Context(), resource.SessionQuery{}, &archivePage))
	require.Equal(t, []resource.Session{second}, archivePage.Items)
	var unarchived resource.Session
	require.NoError(t, wsClient.UnarchiveSession(t.Context(), idRef, &unarchived))
	require.False(t, unarchived.Spec.Archived)
	require.NoError(t, wsClient.UnarchiveSession(t.Context(), nameRef, &again))
	require.Equal(t, unarchived, again)

	var closed resource.Session
	require.NoError(t, wsClient.CloseSessionWithPrecondition(
		t.Context(), resource.SessionRef{Namespace: "demo", Name: "one"}, unarchived.Metadata.ResourceVersion, &closed,
	))
	require.Equal(t, events.SessionState("offline"), closed.Status.State)

	originalInput := initial
	originalInput.InputID = created.InitialInputReceipt.InputID
	for _, different := range []bool{false, true} {
		input := originalInput
		if different {
			input.Content = []events.ContentBlock{events.Text("different")}
		}
		var checked resource.SessionTransition
		require.NoError(t, wsClient.ResumeSessionWithOptions(t.Context(), idRef, resource.SessionResume{Prompt: &input}, &checked))
		require.Equal(t, closed, checked.Session)
		if different {
			require.NotNil(t, checked.PromptError)
			require.Equal(t, "input_identity_conflict", checked.PromptError.Reason)
		} else {
			require.Nil(t, checked.PromptError)
			require.Equal(t, created.InitialInputReceipt, checked.PromptReceipt)
		}
	}
	driver.mu.Lock()
	require.Zero(t, driver.plainResumes)
	require.Len(t, driver.resumeInputs, 1)
	driver.mu.Unlock()

	resumeInput := runtime.Input{Content: []events.ContentBlock{events.Text("resume input")}}
	var resumed resource.SessionTransition
	require.NoError(t, wsClient.ResumeSessionWithOptions(t.Context(), resource.SessionRef{SessionID: created.Status.SessionID}, resource.SessionResume{Prompt: new(resumeInput.WithID())}, &resumed))
	require.Equal(t, created.Status.SessionID, resumed.Status.SessionID)
	require.NotNil(t, resumed.PromptReceipt)
	require.Equal(t, "typed-resume", resumed.PromptReceipt.Submission)
	driver.mu.Lock()
	require.Len(t, driver.resumeInputs, 2)
	require.Equal(t, resumed.PromptReceipt.InputID, driver.resumeInputs[1].InputID)
	require.NotEmpty(t, resumed.PromptReceipt.InputID)
	require.Equal(t, agent.UserInputPurposeUser, driver.resumeInputs[1].Purpose)
	require.Equal(t, resumeInput.Content, driver.resumeInputs[1].Content)
	driver.mu.Unlock()

	event, err := events.NewEvent(events.EventBase{
		EventID: uuid.NewString(), Namespace: "demo", SessionName: "one", SessionID: created.Status.SessionID,
		ItemID: "stored", Time: time.Now().UTC(), Meta: map[string]any{"large": json.Number("9007199254740993")},
	}, events.AgentMessage{MessageID: "stored", Content: []events.ContentBlock{events.Text("stored")}}, events.NewSource())
	require.NoError(t, err)
	_, err = st.Events.Append(created.Status.SessionID, []events.SessionEvent{event})
	require.NoError(t, err)

	// A successful Append confirms WAL durability, not SQLite visibility.
	// Wait using the client so the subsequent assertions still cover the
	// public history result, including its precise snapshot watermark.
	awaitHistory := func(ref resource.SessionRef, q store.HistoryQuery, lastID string) store.HistoryPage {
		t.Helper()
		return fixture.AwaitHistory(t, lastID, func(page *store.HistoryPage) error {
			return wsClient.History(t.Context(), ref, q, page)
		})
	}
	history := awaitHistory(idRef, store.HistoryQuery{
		Types: []string{"agent.message"}, Limit: 1,
	}, event.EventID)
	require.Len(t, history.Events, 1)
	require.Equal(t, event.EventID, history.Events[0].EventID)
	require.Equal(t, json.Number("9007199254740993"), history.Events[0].Meta["large"])
	require.Empty(t, history.ResumeAfter)

	var latest store.HistoryPage
	require.NoError(t, wsClient.History(t.Context(), nameRef, store.HistoryQuery{Order: store.HistoryOrderDesc}, &latest))
	require.Len(t, latest.Events, 1)
	require.Equal(t, event.EventID, latest.Events[0].EventID)
	require.NotEmpty(t, latest.ResumeAfter)

	nextEvent := event
	nextEvent.EventID = uuid.NewString()
	nextEvent.ItemID = "next"
	_, err = st.Events.Append(created.Status.SessionID, []events.SessionEvent{nextEvent})
	require.NoError(t, err)
	catchUp := awaitHistory(idRef, store.HistoryQuery{
		Order: store.HistoryOrderAsc, After: latest.ResumeAfter,
	}, nextEvent.EventID)
	require.Len(t, catchUp.Events, 1)
	require.Equal(t, nextEvent.EventID, catchUp.Events[0].EventID)
	require.NotEmpty(t, catchUp.ResumeAfter)

	var accepted resource.SessionLoadAccepted
	require.NoError(t, wsClient.LoadSession(t.Context(), resource.SessionLoad{
		Metadata:   resource.Metadata{Namespace: "demo", Name: "loaded"},
		RuntimeRef: "agent",
		Cwd:        "/work",
		SessionID:  "native/load ?#",
		Tools:      &runtime.ToolOptions{},
	}, &accepted))
	require.NotEmpty(t, accepted.LoadID)
	require.Equal(t, events.SessionState("opening"), accepted.Session.Status.State)
	require.NotNil(t, accepted.Session.Status.HistoryLoad)
	require.Equal(t, "accepted", accepted.Session.Status.HistoryLoad.Phase)

	var canceled resource.HistoryLoadStatus
	require.NoError(t, wsClient.CancelHistoryLoad(t.Context(), resource.SessionRef{SessionID: accepted.Session.Status.SessionID}, accepted.LoadID, &canceled))
	require.Equal(t, "canceled", canceled.Phase)

	var plainResumed resource.Session
	require.NoError(t, wsClient.CloseSession(t.Context(), resource.SessionRef{SessionID: created.Status.SessionID}, &closed))
	require.NoError(t, wsClient.ResumeSession(t.Context(), resource.SessionRef{SessionID: created.Status.SessionID}, &plainResumed))
	require.Equal(t, created.Status.SessionID, plainResumed.Status.SessionID)
	driver.mu.Lock()
	require.Equal(t, 2, driver.plainResumes)
	driver.mu.Unlock()
}

func TestClientSessionValidatesReferencesAndBusinessErrors(t *testing.T) {
	httpServer, _, _ := newTypedSessionServer(t)
	wsClient := newTestClient(t, websocketURL(httpServer), "test-token")
	t.Cleanup(func() { _ = wsClient.Close() })

	for _, ref := range []resource.SessionRef{
		{},
		{SessionID: "id", Namespace: "demo"},
		{SessionID: "id", Name: "name"},
		{Namespace: "demo"},
		{Name: "name"},
		{Namespace: "../bad", Name: "name"},
	} {
		err := wsClient.GetSession(t.Context(), ref, nil)
		require.Error(t, err)
	}
	require.Error(t, wsClient.ListSessions(t.Context(), resource.SessionQuery{Limit: -1}, nil))
	require.Error(t, wsClient.History(t.Context(), resource.SessionRef{SessionID: "id"}, store.HistoryQuery{Types: []string{}}, nil))
	require.Error(t, wsClient.CancelHistoryLoad(t.Context(), resource.SessionRef{SessionID: "id"}, "", nil))
	require.Error(t, wsClient.LoadSession(t.Context(), resource.SessionLoad{SessionID: "."}, nil))

	err := wsClient.GetSession(t.Context(), resource.SessionRef{SessionID: "missing"}, nil)
	var operation *runtime.OperationError
	require.ErrorAs(t, err, &operation)
	require.Equal(t, "not_found", operation.Code)
	require.Equal(t, "resource_not_found", operation.Reason)
	require.NotEmpty(t, operation.Message)
}

func TestResumeSystemPromptChangesOnlyOneAttachment(t *testing.T) {
	server, driver, _ := newTypedSessionServer(t)
	c := newTestClient(t, websocketURL(server), "test-token")
	t.Cleanup(func() { _ = c.Close() })
	ctx := t.Context()
	var session resource.Session
	require.NoError(t, c.CreateSession(ctx, resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "resume-prompt"},
		Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{
			Cwd: "/work", SystemPrompt: "saved instruction",
		}},
	}, &session))
	ref := resource.SessionRef{SessionID: session.Status.SessionID}
	input := runtime.Input{InputID: uuid.NewString(), Purpose: agent.UserInputPurposeUser, Content: []events.ContentBlock{events.Text("new input")}}
	for index, prompt := range []*string{new("one-time instruction"), new(""), nil} {
		require.NoError(t, c.CloseSession(ctx, ref, nil))
		var initial *runtime.Input
		if index == 0 {
			initial = &input
		}
		var resumed resource.SessionTransition
		require.NoError(t, c.ResumeSessionWithOptions(ctx, ref, resource.SessionResume{
			SystemPrompt: prompt, Prompt: initial,
		}, &resumed))
		require.Equal(t, ref.SessionID, resumed.Status.SessionID)
		require.Equal(t, session.Spec, resumed.Spec)
		require.Equal(t, index == 0, resumed.PromptReceipt != nil)
		var stored resource.Session
		require.NoError(t, c.GetSession(ctx, ref, &stored))
		require.Equal(t, session.Spec, stored.Spec)
	}
	driver.mu.Lock()
	defer driver.mu.Unlock()
	require.Equal(t, []string{"one-time instruction", "", "saved instruction"}, driver.resumePrompts)
	require.Equal(t, []runtime.Input{input}, driver.resumeInputs)
}

func (d *typedSessionDriver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	if request.ResumeID == "" && request.InitialInput != nil {
		return d.OpenSessionWithInput(ctx, address, request.Spec, *request.InitialInput)
	}
	if request.ResumeID != "" && request.InitialInput != nil {
		return runtime.SessionInfo{}, errors.New("resume dispatched input before commit")
	}
	if request.ResumeID == "" {
		return d.OpenSession(ctx, address, request.Spec)
	}
	return d.ResumeSession(ctx, request.ResumeID, address, request.Spec)
}

func TestClientResumeInputResults(t *testing.T) {
	server, driver, st := newTypedSessionServer(t)
	ws := newTestClient(t, websocketURL(server), "test-token")
	t.Cleanup(func() { _ = ws.Close() })
	ref := resource.SessionRef{SessionID: clientTestSessionID("resume-results")}
	_, err := st.Meta.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "results"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/work"}},
		Status:   resource.SessionStatus{State: "offline", SessionID: ref.SessionID, NativeID: "resume-results"},
		Recovery: setClientFixtureOwner(t, st),
	})
	require.NoError(t, err)
	var result resource.SessionTransition
	mixed := resource.SessionResume{Prompt: &runtime.Input{Content: []events.ContentBlock{events.Text("invalid")}}, CredentialRotation: &resource.CredentialRotation{}}
	require.Error(t, ws.ResumeSessionWithOptions(t.Context(), ref, mixed, &result))
	require.Error(t, ws.ResumeSessionWithOptions(t.Context(), ref, resource.SessionResume{Prompt: mixed.Prompt}, nil))
	for _, tc := range []struct{ text, reason string }{{"rejected", "refused"}, {"success", ""}, {"missing", "resume_input_unverified"}, {"timeout", "timeout"}} {
		input := runtime.Input{Content: []events.ContentBlock{events.Text(tc.text)}}
		require.NoError(t, ws.ResumeSessionWithOptions(t.Context(), ref, resource.SessionResume{Prompt: new(input.WithID())}, &result))
		require.Equal(t, ref.SessionID, result.Status.SessionID)
		if tc.reason == "" {
			require.Nil(t, result.PromptError)
			require.Equal(t, "typed-resume", result.PromptReceipt.Submission)
		} else {
			require.NotNil(t, result.PromptError)
			require.Equal(t, tc.reason, result.PromptError.Reason)
		}
		switch tc.text {
		case "timeout":
			require.Equal(t, "uncertain", result.PromptReceipt.Submission)
			require.Nil(t, result.PromptReceipt.Acceptance.NativeAccepted)
		case "rejected":
			require.Equal(t, runtime.Bool(false), result.PromptReceipt.Acceptance.NativeAccepted)
		}
		require.NoError(t, ws.ResumeSessionWithOptions(t.Context(), ref, resource.SessionResume{}, &result))
		require.Nil(t, result.PromptReceipt)
		require.Nil(t, result.PromptError)
	}
	driver.mu.Lock()
	defer driver.mu.Unlock()
	require.Equal(t, 1, driver.plainResumes)
	require.Len(t, driver.resumeInputs, 4)
}

func TestClientHandoffInputRequiresResultEvidence(t *testing.T) {
	for _, test := range []struct {
		name    string
		fields  string
		noInput bool
		reason  string
		legacy  bool
	}{
		{name: "missing", reason: "handoff_input_unverified"},
		{name: "pending", fields: `,"promptReceipt":{"inputId":"continue","acceptance":{"sent":true}}`, reason: "handoff_input_unverified"},
		{name: "wrong-id", fields: `,"promptReceipt":{"inputId":"different","result":"applied","submission":"target-user","acceptance":{"sent":true}}`, reason: "handoff_input_unverified"},
		{name: "explicit", fields: `,"promptError":{"code":"conflict","reason":"input_not_sent","message":"Not sent"}`, reason: "input_not_sent"},
		{name: "applied", fields: `,"promptReceipt":{"inputId":"continue","result":"applied","submission":"target-user","acceptance":{"sent":true}}`},
		{name: "no-input", noInput: true},
		{name: "legacy-result", legacy: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := newFakeWebSocketServer(t, func(conn *websocket.Conn) {
				snapshot := `{"session":{"status":{"sessionId":"same-session"}}` + test.fields + `}`
				if test.legacy {
					snapshot = `{"status":{"sessionId":"same-session"}}`
				}
				for _, result := range []string{
					`{"protocolVersion":"` + rpcwire.Version + `","serverInfo":{"name":"` + rpcwire.ServerName + `","version":"test"}}`,
					snapshot,
				} {
					var request struct{ ID json.RawMessage }
					if conn.ReadJSON(&request) != nil {
						return
					}
					message := `{"jsonrpc":"2.0","id":` + string(request.ID) + `,"result":` + result + `}`
					if conn.WriteMessage(websocket.TextMessage, []byte(message)) != nil {
						return
					}
				}
			})
			ws := newTestClient(t, websocketURL(server), "")
			t.Cleanup(func() { _ = ws.Close() })
			options := resource.SessionHandoff{Target: resource.SessionHandoffTarget{RuntimeRef: "target"}}
			if !test.noInput {
				options.Prompt = &runtime.Input{InputID: "continue", Content: []events.ContentBlock{events.Text("Continue")}}
			}
			var result resource.SessionTransition
			err := ws.HandoffSession(t.Context(), resource.SessionRef{SessionID: "same-session"}, options, &result)
			if test.legacy {
				var failure *runtime.OperationError
				require.ErrorAs(t, err, &failure)
				require.Equal(t, "outcome_unknown", failure.Code)
				require.Empty(t, result.Status.SessionID)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "same-session", result.Status.SessionID)
			if test.reason == "" {
				require.Nil(t, result.PromptError)
			} else {
				require.NotNil(t, result.PromptError)
				require.Equal(t, test.reason, result.PromptError.Reason)
			}
		})
	}
}

func TestClientSessionLastWorkStateReadback(t *testing.T) {
	server, _, st := newTypedSessionServer(t)
	ws := newTestClient(t, websocketURL(server), "test-token")
	t.Cleanup(func() { _ = ws.Close() })

	seeds := []struct {
		name          string
		sessionID     string
		state         events.SessionState
		lastWorkState events.SessionState
	}{
		{name: "running-unknown", sessionID: "id-running", state: events.Unknown, lastWorkState: events.Running},
		{name: "action-offline", sessionID: "id-action", state: "offline", lastWorkState: events.RequiresAction},
		{name: "clean-offline", sessionID: "id-clean", state: "offline", lastWorkState: ""},
	}
	for _, seed := range seeds {
		_, err := st.Meta.CreateSession(resource.Session{
			Metadata: resource.Metadata{Namespace: "demo", Name: seed.name},
			Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/work"}},
			Status:   resource.SessionStatus{SessionID: clientTestSessionID(seed.sessionID), NativeID: seed.sessionID, State: seed.state, LastWorkState: seed.lastWorkState},
		})
		require.NoError(t, err)
	}

	var page resource.SessionPage
	require.NoError(t, ws.ListSessions(t.Context(), resource.SessionQuery{Namespace: "demo"}, &page))
	require.Len(t, page.Items, len(seeds))
	listed := make(map[string]events.SessionState, len(page.Items))
	for _, item := range page.Items {
		listed[item.Status.SessionID] = item.Status.LastWorkState
	}

	for _, seed := range seeds {
		var byID resource.Session
		require.NoError(t, ws.GetSession(t.Context(), resource.SessionRef{SessionID: clientTestSessionID(seed.sessionID)}, &byID))
		require.Equal(t, seed.lastWorkState, byID.Status.LastWorkState)

		var byName resource.Session
		require.NoError(t, ws.GetSession(t.Context(), resource.SessionRef{Namespace: "demo", Name: seed.name}, &byName))
		require.Equal(t, seed.lastWorkState, byName.Status.LastWorkState)

		require.Equal(t, seed.lastWorkState, listed[clientTestSessionID(seed.sessionID)])
	}

	var created resource.Session
	require.NoError(t, ws.CreateSession(t.Context(), resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "fresh"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/work"}},
	}, &created))
	require.Empty(t, created.Status.LastWorkState)
}

func TestClientSessionLastWorkStateReuseClearsOmittedFields(t *testing.T) {
	runningID, cleanID := clientTestSessionID("id-running"), clientTestSessionID("id-clean")
	t.Run("get-reused-session-after-resume", func(t *testing.T) {
		server, driver, st := newTypedSessionServer(t)
		ws := newTestClient(t, websocketURL(server), "test-token")
		t.Cleanup(func() { _ = ws.Close() })

		ref := resource.SessionRef{SessionID: runningID}
		_, err := st.Meta.CreateSession(resource.Session{
			Metadata: resource.Metadata{Namespace: "demo", Name: "a-running", Annotations: map[string]string{"note": "initial"}},
			Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/work"}},
			Status:   resource.SessionStatus{SessionID: ref.SessionID, NativeID: "id-running", State: events.Unknown, LastWorkState: events.Running, Reason: "state_unconfirmed_after_restart"},
			Recovery: setClientFixtureOwner(t, st),
		})
		require.NoError(t, err)

		var found resource.Session
		require.NoError(t, ws.GetSession(t.Context(), ref, &found))
		require.Equal(t, events.Running, found.Status.LastWorkState)
		require.Equal(t, "state_unconfirmed_after_restart", found.Status.Reason)

		var resumed resource.Session
		require.NoError(t, ws.ResumeSession(t.Context(), ref, &resumed))
		driver.mu.Lock()
		source := driver.lastSource
		driver.mu.Unlock()
		event, err := events.NewEvent(events.EventBase{
			EventID:     uuid.NewString(),
			Namespace:   "demo",
			SessionName: "a-running",
			SessionID:   resumed.Status.NativeID,
			Time:        time.Now().UTC(),
		}, events.StateUpdate{State: events.Idle}, source)
		require.NoError(t, err)
		require.NoError(t, driver.pipe.Send(t.Context(), event))

		require.Eventually(t, func() bool {
			var probe resource.Session
			return ws.GetSession(t.Context(), ref, &probe) == nil &&
				probe.Status.State == events.Idle && probe.Status.LastWorkState == ""
		}, 3*time.Second, 5*time.Millisecond)

		require.NoError(t, ws.GetSession(t.Context(), ref, &found))
		require.Equal(t, events.Idle, found.Status.State)
		require.Empty(t, found.Status.LastWorkState)
		require.Empty(t, found.Status.Reason)
	})

	t.Run("get-reused-session-across-sessions-and-error-path", func(t *testing.T) {
		server, _, st := newTypedSessionServer(t)
		ws := newTestClient(t, websocketURL(server), "test-token")
		t.Cleanup(func() { _ = ws.Close() })

		_, err := st.Meta.CreateSession(resource.Session{
			Metadata: resource.Metadata{Namespace: "demo", Name: "a-running", Annotations: map[string]string{"note": "stale"}},
			Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/work"}},
			Status:   resource.SessionStatus{SessionID: runningID, NativeID: "id-running", State: events.Unknown, LastWorkState: events.Running, Reason: "state_unconfirmed_after_restart"},
		})
		require.NoError(t, err)
		_, err = st.Meta.CreateSession(resource.Session{
			Metadata: resource.Metadata{Namespace: "demo", Name: "b-clean"},
			Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/work"}},
			Status:   resource.SessionStatus{SessionID: cleanID, NativeID: "id-clean", State: "offline"},
		})
		require.NoError(t, err)

		var found resource.Session
		require.NoError(t, ws.GetSession(t.Context(), resource.SessionRef{SessionID: runningID}, &found))
		require.Equal(t, events.Running, found.Status.LastWorkState)
		require.NotEmpty(t, found.Status.Reason)
		require.Equal(t, "stale", found.Metadata.Annotations["note"])

		err = ws.GetSession(t.Context(), resource.SessionRef{SessionID: "missing"}, &found)
		var operation *runtime.OperationError
		require.ErrorAs(t, err, &operation)
		require.Equal(t, "not_found", operation.Code)
		require.Equal(t, runningID, found.Status.SessionID)
		require.Equal(t, events.Running, found.Status.LastWorkState)

		require.NoError(t, ws.GetSession(t.Context(), resource.SessionRef{SessionID: cleanID}, &found))
		require.Equal(t, cleanID, found.Status.SessionID)
		require.Empty(t, found.Status.LastWorkState)
		require.Empty(t, found.Status.Reason)
		require.Nil(t, found.Metadata.Annotations)
	})

	t.Run("list-reused-session-page", func(t *testing.T) {
		server, _, st := newTypedSessionServer(t)
		ws := newTestClient(t, websocketURL(server), "test-token")
		t.Cleanup(func() { _ = ws.Close() })

		_, err := st.Meta.CreateSession(resource.Session{
			Metadata: resource.Metadata{Namespace: "demo", Name: "a-running"},
			Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/work"}},
			Status:   resource.SessionStatus{SessionID: runningID, NativeID: "id-running", State: events.Unknown, LastWorkState: events.Running, Reason: "state_unconfirmed_after_restart"},
		})
		require.NoError(t, err)
		_, err = st.Meta.CreateSession(resource.Session{
			Metadata: resource.Metadata{Namespace: "demo", Name: "b-clean"},
			Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/work"}},
			Status:   resource.SessionStatus{SessionID: cleanID, NativeID: "id-clean", State: "offline"},
		})
		require.NoError(t, err)

		var page resource.SessionPage
		require.NoError(t, ws.ListSessions(t.Context(), resource.SessionQuery{Namespace: "demo", Limit: 1}, &page))
		require.Len(t, page.Items, 1)
		require.Equal(t, "a-running", page.Items[0].Metadata.Name)
		require.Equal(t, events.Running, page.Items[0].Status.LastWorkState)
		require.NotEmpty(t, page.Next)

		require.NoError(t, ws.ListSessions(t.Context(), resource.SessionQuery{Namespace: "demo", After: page.Next, Limit: 1}, &page))
		require.Len(t, page.Items, 1)
		require.Equal(t, "b-clean", page.Items[0].Metadata.Name)
		require.Empty(t, page.Items[0].Status.LastWorkState)
		require.Empty(t, page.Items[0].Status.Reason)
		require.Empty(t, page.Next)

		require.NoError(t, ws.ListSessions(t.Context(), resource.SessionQuery{Namespace: "demo", State: events.Running}, &page))
		require.Empty(t, page.Items)
		require.Empty(t, page.Next)
	})

	t.Run("get-decode-error-preserves-reused-session", func(t *testing.T) {
		server := newFakeWebSocketServer(t, func(conn *websocket.Conn) {
			replies := []string{
				`{"protocolVersion":"` + rpcwire.Version + `","serverInfo":{"name":"` + rpcwire.ServerName + `","version":"test"}}`,
				`{"metadata":{"namespace":"demo","name":"a-running"},"spec":{"runtimeRef":"agent","cwd":"/work"},"status":{"sessionId":"id-running","state":"unknown","lastWorkState":"running"}}`,
				`{"metadata":{"namespace":"demo","name":"other"},"status":{"sessionId":"id-other","state":123}}`,
			}
			for _, result := range replies {
				var request struct {
					ID json.RawMessage `json:"id"`
				}
				if conn.ReadJSON(&request) != nil {
					return
				}
				message := `{"jsonrpc":"2.0","id":` + string(request.ID) + `,"result":` + result + `}`
				if conn.WriteMessage(websocket.TextMessage, []byte(message)) != nil {
					return
				}
			}
		})
		ws := newTestClient(t, websocketURL(server), "")
		t.Cleanup(func() { _ = ws.Close() })

		var found resource.Session
		ref := resource.SessionRef{SessionID: "id-running"}
		require.NoError(t, ws.GetSession(t.Context(), ref, &found))
		require.Equal(t, "id-running", found.Status.SessionID)
		require.Equal(t, events.Running, found.Status.LastWorkState)

		err := ws.GetSession(t.Context(), ref, &found)
		var decodeErr *json.UnmarshalTypeError
		require.ErrorAs(t, err, &decodeErr)
		require.Equal(t, "id-running", found.Status.SessionID)
		require.Equal(t, events.Running, found.Status.LastWorkState)
		require.Equal(t, "a-running", found.Metadata.Name)
	})
}
