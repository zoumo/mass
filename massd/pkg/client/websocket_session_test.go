package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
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

type typedSessionCore struct{ runtime.Core }

func (typedSessionCore) ReadImportHistory(context.Context, string, runtime.SessionSpec) (runtime.ImportHistory, error) {
	return runtime.ImportHistory{}, nil
}

type typedSessionFactory struct{ driver *typedSessionDriver }

func (typedSessionFactory) Validate(runtime.Config) error { return nil }

func (f typedSessionFactory) New(string, runtime.Config) (runtime.Core, error) {
	return typedSessionCore{Core: runtimefixture.New(f.driver)}, nil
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
		Spec:     resource.SessionSpec{RuntimeRef: "agent", Cwd: "/work"},
	}
	var created rpcwire.SessionV7
	require.NoError(t, fixture.SaveResult(&created)(wsClient.CreateSessionV7(ctx, request)))
	require.Equal(t, request.Metadata.Annotations, created.Metadata.Annotations)
	require.Equal(t, request.Metadata.Labels, created.Metadata.Labels)

	initial := runtime.PromptInput{Content: []events.ContentBlock{events.Text("explicit initial input")}}
	request.Metadata.Name = "two"
	withInput, receipt, err := fixture.CreateThenPrompt(ctx, wsClient, request, initial)
	require.NoError(t, err)
	require.Equal(t, request.Metadata.Annotations, withInput.Metadata.Annotations)
	require.Equal(t, request.Metadata.Labels, withInput.Metadata.Labels)
	require.Equal(t, "typed-resume", receipt.Submission)

	var read rpcwire.SessionV7
	require.NoError(t, fixture.SaveResult(&read)(wsClient.GetSessionV7(ctx, resource.SessionRef{NativeID: created.Status.Agent.SessionID})))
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
		failure            error
	}{
		{name: "missing", code: "conflict", reason: runtime.ResumeReasonRecoveryMaterialMissing, failure: errors.Join(runtime.ErrResourcesReleased, runtime.ErrRecoveryMaterialMissing)},
		{name: "capacity", code: "conflict", reason: runtime.ResumeReasonCapacity, failure: errors.Join(runtime.ErrResourcesReleased, runtime.ErrResumeCapacity)},
		{name: "runtime", code: "conflict", reason: runtime.ResumeReasonRuntimeUnavailable, failure: errors.Join(runtime.ErrResourcesReleased, runtime.ErrResumeUnavailable)},
		{
			name: "unconfirmed-restore", code: "outcome_unknown", reason: "operation_unconfirmed",
			failure: errors.Join(runtime.ErrResourcesReleased, runtime.ErrRecoveryMaterialMissing, &runtime.OperationError{
				Code: "outcome_unknown", Reason: "operation_unconfirmed", Message: "Session restore was not verified",
			}),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := st.Meta.CreateSession(resource.Session{
				Metadata: resource.Metadata{Namespace: "demo", Name: tc.name},
				Spec:     resource.SessionSpec{RuntimeRef: "agent", Cwd: "/work"},
				Status:   resource.SessionStatus{State: events.Unknown, SessionID: clientTestSessionID(tc.name), NativeID: tc.name},
				Recovery: setClientFixtureOwner(t, st),
			})
			require.NoError(t, err)
			driver.mu.Lock()
			driver.resumeErr = tc.failure
			driver.mu.Unlock()
			ref := resource.SessionRef{NativeID: tc.name}
			result, err := ws.ResumeSessionV7(t.Context(), ref, resource.SessionResumeV7{})
			var public *runtime.OperationError
			require.ErrorAs(t, err, &public)
			require.Equal(t, tc.code, public.Code)
			require.Equal(t, tc.reason, public.Reason)
			require.Empty(t, result)
		})
	}
}

func TestClientSessionLifecycleAndHistory(t *testing.T) {
	httpServer, driver, st := newTypedSessionServer(t)
	wsClient := newTestClient(t, websocketURL(httpServer), "test-token")
	t.Cleanup(func() { _ = wsClient.Close() })

	initial := runtime.PromptInput{Content: []events.ContentBlock{events.Text("create input")}}
	created, firstReceipt, err := fixture.CreateThenPrompt(t.Context(), wsClient, resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "one"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", Cwd: "/work"},
	}, initial)
	require.NoError(t, err)
	require.Equal(t, "typed-resume", firstReceipt.Submission)
	require.Equal(t, rpcwire.EvidenceYes, firstReceipt.Evidence.Sent)
	stored, err := st.Meta.GetSession(resource.SessionRef{Namespace: "demo", Name: "one"})
	require.NoError(t, err)
	driver.mu.Lock()
	require.Empty(t, driver.openInputs)
	require.Len(t, driver.resumeInputs, 1)
	require.Equal(t, stored.Status.SessionID, driver.promptTargets[0].Status.SessionID)
	require.Equal(t, stored.Metadata.UID, driver.promptTargets[0].Metadata.UID)
	require.Equal(t, firstReceipt.PromptID, driver.resumeInputs[0].InputID)
	require.NotEmpty(t, firstReceipt.PromptID)
	require.Equal(t, agent.UserInputPurposeUser, driver.resumeInputs[0].Purpose)
	require.Equal(t, initial.Content, driver.resumeInputs[0].Content)
	driver.mu.Unlock()

	var byID rpcwire.SessionV7
	require.NoError(t, fixture.SaveResult(&byID)(wsClient.GetSessionV7(t.Context(), resource.SessionRef{NativeID: created.Status.Agent.SessionID})))
	require.Equal(t, stored.Metadata.ResourceVersion, byID.Metadata.ResourceVersion)
	require.Equal(t, created.Metadata.CreatedAt, byID.Metadata.CreatedAt)
	require.Equal(t, created.Status.Agent, byID.Status.Agent)
	var byName rpcwire.SessionV7
	require.NoError(t, fixture.SaveResult(&byName)(wsClient.GetSessionV7(t.Context(), resource.SessionRef{Namespace: "demo", Name: "one"})))
	require.Equal(t, byID, byName)

	var second rpcwire.SessionV7
	require.NoError(t, fixture.SaveResult(&second)(wsClient.CreateSessionV7(t.Context(), resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "two"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", Cwd: "/work"},
	})))
	require.Equal(t, events.Unknown, second.Status.State)
	driver.mu.Lock()
	require.Equal(t, 2, driver.plainOpens)
	driver.mu.Unlock()

	var firstPage rpcwire.SessionPageV7
	require.NoError(t, wsClient.ListSessions(t.Context(), resource.SessionQuery{Namespace: "demo", Limit: 1}, &firstPage))
	require.Len(t, firstPage.Items, 1)
	require.Equal(t, byID.Status.Agent.SessionID, firstPage.Items[0].Status.Agent.SessionID)
	require.NotEmpty(t, firstPage.Next)
	var secondPage rpcwire.SessionPageV7
	require.NoError(t, wsClient.ListSessions(t.Context(), resource.SessionQuery{
		Namespace: "demo", After: firstPage.Next, Limit: 1,
	}, &secondPage))
	require.Len(t, secondPage.Items, 1)
	require.Equal(t, second.Status.Agent.SessionID, secondPage.Items[0].Status.Agent.SessionID)
	require.Empty(t, secondPage.Next)

	nameRef := resource.SessionRef{Namespace: "demo", Name: "one"}
	idRef := resource.SessionRef{NativeID: created.Status.Agent.SessionID}
	var archived rpcwire.SessionV7
	require.NoError(t, fixture.SaveResult(&archived)(wsClient.ArchiveSessionV7(t.Context(), nameRef, false)))
	require.True(t, archived.Spec.Archived)
	var again rpcwire.SessionV7
	require.NoError(t, fixture.SaveResult(&again)(wsClient.ArchiveSessionV7(t.Context(), idRef, false)))
	require.Equal(t, archived, again)
	var archivePage rpcwire.SessionPageV7
	require.NoError(t, wsClient.ListSessions(t.Context(), resource.SessionQuery{Archive: resource.SessionArchiveOnly}, &archivePage))
	require.Equal(t, []rpcwire.SessionV7{archived}, archivePage.Items)
	require.NoError(t, wsClient.ListSessions(t.Context(), resource.SessionQuery{Archive: resource.SessionArchiveAll}, &archivePage))
	require.Equal(t, []rpcwire.SessionV7{archived, second}, archivePage.Items)
	archivePage = rpcwire.SessionPageV7{}
	require.NoError(t, wsClient.ListSessions(t.Context(), resource.SessionQuery{}, &archivePage))
	require.Equal(t, []rpcwire.SessionV7{second}, archivePage.Items)
	var unarchived rpcwire.SessionV7
	require.NoError(t, fixture.SaveResult(&unarchived)(wsClient.UnarchiveSessionV7(t.Context(), idRef)))
	require.False(t, unarchived.Spec.Archived)
	require.NoError(t, fixture.SaveResult(&again)(wsClient.UnarchiveSessionV7(t.Context(), nameRef)))
	require.Equal(t, unarchived, again)

	var closed rpcwire.SessionV7
	require.NoError(t, fixture.SaveResult(&closed)(wsClient.CloseSessionV7(t.Context(), nameRef, &resource.SessionClosePrecondition{ResourceVersion: unarchived.Metadata.ResourceVersion})))
	require.Equal(t, events.SessionState("offline"), closed.Status.State)

	originalInput := initial
	originalInput.InputID = firstReceipt.PromptID
	for _, different := range []bool{false, true} {
		input := originalInput
		if different {
			input.Content = []events.ContentBlock{events.Text("different")}
		}
		receipt, err := wsClient.SendPromptV7(t.Context(), idRef, input, nil)
		if different {
			var public *runtime.OperationError
			require.ErrorAs(t, err, &public)
			require.Equal(t, "input_identity_conflict", public.Reason)
		} else {
			require.NoError(t, err)
			require.Equal(t, firstReceipt, receipt)
		}
		current, err := wsClient.GetSessionV7(t.Context(), idRef)
		require.NoError(t, err)
		require.Equal(t, closed, current)
	}
	driver.mu.Lock()
	require.Zero(t, driver.plainResumes)
	require.Len(t, driver.resumeInputs, 1)
	driver.mu.Unlock()

	resumeInput := runtime.PromptInput{Content: []events.ContentBlock{events.Text("resume input")}}
	resumed, err := wsClient.ResumeSessionV7(t.Context(), idRef, resource.SessionResumeV7{})
	require.NoError(t, err)
	require.Equal(t, created.Status.Agent.SessionID, resumed.Status.Agent.SessionID)
	resumedReceipt, err := wsClient.SendPromptV7(t.Context(), idRef, resumeInput.WithID(), nil)
	require.NoError(t, err)
	require.Equal(t, "typed-resume", resumedReceipt.Submission)
	driver.mu.Lock()
	require.Len(t, driver.resumeInputs, 2)
	require.Equal(t, resumedReceipt.PromptID, driver.resumeInputs[1].InputID)
	require.NotEmpty(t, resumedReceipt.PromptID)
	require.Equal(t, agent.UserInputPurposeUser, driver.resumeInputs[1].Purpose)
	require.Equal(t, resumeInput.Content, driver.resumeInputs[1].Content)
	driver.mu.Unlock()

	event, err := events.NewEvent(events.EventBase{
		EventID: uuid.NewString(), Namespace: "demo", SessionName: "one", SessionID: stored.Status.SessionID,
		ItemID: "stored", Time: time.Now().UTC(), Meta: map[string]any{"large": json.Number("9007199254740993")},
	}, events.AgentMessage{MessageID: "stored", Content: []events.ContentBlock{events.Text("stored")}}, events.NewSource())
	require.NoError(t, err)
	_, err = st.Events.Append(stored.Status.SessionID, []events.SessionEvent{event})
	require.NoError(t, err)

	// A successful Append confirms WAL durability, not SQLite visibility.
	// Wait using the client so the subsequent assertions still cover the
	// public history result, including its precise snapshot watermark.
	awaitHistory := func(ref resource.SessionRef, q store.HistoryQuery, lastID string) store.HistoryPage {
		t.Helper()
		return fixture.AwaitHistory(t, lastID, func(page *store.HistoryPage) error {
			return fixture.SaveResult(page)(wsClient.HistoryV7(t.Context(), ref, q))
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
	require.NoError(t, fixture.SaveResult(&latest)(wsClient.HistoryV7(t.Context(), nameRef, store.HistoryQuery{Order: store.HistoryOrderDesc})))
	require.Len(t, latest.Events, 1)
	require.Equal(t, event.EventID, latest.Events[0].EventID)
	require.NotEmpty(t, latest.ResumeAfter)

	nextEvent := event
	nextEvent.EventID = uuid.NewString()
	nextEvent.ItemID = "next"
	_, err = st.Events.Append(stored.Status.SessionID, []events.SessionEvent{nextEvent})
	require.NoError(t, err)
	catchUp := awaitHistory(idRef, store.HistoryQuery{
		Order: store.HistoryOrderAsc, After: latest.ResumeAfter,
	}, nextEvent.EventID)
	require.Len(t, catchUp.Events, 1)
	require.Equal(t, nextEvent.EventID, catchUp.Events[0].EventID)
	require.NotEmpty(t, catchUp.ResumeAfter)

	imported, err := wsClient.ImportSessionV7(t.Context(),
		resource.Metadata{Namespace: "demo", Name: "loaded"},
		resource.SessionSpec{RuntimeRef: "agent", Cwd: "/work", Tools: &runtime.ToolOptions{}},
		"native/load ?#",
	)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("offline"), imported.Status.State)
	require.Equal(t, "native/load ?#", imported.Status.Agent.SessionID)

	var plainResumed rpcwire.SessionV7
	require.NoError(t, fixture.SaveResult(&closed)(wsClient.CloseSessionV7(t.Context(), resource.SessionRef{NativeID: created.Status.Agent.SessionID}, nil)))
	require.NoError(t, fixture.SaveResult(&plainResumed)(wsClient.ResumeSessionV7(t.Context(), resource.SessionRef{NativeID: created.Status.Agent.SessionID}, resource.SessionResumeV7{})))
	require.Equal(t, created.Status.Agent.SessionID, plainResumed.Status.Agent.SessionID)
	driver.mu.Lock()
	require.Equal(t, 2, driver.plainResumes)
	driver.mu.Unlock()
}

func TestClientListSessionsRejectsSessionIDBeforeConnecting(t *testing.T) {
	svc, _, st := newTypedSessionService(t)
	_, err := st.Meta.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "unrelated"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", Cwd: "/work"},
		Status:   resource.SessionStatus{SessionID: clientTestSessionID("native"), NativeID: "native", State: "offline"},
	})
	require.NoError(t, err)
	endpoint, err := transport.New(svc, withTestWriteTimeout(transport.Options{Token: "test-token"}))
	require.NoError(t, err)
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		endpoint.ServeHTTP(writer, request)
	}))
	t.Cleanup(func() {
		endpoint.Shutdown()
		server.Close()
	})
	wsClient := newTestClient(t, websocketURL(server), "test-token")
	t.Cleanup(func() { _ = wsClient.Close() })

	var page rpcwire.SessionPageV7
	for _, query := range []resource.SessionQuery{
		{SessionID: "missing"},
		{SessionID: "native", Namespace: "demo", Limit: 1},
	} {
		err := wsClient.ListSessions(t.Context(), query, &page)
		require.Zero(t, requests.Load(), "request reached the server: err=%v, items=%d", err, len(page.Items))
		var failure *runtime.OperationError
		require.ErrorAs(t, err, &failure)
		require.Equal(t, "invalid_argument", failure.Code)
		require.Equal(t, "invalid_request", failure.Reason)
		require.Empty(t, page)
	}

	session, err := wsClient.GetSessionV7(t.Context(), resource.SessionRef{NativeID: "native"})
	require.NoError(t, err)
	require.Equal(t, "unrelated", session.Metadata.Name)
	require.Equal(t, "native", session.Status.Agent.SessionID)
	require.EqualValues(t, 1, requests.Load())
}

func TestClientSessionValidatesReferencesAndBusinessErrors(t *testing.T) {
	httpServer, _, _ := newTypedSessionServer(t)
	wsClient := newTestClient(t, websocketURL(httpServer), "test-token")
	t.Cleanup(func() { _ = wsClient.Close() })

	for _, ref := range []resource.SessionRef{
		{},
		{NativeID: "id", Namespace: "demo"},
		{NativeID: "id", Name: "name"},
		{Namespace: "demo"},
		{Name: "name"},
		{Namespace: "../bad", Name: "name"},
	} {
		err := fixture.DiscardResult(wsClient.GetSessionV7(t.Context(), ref))
		require.Error(t, err)
	}
	require.Error(t, wsClient.ListSessions(t.Context(), resource.SessionQuery{Limit: -1}, nil))
	require.Error(t, wsClient.History(t.Context(), resource.SessionRef{NativeID: "id"}, store.HistoryQuery{Types: []string{}}, nil))
	require.Error(t, fixture.DiscardResult(wsClient.ImportSessionV7(t.Context(), resource.Metadata{Namespace: "demo", Name: "bad"}, resource.SessionSpec{RuntimeRef: "agent", Cwd: "/work"}, "")))

	err := fixture.DiscardResult(wsClient.GetSessionV7(t.Context(), resource.SessionRef{NativeID: "missing"}))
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
	var session rpcwire.SessionV7
	require.NoError(t, fixture.SaveResult(&session)(c.CreateSessionV7(ctx, resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "resume-prompt"},
		Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{
			Cwd: "/work", SystemPrompt: "saved instruction",
		}},
	})))
	ref := resource.SessionRef{NativeID: session.Status.Agent.SessionID}
	input := runtime.PromptInput{InputID: uuid.NewString(), Content: []events.ContentBlock{events.Text("new input")}}
	for index, prompt := range []*string{new("one-time instruction"), new(""), nil} {
		require.NoError(t, fixture.DiscardResult(c.CloseSessionV7(ctx, ref, nil)))
		resumed, err := c.ResumeSessionV7(ctx, ref, resource.SessionResumeV7{SystemPrompt: prompt})
		require.NoError(t, err)
		require.Equal(t, ref.NativeID, resumed.Status.Agent.SessionID)
		require.Equal(t, session.Spec, resumed.Spec)
		if index == 0 {
			receipt, err := c.SendPromptV7(ctx, ref, input, nil)
			require.NoError(t, err)
			require.Equal(t, input.InputID, receipt.PromptID)
		}
		var stored rpcwire.SessionV7
		require.NoError(t, fixture.SaveResult(&stored)(c.GetSessionV7(ctx, ref)))
		require.Equal(t, session.Spec, stored.Spec)
	}
	driver.mu.Lock()
	defer driver.mu.Unlock()
	require.Equal(t, []string{"one-time instruction", "", "saved instruction"}, driver.resumePrompts)
	require.Equal(t, []runtime.Input{{
		InputID: input.InputID, Purpose: agent.UserInputPurposeUser, Content: input.Content,
	}}, driver.resumeInputs)
}

func (d *typedSessionDriver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	if request.ResumeID == "" {
		return d.OpenSession(ctx, address, request.Spec)
	}
	return d.ResumeSession(ctx, request.ResumeID, address, request.Spec)
}

func TestClientPromptResultsAfterIndependentResume(t *testing.T) {
	server, driver, st := newTypedSessionServer(t)
	ws := newTestClient(t, websocketURL(server), "test-token")
	t.Cleanup(func() { _ = ws.Close() })
	ref := resource.SessionRef{NativeID: "resume-results"}
	_, err := st.Meta.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "results"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", Cwd: "/work"},
		Status:   resource.SessionStatus{State: "offline", SessionID: clientTestSessionID(ref.NativeID), NativeID: ref.NativeID},
		Recovery: setClientFixtureOwner(t, st),
	})
	require.NoError(t, err)
	resumed, err := ws.ResumeSessionV7(t.Context(), ref, resource.SessionResumeV7{})
	require.NoError(t, err)
	require.Equal(t, ref.NativeID, resumed.Status.Agent.SessionID)
	for _, tc := range []struct{ text, reason string }{{"rejected", "refused"}, {"success", ""}, {"missing", "input_unverified"}, {"timeout", "timeout"}} {
		input := (runtime.PromptInput{Content: []events.ContentBlock{events.Text(tc.text)}}).WithID()
		receipt, err := ws.SendPromptV7(t.Context(), ref, input, nil)
		require.Equal(t, input.InputID, receipt.PromptID)
		if tc.reason == "" {
			require.NoError(t, err)
			require.Equal(t, "typed-resume", receipt.Submission)
		} else {
			var public *runtime.OperationError
			require.ErrorAs(t, err, &public)
			require.Equal(t, tc.reason, public.Reason)
		}
		switch tc.text {
		case "timeout":
			require.Equal(t, "uncertain", receipt.Submission)
			require.Equal(t, rpcwire.EvidenceUnknown, receipt.Evidence.Accepted)
		case "rejected":
			require.Equal(t, rpcwire.EvidenceNo, receipt.Evidence.Accepted)
		}
	}
	driver.mu.Lock()
	defer driver.mu.Unlock()
	require.Equal(t, 1, driver.plainResumes)
	require.Len(t, driver.resumeInputs, 4)
}

func TestClientHandoffRequiresChangedNativeTarget(t *testing.T) {
	for _, test := range []struct {
		name, snapshot string
		valid          bool
	}{
		{name: "changed", valid: true, snapshot: `{"session":{"metadata":{"namespace":"demo","name":"session"},"spec":{"runtimeRef":{"name":"target"}},"status":{"agent":{"runtimeRef":{"name":"target"},"sessionId":"new"}}}}`},
		{name: "unchanged", snapshot: `{"session":{"metadata":{"namespace":"demo","name":"session"},"spec":{"runtimeRef":{"name":"target"}},"status":{"agent":{"runtimeRef":{"name":"target"},"sessionId":"old"}}}}`},
		{name: "legacy", snapshot: `{"status":{"sessionId":"old"}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := newFakeWebSocketServer(t, func(conn *websocket.Conn) {
				for _, result := range []string{
					`{"protocolVersion":"` + rpcwire.Version + `","serverInfo":{"name":"` + rpcwire.ServerName + `","version":"test"}}`,
					test.snapshot,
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
			result, err := ws.HandoffSessionV7(t.Context(), resource.SessionRef{NativeID: "old"}, resource.SessionHandoffTarget{RuntimeRef: "target"})
			if test.valid {
				require.NoError(t, err)
				require.Equal(t, "new", result.Session.Status.Agent.SessionID)
			} else {
				var failure *runtime.OperationError
				require.ErrorAs(t, err, &failure)
				require.Equal(t, "outcome_unknown", failure.Code)
				require.Empty(t, result.Session)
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
			Spec:     resource.SessionSpec{RuntimeRef: "agent", Cwd: "/work"},
			Status:   resource.SessionStatus{SessionID: clientTestSessionID(seed.sessionID), NativeID: seed.sessionID, State: seed.state, LastWorkState: seed.lastWorkState},
		})
		require.NoError(t, err)
	}

	var page rpcwire.SessionPageV7
	require.NoError(t, ws.ListSessions(t.Context(), resource.SessionQuery{Namespace: "demo"}, &page))
	require.Len(t, page.Items, len(seeds))
	listed := make(map[string]events.SessionState, len(page.Items))
	for _, item := range page.Items {
		listed[item.Status.Agent.SessionID] = item.Status.LastWorkState
	}

	for _, seed := range seeds {
		var byID rpcwire.SessionV7
		require.NoError(t, fixture.SaveResult(&byID)(ws.GetSessionV7(t.Context(), resource.SessionRef{NativeID: seed.sessionID})))
		require.Equal(t, seed.lastWorkState, byID.Status.LastWorkState)

		var byName rpcwire.SessionV7
		require.NoError(t, fixture.SaveResult(&byName)(ws.GetSessionV7(t.Context(), resource.SessionRef{Namespace: "demo", Name: seed.name})))
		require.Equal(t, seed.lastWorkState, byName.Status.LastWorkState)

		require.Equal(t, seed.lastWorkState, listed[seed.sessionID])
	}

	var created rpcwire.SessionV7
	require.NoError(t, fixture.SaveResult(&created)(ws.CreateSessionV7(t.Context(), resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "fresh"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", Cwd: "/work"},
	})))
	require.Empty(t, created.Status.LastWorkState)
}

func TestClientSessionLastWorkStateReuseClearsOmittedFields(t *testing.T) {
	runningID, cleanID := clientTestSessionID("id-running"), clientTestSessionID("id-clean")
	t.Run("get-reused-session-after-resume", func(t *testing.T) {
		server, driver, st := newTypedSessionServer(t)
		ws := newTestClient(t, websocketURL(server), "test-token")
		t.Cleanup(func() { _ = ws.Close() })

		ref := resource.SessionRef{NativeID: "id-running"}
		_, err := st.Meta.CreateSession(resource.Session{
			Metadata: resource.Metadata{Namespace: "demo", Name: "a-running", Annotations: map[string]string{"note": "initial"}},
			Spec:     resource.SessionSpec{RuntimeRef: "agent", Cwd: "/work"},
			Status:   resource.SessionStatus{SessionID: runningID, NativeID: "id-running", State: events.Unknown, LastWorkState: events.Running, Reason: "state_unconfirmed_after_restart"},
			Recovery: setClientFixtureOwner(t, st),
		})
		require.NoError(t, err)

		var found rpcwire.SessionV7
		require.NoError(t, fixture.SaveResult(&found)(ws.GetSessionV7(t.Context(), ref)))
		require.Equal(t, events.Running, found.Status.LastWorkState)
		require.Equal(t, "state_unconfirmed_after_restart", found.Status.Reason)

		var resumed rpcwire.SessionV7
		require.NoError(t, fixture.SaveResult(&resumed)(ws.ResumeSessionV7(t.Context(), ref, resource.SessionResumeV7{})))
		driver.mu.Lock()
		source := driver.lastSource
		driver.mu.Unlock()
		event, err := events.NewEvent(events.EventBase{
			EventID:     uuid.NewString(),
			Namespace:   "demo",
			SessionName: "a-running",
			SessionID:   resumed.Status.Agent.SessionID,
			Time:        time.Now().UTC(),
		}, events.StateUpdate{State: events.Idle}, source)
		require.NoError(t, err)
		require.NoError(t, driver.pipe.Send(t.Context(), event))

		require.Eventually(t, func() bool {
			var probe rpcwire.SessionV7
			return fixture.SaveResult(&probe)(ws.GetSessionV7(t.Context(), ref)) == nil &&
				probe.Status.State == events.Idle && probe.Status.LastWorkState == ""
		}, 3*time.Second, 5*time.Millisecond)

		require.NoError(t, fixture.SaveResult(&found)(ws.GetSessionV7(t.Context(), ref)))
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
			Spec:     resource.SessionSpec{RuntimeRef: "agent", Cwd: "/work"},
			Status:   resource.SessionStatus{SessionID: runningID, NativeID: "id-running", State: events.Unknown, LastWorkState: events.Running, Reason: "state_unconfirmed_after_restart"},
		})
		require.NoError(t, err)
		_, err = st.Meta.CreateSession(resource.Session{
			Metadata: resource.Metadata{Namespace: "demo", Name: "b-clean"},
			Spec:     resource.SessionSpec{RuntimeRef: "agent", Cwd: "/work"},
			Status:   resource.SessionStatus{SessionID: cleanID, NativeID: "id-clean", State: "offline"},
		})
		require.NoError(t, err)

		var found rpcwire.SessionV7
		require.NoError(t, fixture.SaveResult(&found)(ws.GetSessionV7(t.Context(), resource.SessionRef{NativeID: "id-running"})))
		require.Equal(t, events.Running, found.Status.LastWorkState)
		require.NotEmpty(t, found.Status.Reason)
		require.Equal(t, "stale", found.Metadata.Annotations["note"])

		err = fixture.SaveResult(&found)(ws.GetSessionV7(t.Context(), resource.SessionRef{NativeID: "missing"}))
		var operation *runtime.OperationError
		require.ErrorAs(t, err, &operation)
		require.Equal(t, "not_found", operation.Code)
		require.Equal(t, "id-running", found.Status.Agent.SessionID)
		require.Equal(t, events.Running, found.Status.LastWorkState)

		require.NoError(t, fixture.SaveResult(&found)(ws.GetSessionV7(t.Context(), resource.SessionRef{NativeID: "id-clean"})))
		require.Equal(t, "id-clean", found.Status.Agent.SessionID)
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
			Spec:     resource.SessionSpec{RuntimeRef: "agent", Cwd: "/work"},
			Status:   resource.SessionStatus{SessionID: runningID, NativeID: "id-running", State: events.Unknown, LastWorkState: events.Running, Reason: "state_unconfirmed_after_restart"},
		})
		require.NoError(t, err)
		_, err = st.Meta.CreateSession(resource.Session{
			Metadata: resource.Metadata{Namespace: "demo", Name: "b-clean"},
			Spec:     resource.SessionSpec{RuntimeRef: "agent", Cwd: "/work"},
			Status:   resource.SessionStatus{SessionID: cleanID, NativeID: "id-clean", State: "offline"},
		})
		require.NoError(t, err)

		var page rpcwire.SessionPageV7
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
				`{"metadata":{"namespace":"demo","name":"a-running"},"spec":{"runtimeRef":{"name":"agent"},"cwd":"/work"},"status":{"agent":{"runtimeRef":{"name":"agent"},"sessionId":"id-running"},"state":"unknown","lastWorkState":"running"}}`,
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

		var found rpcwire.SessionV7
		ref := resource.SessionRef{NativeID: "id-running"}
		require.NoError(t, fixture.SaveResult(&found)(ws.GetSessionV7(t.Context(), ref)))
		require.Equal(t, "id-running", found.Status.Agent.SessionID)
		require.Equal(t, events.Running, found.Status.LastWorkState)

		err := fixture.SaveResult(&found)(ws.GetSessionV7(t.Context(), ref))
		var decodeErr *json.UnmarshalTypeError
		require.ErrorAs(t, err, &decodeErr)
		require.Equal(t, "id-running", found.Status.Agent.SessionID)
		require.Equal(t, events.Running, found.Status.LastWorkState)
		require.Equal(t, "a-running", found.Metadata.Name)
	})
}
