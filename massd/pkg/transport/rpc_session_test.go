package transport_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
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
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

type sessionRPCDriver struct {
	pipe *runtimefixture.Outputs

	mu              sync.Mutex
	next            int
	openInputs      []*runtime.Input
	resumeInputs    []*runtime.Input
	plainOpens      int
	plainResumes    int
	subscriptions   int
	prompts         int
	resumePrompt    string
	source          events.Source
	resumeGate      chan struct{}
	closeGate       chan struct{}
	closes          int
	resumeErr       error
	loadEntry       chan struct{}
	loadRelease     chan struct{}
	blockNativeLoad bool
}

func newSessionRPCDriver() *sessionRPCDriver {
	return &sessionRPCDriver{
		pipe:        runtimefixture.NewOutputs(32),
		loadEntry:   make(chan struct{}, 1),
		loadRelease: make(chan struct{}),
	}
}

func (d *sessionRPCDriver) Observe(pipe *events.EventPipe) events.Stream {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.subscriptions++
	return pipe
}

func (d *sessionRPCDriver) Outputs() *runtimefixture.Outputs { return d.pipe }
func (d *sessionRPCDriver) Start(context.Context) (agent.Capabilities, error) {
	return agent.Capabilities{}, nil
}

func (d *sessionRPCDriver) OpenSession(_ context.Context, _ runtime.Address, spec runtime.SessionSpec) (runtime.SessionInfo, error) {
	d.mu.Lock()
	d.plainOpens++
	d.mu.Unlock()
	return d.nativeSession(spec), nil
}

func (d *sessionRPCDriver) ValidateInitialInput(input runtime.Input) error {
	_, err := runtime.CopyInput(input)
	return err
}

func (d *sessionRPCDriver) OpenSessionWithInput(_ context.Context, _ runtime.Address, spec runtime.SessionSpec, input runtime.Input) (runtime.SessionInfo, error) {
	copied, err := runtime.CopyInput(input)
	if err != nil {
		return runtime.SessionInfo{}, err
	}
	d.mu.Lock()
	d.openInputs = append(d.openInputs, &copied)
	d.mu.Unlock()
	session := d.nativeSession(spec)
	session.InitialInputReceipt = &runtime.InputReceipt{
		Submission: "create-submission",
		Acceptance: runtime.Acceptance{Sent: runtime.Bool(true)},
	}
	return session, nil
}

func (d *sessionRPCDriver) ResumeSession(_ context.Context, id string, _ runtime.Address, spec runtime.SessionSpec) (runtime.SessionInfo, error) {
	d.mu.Lock()
	d.plainResumes++
	d.resumePrompt = spec.SystemPrompt
	gate := d.resumeGate
	err := d.resumeErr
	d.mu.Unlock()
	if err != nil {
		return runtime.SessionInfo{}, err
	}
	if gate != nil {
		<-gate
	}
	session := d.nativeSession(spec)
	d.mu.Lock()
	d.source = session.Source
	d.mu.Unlock()
	session.SessionID = id
	return session, nil
}

func (d *sessionRPCDriver) nativeSession(spec runtime.SessionSpec) runtime.SessionInfo {
	d.mu.Lock()
	d.next++
	id := fmt.Sprintf("native/%d ?#", d.next)
	d.mu.Unlock()
	return runtime.SessionInfo{
		SessionID:      id,
		Capabilities:   agent.Capabilities{},
		EffectiveTools: agent.EffectiveTools{Elicitation: spec.SDKOpenOptions().Tools.ElicitationEnabled()},
		Source:         events.NewSource(),
	}
}

func (d *sessionRPCDriver) Replay(ctx context.Context, _ string, _ runtime.Address, _ runtime.SessionSpec, _ string) error {
	if d.blockNativeLoad {
		select {
		case d.loadEntry <- struct{}{}:
		default:
		}
		select {
		case <-d.loadRelease:
		case <-ctx.Done():
		}
	}
	return nil
}

func (*sessionRPCDriver) CancelHistoryLoad(context.Context, string, string) error { return nil }
func (d *sessionRPCDriver) SendPrompt(_ context.Context, _ string, input runtime.Input) (runtime.InputReceipt, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.prompts++
	d.resumeInputs = append(d.resumeInputs, &input)
	if input.Content[0].Text.Text == "reject" {
		return runtime.InputReceipt{Acceptance: runtime.Acceptance{Sent: runtime.Bool(false)}}, &runtime.OperationError{Code: "conflict", Reason: "input_not_sent", Message: "Input rejected"}
	}
	return runtime.InputReceipt{Submission: "resume-submission", Result: agent.InputApplied, Acceptance: runtime.Acceptance{Sent: runtime.Bool(true)}}, nil
}

func (*sessionRPCDriver) Cancel(context.Context, string) (runtime.CancelReceipt, error) {
	return runtime.CancelReceipt{Result: "noActiveWork"}, nil
}

func (*sessionRPCDriver) AnswerInteraction(context.Context, string, string, any) (runtime.Acceptance, error) {
	return runtime.Acceptance{}, errors.New("unexpected answer")
}

func (d *sessionRPCDriver) CloseSession(context.Context, string) error {
	if d.closeGate != nil {
		<-d.closeGate
	}
	d.mu.Lock()
	d.closes++
	d.mu.Unlock()
	return nil
}

func (d *sessionRPCDriver) Stop(context.Context) error {
	d.pipe.End(nil)
	return nil
}

type sessionRPCFactory struct{ driver *sessionRPCDriver }

func (sessionRPCFactory) Validate(runtime.Config) error { return nil }

func (f sessionRPCFactory) ValidateInitialInput(input runtime.Input) error {
	return f.driver.ValidateInitialInput(input)
}

func (f sessionRPCFactory) New(string, runtime.Config) (runtime.Core, error) {
	return runtimefixture.New(f.driver), nil
}

type sessionRPCFixture struct {
	server *httptest.Server
	svc    *service.Service
	store  *massdtest.FileStores
	driver *sessionRPCDriver
}

func newSessionRPCFixture(t *testing.T, blockLoad bool) *sessionRPCFixture {
	t.Helper()
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	driver := newSessionRPCDriver()
	driver.blockNativeLoad = blockLoad
	svc := service.NewWithOptions(
		st.Meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{
			"fixture": sessionRPCFactory{driver: driver},
		}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	_, err = svc.CreateRuntime(resource.Runtime{
		Metadata: resource.Metadata{Name: "agent"},
		Spec:     resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}},
	})
	require.NoError(t, err)
	endpoint, err := transport.New(svc, withTestWriteTimeout(transport.Options{Token: "test-token"}))
	require.NoError(t, err)
	httpServer := httptest.NewServer(endpoint)
	fixture := &sessionRPCFixture{server: httpServer, svc: svc, store: st, driver: driver}
	t.Cleanup(func() {
		closeSignal(driver.loadRelease)
		endpoint.Shutdown()
		httpServer.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
		require.NoError(t, st.Close())
	})
	return fixture
}

func closeSignal(ch chan struct{}) {
	if ch == nil {
		return
	}
	select {
	case <-ch:
	default:
		close(ch)
	}
}

func TestRPCSessionDisableNativeEvents(t *testing.T) {
	for _, method := range []string{"session/create", "session/load"} {
		t.Run(method, func(t *testing.T) {
			fixture := newSessionRPCFixture(t, false)
			if method == "session/load" {
				_, err := fixture.svc.StartRuntime(t.Context(), "agent")
				require.NoError(t, err)
			}
			conn := dialRPC(t, fixture.server, rpcHeaders("test-token"))
			sendText(t, conn, initializeMessage(`"init"`, rpcwire.Version))
			require.Nil(t, readRPC(t, conn).Error)

			for _, tc := range []struct {
				name     string
				fields   string
				disabled bool
				code     int64
			}{
				{name: "omitted"},
				{name: "false", fields: `,"disableNativeEvents":false`},
				{name: "true", fields: `,"disableNativeEvents":true`, disabled: true},
				{name: "null", fields: `,"disableNativeEvents":null`, code: -32602},
				{name: "string", fields: `,"disableNativeEvents":"true"`, code: -32602},
				{name: "alias", fields: `,"DisableNativeEvents":true`, code: -32602},
				{name: "alias-null", fields: `,"disablenativeevents":null`, code: -32602},
				{name: "alias-conflict", fields: `,"disableNativeEvents":true,"DISABLENATIVEEVENTS":false`, code: -32602},
				{name: "alias-first", fields: `,"DISABLENATIVEEVENTS":false,"disableNativeEvents":true`, code: -32602},
				{name: "duplicate", fields: `,"disableNativeEvents":true,"disableNativeEvents":false`, code: -32600},
				{name: "escaped-duplicate", fields: `,"disableNativeEvents":true,"disableNativeEvent\u0073":false`, code: -32600},
			} {
				t.Run(tc.name, func(t *testing.T) {
					metadata := fmt.Sprintf(`"metadata":{"namespace":"demo","name":%q}`, tc.name)
					params := fmt.Sprintf(`{"input":{%s,"spec":{"runtimeRef":"agent","cwd":"/work"%s}}}`, metadata, tc.fields)
					if method == "session/load" {
						params = fmt.Sprintf(`{"input":{%s,"runtimeRef":"agent","cwd":"/work","sessionId":%q%s}}`, metadata, tc.name, tc.fields)
					}
					sendCall(t, conn, tc.name, method, params)
					response := readRPC(t, conn)
					if tc.code != 0 {
						id := fmt.Sprintf("%q", tc.name)
						if tc.code == -32600 {
							id = "null"
						}
						requireRPCError(t, response, tc.code, id, "")
						return
					}
					require.Nil(t, response.Error)
					if method == "session/load" {
						var accepted resource.SessionLoadAccepted
						require.NoError(t, json.Unmarshal(response.Result, &accepted))
						require.NotEmpty(t, accepted.LoadID)
						require.Equal(t, tc.disabled, accepted.Session.Spec.DisableNativeEvents)
						return
					}
					var created resource.SessionCreated
					require.NoError(t, json.Unmarshal(response.Result, &created))
					require.Equal(t, tc.disabled, created.Spec.DisableNativeEvents)
				})
			}
		})
	}
}

func TestRPCSessionArchiveResumeFieldNames(t *testing.T) {
	fixture := newSessionRPCFixture(t, false)
	conn := dialRPC(t, fixture.server, rpcHeaders("test-token"))
	sendText(t, conn, initializeMessage(`"init"`, rpcwire.Version))
	require.Nil(t, readRPC(t, conn).Error)
	sendCall(t, conn, "create", "session/create", `{
		"input":{"metadata":{"namespace":"demo","name":"one","labels":{"Team":"a","team":"b"}},
		"spec":{"runtimeRef":"agent","cwd":"/work"}}
	}`)
	created := readRPC(t, conn)
	require.Nil(t, created.Error)
	var session resource.Session
	require.NoError(t, json.Unmarshal(created.Result, &session))
	require.Equal(t, map[string]string{"Team": "a", "team": "b"}, session.Metadata.Labels)

	const ref = `"session":{"namespace":"demo","name":"one"}`
	reject := func(id, method, params string) {
		t.Run(id, func(t *testing.T) {
			sendCall(t, conn, id, method, params)
			requireRPCError(t, readRPC(t, conn), -32602, fmt.Sprintf("%q", id), "")
		})
	}
	reject("force", "session/archive", `{`+ref+`,"Force":true}`)
	reject("force-alias", "session/archive", `{`+ref+`,"force":false,"FORCE":true}`)
	reject("session", "session/archive", `{"Session":{"namespace":"demo","name":"one"}}`)
	fixture.driver.mu.Lock()
	closes := fixture.driver.closes
	fixture.driver.mu.Unlock()
	require.Zero(t, closes)

	sendCall(t, conn, "archive", "session/archive", `{`+ref+`,"force":true}`)
	archived := readRPC(t, conn)
	require.Nil(t, archived.Error)
	fixture.driver.mu.Lock()
	closes = fixture.driver.closes
	fixture.driver.mu.Unlock()
	require.Equal(t, 1, closes)

	const start = `{` + ref + `,`
	const prompt = `"prompt":{"content":[{"type":"text","text":"hello"}]}`
	reject("legacy-input", "session/resume", start+`"input":{"initialInput":{"content":[{"type":"text","text":"legacy"}]}}}`)
	reject("removed-archive-guard", "session/resume", start+`"requireUnarchived":true,`+prompt+`}`)
	reject("system-prompt", "session/resume", start+`"SystemPrompt":"hello"}`)
	reject("prompt", "session/resume", start+`"Prompt":{"content":[{"type":"text","text":"hello"}]}}`)
	reject("content", "session/resume", start+`"prompt":{"Content":[{"type":"text","text":"hello"}]}}`)
	reject("block", "session/resume", start+`"prompt":{"content":[{"type":"text","Text":"hello"}]}}`)
	reject("annotations", "session/resume", start+`"prompt":{"content":[{"type":"text","text":"hello","annotations":{"Priority":0.5}}]}}`)
	reject("resource", "session/resume", start+`"prompt":{"content":[{"type":"resource","resource":{"URI":"file:///note","text":"hello"}}]}}`)
	reject("icon", "session/resume", start+`"prompt":{"content":[{"type":"resource_link","uri":"file:///note","name":"note","icons":[{"Src":"https://example.org/icon.png"}]}]}}`)

	sendCall(t, conn, "get", "session/get", `{`+ref+`}`)
	got := readRPC(t, conn)
	require.Nil(t, got.Error)
	require.JSONEq(t, string(archived.Result), string(got.Result))
	fixture.driver.mu.Lock()
	resumes, inputs := fixture.driver.plainResumes, len(fixture.driver.resumeInputs)
	fixture.driver.mu.Unlock()
	require.Zero(t, resumes)
	require.Zero(t, inputs)

	sendCall(t, conn, "resume", "session/resume", start+`
		"prompt":{"content":[
			{"type":"text","text":"hello","annotations":{"priority":0.5}},
			{"type":"resource","resource":{"uri":"file:///note","text":"hello","mimeType":"text/plain"}},
			{"type":"resource_link","uri":"file:///note","name":"note","icons":[{"src":"https://example.org/icon.png"}]}
		]}
	}`)
	response := readRPC(t, conn)
	require.Nil(t, response.Error)
	var resumed resource.SessionTransition
	require.NoError(t, json.Unmarshal(response.Result, &resumed))
	require.False(t, resumed.Spec.Archived)
	require.NotNil(t, resumed.PromptReceipt)
}

func TestRPCSessionLifecycleHistoryAndExplicitReferences(t *testing.T) {
	fixture := newSessionRPCFixture(t, false)
	conn := dialRPC(t, fixture.server, rpcHeaders("test-token"))
	sendText(t, conn, initializeMessage(`"init"`, rpcwire.Version))
	require.Nil(t, readRPC(t, conn).Error)

	sendCall(t, conn, "create-input", "session/create", `{
		"input":{
			"metadata":{"namespace":"demo","name":"one"},
			"spec":{"runtimeRef":"agent","cwd":"/work","tools":{"elicitation":false}},
			"initialInput":{"content":[{"type":"text","text":"explicit create"}]}
		}
	}`)
	createdResponse := readRPC(t, conn)
	require.Nil(t, createdResponse.Error)
	require.Contains(t, string(createdResponse.Result), `"tools":{"elicitation":false}`)
	require.Contains(t, string(createdResponse.Result), `"capabilities":{}`)
	require.Contains(t, string(createdResponse.Result), `"effectiveTools":{"elicitation":false,"restrictLocal":false}`)
	require.NotContains(t, string(createdResponse.Result), `"effectiveFeatures"`)
	var created resource.SessionCreated
	require.NoError(t, json.Unmarshal(createdResponse.Result, &created))
	require.Equal(t, "demo", created.Metadata.Namespace)
	require.Equal(t, "one", created.Metadata.Name)
	require.NotEmpty(t, created.Status.SessionID)
	require.Equal(t, created.Metadata.UID, created.Status.SessionID)
	require.Equal(t, "native/1 ?#", created.Status.NativeID)
	require.NotEqual(t, created.Status.NativeID, created.Status.SessionID)
	require.Equal(t, &agent.EffectiveTools{}, created.Status.EffectiveTools)
	require.NotNil(t, created.InitialInputReceipt)
	require.Equal(t, "resume-submission", created.InitialInputReceipt.Submission)
	require.NotEmpty(t, created.InitialInputReceipt.InputID)
	require.Equal(t, runtime.Bool(true), created.InitialInputReceipt.Acceptance.Sent)
	fixture.driver.mu.Lock()
	require.Empty(t, fixture.driver.openInputs)
	require.Len(t, fixture.driver.resumeInputs, 1)
	require.Equal(t, "explicit create", fixture.driver.resumeInputs[0].Content[0].Text.Text)
	fixture.driver.mu.Unlock()

	sendCall(t, conn, "create-empty", "session/create", `{
		"input":{"metadata":{"namespace":"demo","name":"two"},"spec":{"runtimeRef":"agent","cwd":"/work"}}
	}`)
	require.Nil(t, readRPC(t, conn).Error)
	fixture.driver.mu.Lock()
	require.Equal(t, 2, fixture.driver.plainOpens)
	fixture.driver.mu.Unlock()

	sendCall(t, conn, "get-id", "session/get", fmt.Sprintf(`{"session":{"sessionId":%q}}`, created.Status.SessionID))
	byID := readRPC(t, conn)
	require.Nil(t, byID.Error)
	var gotByID resource.Session
	require.NoError(t, json.Unmarshal(byID.Result, &gotByID))
	require.Equal(t, created.Session, gotByID)
	require.NotContains(t, string(byID.Result), "initialInputReceipt")

	sendCall(t, conn, "get-name", "session/get", `{"session":{"namespace":"demo","name":"one"}}`)
	byName := readRPC(t, conn)
	require.Nil(t, byName.Error)
	var gotByName resource.Session
	require.NoError(t, json.Unmarshal(byName.Result, &gotByName))
	require.Equal(t, created.Session, gotByName)

	sendCall(t, conn, "list-first", "session/list", `{"query":{"namespace":"demo","page":{"limit":1}}}`)
	firstList := readRPC(t, conn)
	require.Nil(t, firstList.Error)
	var firstPage resource.SessionPage
	require.NoError(t, json.Unmarshal(firstList.Result, &firstPage))
	require.Len(t, firstPage.Items, 1)
	require.NotEmpty(t, firstPage.Next)

	sendCall(t, conn, "list-next", "session/list", fmt.Sprintf(`{"query":{"namespace":"demo","page":{"after":%q,"limit":1}}}`, firstPage.Next))
	secondList := readRPC(t, conn)
	require.Nil(t, secondList.Error)
	var secondPage resource.SessionPage
	require.NoError(t, json.Unmarshal(secondList.Result, &secondPage))
	require.Len(t, secondPage.Items, 1)
	require.NotEqual(t, firstPage.Items[0].Status.SessionID, secondPage.Items[0].Status.SessionID)

	sendCall(t, conn, "close-name", "session/close", `{"session":{"namespace":"demo","name":"one"}}`)
	closedResponse := readRPC(t, conn)
	require.Nil(t, closedResponse.Error)
	var closed resource.Session
	require.NoError(t, json.Unmarshal(closedResponse.Result, &closed))
	require.Equal(t, events.SessionState("offline"), closed.Status.State)

	sendCall(t, conn, "archive-before-resume", "session/archive", fmt.Sprintf(`{"session":{"sessionId":%q}}`, created.Status.SessionID))
	require.Nil(t, readRPC(t, conn).Error)

	resumeParams := fmt.Sprintf(`{
		"session":{"sessionId":%q},
		"prompt":{"content":[{"type":"text","text":"explicit resume"}]}
	}`, created.Status.SessionID)
	sendCall(t, conn, "resume-input", "session/resume", resumeParams)
	resumedResponse := readRPC(t, conn)
	require.Nil(t, resumedResponse.Error)
	var resumed resource.SessionTransition
	require.NoError(t, json.Unmarshal(resumedResponse.Result, &resumed))
	require.Equal(t, created.Status.SessionID, resumed.Status.SessionID)
	require.Equal(t, created.Metadata.UID, resumed.Metadata.UID)
	require.Equal(t, created.Status.NativeID, resumed.Status.NativeID)
	require.False(t, resumed.Spec.Archived)
	require.NotNil(t, resumed.PromptReceipt)
	require.Equal(t, "resume-submission", resumed.PromptReceipt.Submission)
	require.True(t, runtime.ValidInputID(resumed.PromptReceipt.InputID))
	var resumeFields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(resumedResponse.Result, &resumeFields))
	require.Len(t, resumeFields, 2)
	require.Contains(t, resumeFields, "session")
	require.Contains(t, resumeFields, "promptReceipt")
	t.Logf("resume params: %s; result: %s", resumeParams, resumedResponse.Result)
	fixture.driver.mu.Lock()
	require.Len(t, fixture.driver.resumeInputs, 2)
	require.Equal(t, "explicit resume", fixture.driver.resumeInputs[1].Content[0].Text.Text)
	require.Equal(t, resumed.PromptReceipt.InputID, fixture.driver.resumeInputs[1].InputID)
	fixture.driver.mu.Unlock()

	event, err := events.NewEvent(events.EventBase{
		EventID: uuid.NewString(), Namespace: "demo", SessionName: "one", SessionID: created.Status.SessionID,
		ItemID: "stored", Time: time.Now().UTC(), Meta: map[string]any{"large": json.Number("9007199254740993")},
	}, events.AgentMessage{MessageID: "stored", Content: []events.ContentBlock{events.Text("stored")}}, events.NewSource())
	require.NoError(t, err)
	_, err = fixture.store.Events.Append(created.Status.SessionID, []events.SessionEvent{event})
	require.NoError(t, err)

	sendCall(t, conn, "archive", "session/archive", `{"session":{"namespace":"demo","name":"one"}}`)
	archiveResponse := readRPC(t, conn)
	require.Nil(t, archiveResponse.Error)
	var archived resource.Session
	require.NoError(t, json.Unmarshal(archiveResponse.Result, &archived))
	require.True(t, archived.Spec.Archived)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(archiveResponse.Result, &fields))
	require.NotContains(t, fields, "archived")
	require.EqualValues(t, "offline", archived.Status.State)
	require.Equal(t, resumed.Metadata.Generation, archived.Metadata.Generation)
	require.NotEqual(t, resumed.Metadata.ResourceVersion, archived.Metadata.ResourceVersion)

	sendCall(t, conn, "history", "session/history", fmt.Sprintf(`{
		"session":{"sessionId":%q},
		"query":{"types":["agent.message"],"limit":1}
	}`, created.Status.SessionID))
	historyResponse := readRPC(t, conn)
	require.Nil(t, historyResponse.Error)
	var history store.HistoryPage
	require.NoError(t, json.Unmarshal(historyResponse.Result, &history))
	require.Len(t, history.Events, 1)
	require.NotNil(t, history.SyncedEventID)
	require.Contains(t, string(historyResponse.Result), `"large":9007199254740993`)

	sendCall(t, conn, "unarchive", "session/unarchive", fmt.Sprintf(`{"session":{"sessionId":%q}}`, created.Status.SessionID))
	unarchiveResponse := readRPC(t, conn)
	require.Nil(t, unarchiveResponse.Error)
	require.Contains(t, string(unarchiveResponse.Result), `"archived":false`)

	sendCall(t, conn, "close-id", "session/close", fmt.Sprintf(`{"session":{"sessionId":%q}}`, created.Status.SessionID))
	require.Nil(t, readRPC(t, conn).Error)
	sendCall(t, conn, "resume-plain", "session/resume", fmt.Sprintf(`{"session":{"sessionId":%q}}`, created.Status.SessionID))
	plain := readRPC(t, conn)
	require.Nil(t, plain.Error)
	require.NoError(t, json.Unmarshal(plain.Result, &resumed))
	var plainFields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(plain.Result, &plainFields))
	require.Len(t, plainFields, 1)
	require.Contains(t, plainFields, "session")
	fixture.driver.mu.Lock()
	require.Len(t, fixture.driver.resumeInputs, 2)
	require.Equal(t, 2, fixture.driver.plainResumes)
	fixture.driver.mu.Unlock()

	fixedParams := fmt.Sprintf(`{"session":{"sessionId":%q},"prompt":{"content":[{"type":"text","text":"fixed resume"}],"inputId":"resume-fixed"}}`, created.Status.SessionID)
	var firstReceipt *runtime.InputReceipt
	for _, requestID := range []string{"fixed-resume", "retry-resume"} {
		sendCall(t, conn, requestID, "session/resume", fixedParams)
		response := readRPC(t, conn)
		require.Nil(t, response.Error)
		var transition resource.SessionTransition
		require.NoError(t, json.Unmarshal(response.Result, &transition))
		require.Nil(t, transition.PromptError)
		require.NotNil(t, transition.PromptReceipt)
		require.Equal(t, "resume-fixed", transition.PromptReceipt.InputID)
		if firstReceipt == nil {
			firstReceipt = transition.PromptReceipt
		}
		require.Equal(t, firstReceipt, transition.PromptReceipt)
	}
	fixture.driver.mu.Lock()
	defer fixture.driver.mu.Unlock()
	require.Len(t, fixture.driver.resumeInputs, 3)
	require.Equal(t, "resume-fixed", fixture.driver.resumeInputs[2].InputID)
	t.Log("resume fixed inputId: identical receipts; one additional driver send")
}

func TestRPCSessionResumeRejectsExplicitInvalidPromptID(t *testing.T) {
	for _, example := range []struct {
		name string
		id   string
	}{
		{"null", "null"},
		{"empty", `""`},
		{"number", "42"},
		{"invalid-character", `"bad id"`},
		{"too-long", strconv.Quote(strings.Repeat("a", 129))},
	} {
		t.Run(example.name, func(t *testing.T) {
			fixture := newSessionRPCFixture(t, false)
			conn := dialRPC(t, fixture.server, rpcHeaders("test-token"))
			sendText(t, conn, initializeMessage(`"init"`, rpcwire.Version))
			require.Nil(t, readRPC(t, conn).Error)
			sendCall(t, conn, "create", "session/create", `{"input":{"metadata":{"namespace":"demo","name":"one"},"spec":{"runtimeRef":"agent","cwd":"/work"}}}`)
			require.Nil(t, readRPC(t, conn).Error)
			const ref = `{"session":{"namespace":"demo","name":"one"}}`
			sendCall(t, conn, "archive", "session/archive", ref)
			require.Nil(t, readRPC(t, conn).Error)
			sendCall(t, conn, "before", "session/get", ref)
			before := readRPC(t, conn)
			require.Nil(t, before.Error)
			require.Contains(t, string(before.Result), `"archived":true`)
			require.Contains(t, string(before.Result), `"state":"offline"`)

			params := fmt.Sprintf(`{"session":{"namespace":"demo","name":"one"},"prompt":{"content":[{"type":"text","text":"must not send"}],"inputId":%s}}`, example.id)
			sendCall(t, conn, "invalid", "session/resume", params)
			response := readRPC(t, conn)
			sendCall(t, conn, "after", "session/get", ref)
			after := readRPC(t, conn)
			require.Nil(t, after.Error)
			fixture.driver.mu.Lock()
			resumes, prompts := fixture.driver.plainResumes, fixture.driver.prompts
			fixture.driver.mu.Unlock()
			encodedError, err := json.Marshal(response.Error)
			require.NoError(t, err)
			t.Logf("resume params=%s error=%s result=%s resumes=%d sends=%d snapshotUnchanged=%t", params, encodedError, response.Result, resumes, prompts, string(before.Result) == string(after.Result))
			require.NotNil(t, response.Error)
			require.EqualValues(t, -32602, response.Error.Code)
			require.Contains(t, []string{"", "null"}, string(response.Result))
			require.JSONEq(t, string(before.Result), string(after.Result))
			require.Zero(t, resumes)
			require.Zero(t, prompts)
		})
	}
}

func rpcTestSessionID(nativeID string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(nativeID)).String()
}

func rpcFixtureOwner(t *testing.T, fixture *sessionRPCFixture) resource.SessionRecovery {
	t.Helper()
	owner, err := fixture.store.Meta.GetRuntime("agent")
	require.NoError(t, err)
	return resource.SessionRecovery{RuntimeUID: owner.Metadata.UID}
}

func TestRPCSessionHistoryDirection(t *testing.T) {
	sessionID := rpcTestSessionID("history")
	fixture := newSessionRPCFixture(t, false)
	_, err := fixture.store.Meta.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "history"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/work"}},
		Status:   resource.SessionStatus{SessionID: sessionID, NativeID: "history", State: events.SessionState("offline")},
	})
	require.NoError(t, err)
	conn := dialRPC(t, fixture.server, rpcHeaders("test-token"))
	sendText(t, conn, initializeMessage(`"init"`, rpcwire.Version))
	require.Nil(t, readRPC(t, conn).Error)

	sendCall(t, conn, "legacy-empty", "session/history", fmt.Sprintf(`{"session":{"sessionId":%q}}`, sessionID))
	legacy := readRPC(t, conn)
	require.Nil(t, legacy.Error)
	require.JSONEq(t, `{"events":[],"syncedEventId":null}`, string(legacy.Result))

	pageID := 0
	readPage := func(request string) store.HistoryPage {
		t.Helper()
		pageID++
		sendCall(t, conn, fmt.Sprintf("history-%d", pageID), "session/history", fmt.Sprintf(`{"session":{"sessionId":%q},"query":%s}`, sessionID, request))
		response := readRPC(t, conn)
		require.Nil(t, response.Error)
		var page store.HistoryPage
		require.NoError(t, json.Unmarshal(response.Result, &page))
		return page
	}
	empty := readPage(`{"order":"desc"}`)
	require.Empty(t, empty.Events)
	require.NotEmpty(t, empty.ResumeAfter)

	facts := make([]events.SessionEvent, 2)
	for i := range facts {
		facts[i], err = events.NewEvent(events.EventBase{
			EventID: uuid.NewString(), Namespace: "demo", SessionName: "history", SessionID: sessionID,
			ItemID: fmt.Sprintf("history-%d", i), Time: time.Unix(100, 0).UTC(),
		}, events.AgentMessage{MessageID: "history", Content: []events.ContentBlock{events.Text("stored")}}, events.NewSource())
		require.NoError(t, err)
	}
	_, err = fixture.store.Events.Append(sessionID, facts)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		progress, err := fixture.store.Events.GetSyncProgress(sessionID)
		return err == nil && progress != nil && *progress == facts[1].EventID
	}, 3*time.Second, 10*time.Millisecond)

	asc := readPage(fmt.Sprintf(`{"order":"asc","after":%q}`, empty.ResumeAfter))
	require.Len(t, asc.Events, 2)
	require.Equal(t, []string{facts[0].EventID, facts[1].EventID}, []string{asc.Events[0].EventID, asc.Events[1].EventID})
	require.Empty(t, asc.Next)
	require.NotEmpty(t, asc.ResumeAfter)

	desc := readPage(`{"order":"desc","limit":1}`)
	require.Len(t, desc.Events, 1)
	require.Equal(t, facts[1].EventID, desc.Events[0].EventID)
	require.Equal(t, asc.ResumeAfter, desc.ResumeAfter)
	require.NotEmpty(t, desc.Next)
	revision := facts[0]
	revision.EventID = uuid.NewString()
	_, err = fixture.store.Events.Append(sessionID, []events.SessionEvent{revision})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		progress, err := fixture.store.Events.GetSyncProgress(sessionID)
		return err == nil && progress != nil && *progress == revision.EventID
	}, 3*time.Second, 10*time.Millisecond)
	tail := readPage(fmt.Sprintf(`{"order":"asc","after":%q}`, asc.ResumeAfter))
	require.Empty(t, tail.Events)
	require.Equal(t, &revision.EventID, tail.SyncedEventID)
	older := readPage(fmt.Sprintf(`{"order":"desc","after":%q}`, desc.Next))
	require.Len(t, older.Events, 1)
	require.Equal(t, revision.EventID, older.Events[0].EventID)
	require.Empty(t, older.ResumeAfter)

	sendCall(t, conn, "wrong-direction", "session/history",
		fmt.Sprintf(`{"session":{"sessionId":%q},"query":{"order":"asc","after":%q}}`, sessionID, desc.Next))
	requireServiceRPCError(t, readRPC(t, conn), "invalid_argument", "invalid_request")
}

func TestRPCSessionResumeBusinessErrorShape(t *testing.T) {
	fixture := newSessionRPCFixture(t, false)
	fixture.driver.mu.Lock()
	fixture.driver.resumeErr = errors.Join(runtime.ErrResourcesReleased, runtime.ErrRecoveryMaterialMissing, errors.New("/private/native/path"))
	fixture.driver.mu.Unlock()
	_, err := fixture.store.Meta.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "detached"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/work"}},
		Status:   resource.SessionStatus{SessionID: rpcTestSessionID("detached"), NativeID: "detached", State: events.Unknown},
		Recovery: rpcFixtureOwner(t, fixture),
	})
	require.NoError(t, err)
	conn := dialRPC(t, fixture.server, rpcHeaders("test-token"))
	sendText(t, conn, initializeMessage(`"init"`, rpcwire.Version))
	require.Nil(t, readRPC(t, conn).Error)
	sendCall(t, conn, "resume", "session/resume", fmt.Sprintf(`{"session":{"sessionId":%q}}`, rpcTestSessionID("detached")))
	response := readRPC(t, conn)
	requireRPCError(t, response, -32000, `"resume"`, runtime.ResumeReasonRecoveryMaterialMissing)
	require.Empty(t, response.Result)
	var data map[string]string
	require.NoError(t, json.Unmarshal(response.Error.Data, &data))
	require.Equal(t, map[string]string{
		"code": "conflict", "reason": runtime.ResumeReasonRecoveryMaterialMissing,
		"message": "Recovery material for the original session is missing",
	}, data)
}

func TestRPCSessionClosePrecondition(t *testing.T) {
	fixture := newSessionRPCFixture(t, false)
	created, err := fixture.svc.CreateSession(t.Context(), resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "conditional"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/work"}},
	})
	require.NoError(t, err)
	changed, err := fixture.svc.ArchiveSession(resource.SessionRef{SessionID: created.Status.SessionID})
	require.NoError(t, err)

	conn := dialRPC(t, fixture.server, rpcHeaders("test-token"))
	sendText(t, conn, initializeMessage(`"init"`, rpcwire.Version))
	require.Nil(t, readRPC(t, conn).Error)

	sendCall(t, conn, "stale-close", "session/close", fmt.Sprintf(`{
		"session":{"sessionId":%q},
		"precondition":{"resourceVersion":%q}
	}`, created.Status.SessionID, created.Metadata.ResourceVersion))
	requireServiceRPCError(t, readRPC(t, conn), "conflict", "session_resource_version_conflict")

	sendCall(t, conn, "conditional-close", "session/close", fmt.Sprintf(`{
		"session":{"sessionId":%q},
		"precondition":{"resourceVersion":%q}
	}`, changed.Status.SessionID, changed.Metadata.ResourceVersion))
	response := readRPC(t, conn)
	require.Nil(t, response.Error)
	var closed resource.Session
	require.NoError(t, json.Unmarshal(response.Result, &closed))
	require.Equal(t, events.SessionState("offline"), closed.Status.State)
}

func TestRPCSessionInvalidParamsBusinessErrorsAndKnownMethods(t *testing.T) {
	fixture := newSessionRPCFixture(t, false)

	beforeInit := dialRPC(t, fixture.server, rpcHeaders("test-token"))
	sendCall(t, beforeInit, "before", "session/get", `{"session":{"sessionId":"native/1 ?#"}}`)
	requireRPCError(t, readRPC(t, beforeInit), -32001, `"before"`, "not_initialized")

	conn := dialRPC(t, fixture.server, rpcHeaders("test-token"))
	sendText(t, conn, initializeMessage(`"init"`, rpcwire.Version))
	require.Nil(t, readRPC(t, conn).Error)

	for _, test := range []struct {
		name   string
		method string
		params string
	}{
		{name: "create missing input", method: "session/create", params: `{}`},
		{name: "create null input", method: "session/create", params: `{"input":null}`},
		{name: "create missing metadata", method: "session/create", params: `{"input":{"spec":{"runtimeRef":"agent","cwd":"/work"}}}`},
		{name: "create missing name", method: "session/create", params: `{"input":{"metadata":{"namespace":"demo"},"spec":{"runtimeRef":"agent","cwd":"/work"}}}`},
		{name: "create readonly metadata", method: "session/create", params: `{"input":{"metadata":{"namespace":"demo","name":"bad","uid":"system"},"spec":{"runtimeRef":"agent","cwd":"/work"}}}`},
		{name: "create retired tool field", method: "session/create", params: `{"input":{"metadata":{"namespace":"demo","name":"bad"},"spec":{"runtimeRef":"agent","cwd":"/work","tools":{"agentQuestions":false}}}}`},
		{name: "create readonly status", method: "session/create", params: `{"input":{"metadata":{"namespace":"demo","name":"bad"},"spec":{"runtimeRef":"agent","cwd":"/work"},"status":{}}}`},
		{name: "create readonly archive", method: "session/create", params: `{"input":{"metadata":{"namespace":"demo","name":"bad"},"spec":{"runtimeRef":"agent","cwd":"/work"},"archived":true}}`},
		{name: "create readonly spec archive", method: "session/create", params: `{"input":{"metadata":{"namespace":"demo","name":"bad"},"spec":{"runtimeRef":"agent","cwd":"/work","archived":false}}}`},
		{name: "create null spec", method: "session/create", params: `{"input":{"metadata":{"namespace":"demo","name":"bad"},"spec":null}}`},
		{name: "create null initial input", method: "session/create", params: `{"input":{"metadata":{"namespace":"demo","name":"bad"},"spec":{"runtimeRef":"agent","cwd":"/work"},"initialInput":null}}`},
		{name: "get missing session", method: "session/get", params: `{}`},
		{name: "get null session", method: "session/get", params: `{"session":null}`},
		{name: "get mixed union", method: "session/get", params: `{"session":{"sessionId":"native","namespace":"demo","name":"one"}}`},
		{name: "get partial name union", method: "session/get", params: `{"session":{"namespace":"demo"}}`},
		{name: "get null id", method: "session/get", params: `{"session":{"sessionId":null}}`},
		{name: "get empty id", method: "session/get", params: `{"session":{"sessionId":""}}`},
		{name: "get unknown ref field", method: "session/get", params: `{"session":{"sessionId":"native","extra":true}}`},
		{name: "list readonly session id", method: "session/list", params: `{"query":{"sessionId":"native"}}`},
		{name: "list unknown query field", method: "session/list", params: `{"query":{"kind":"one"}}`},
		{name: "list null query", method: "session/list", params: `{"query":null}`},
		{name: "list invalid archive filter", method: "session/list", params: `{"query":{"archive":"archived"}}`},
		{name: "list null archive filter", method: "session/list", params: `{"query":{"archive":null}}`},
		{name: "list invalid state filter", method: "session/list", params: `{"query":{"state":"archived"}}`},
		{name: "archive null force", method: "session/archive", params: `{"session":{"sessionId":"native"},"force":null}`},
		{name: "unarchive force", method: "session/unarchive", params: `{"session":{"sessionId":"native"},"force":true}`},
		{name: "archive missing reference", method: "session/archive", params: `{}`},
		{name: "unarchive mixed reference", method: "session/unarchive", params: `{"session":{"sessionId":"native","namespace":"demo","name":"one"}}`},
		{name: "list unknown page field", method: "session/list", params: `{"query":{"page":{"kind":"one"}}}`},
		{name: "list zero limit", method: "session/list", params: `{"query":{"page":{"limit":0}}}`},
		{name: "resume null input", method: "session/resume", params: `{"session":{"sessionId":"native"},"input":null}`},
		{name: "resume null system prompt", method: "session/resume", params: `{"session":{"sessionId":"native"},"systemPrompt":null}`},
		{name: "resume lone surrogate in system prompt", method: "session/resume", params: `{"session":{"sessionId":"native"},"systemPrompt":"\ud800"}`},
		{name: "resume null initial input", method: "session/resume", params: `{"session":{"sessionId":"native"},"prompt":null}`},
		{name: "resume unknown input field", method: "session/resume", params: `{"session":{"sessionId":"native"},"prompt":{"input":"text"}}`},
		{name: "close unknown field", method: "session/close", params: `{"session":{"sessionId":"native"},"wait":true}`},
		{name: "load missing input", method: "session/load", params: `{}`},
		{name: "load null input", method: "session/load", params: `{"input":null}`},
		{name: "load readonly metadata", method: "session/load", params: `{"input":{"metadata":{"namespace":"demo","name":"loaded","uid":"system"},"runtimeRef":"agent","cwd":"/work","sessionId":"native"}}`},
		{name: "load retired features field", method: "session/load", params: `{"input":{"metadata":{"namespace":"demo","name":"loaded"},"runtimeRef":"agent","cwd":"/work","sessionId":"native","features":{}}}`},
		{name: "load readonly status", method: "session/load", params: `{"input":{"metadata":{"namespace":"demo","name":"loaded"},"runtimeRef":"agent","cwd":"/work","sessionId":"native","status":{}}}`},
		{name: "load missing runtime", method: "session/load", params: `{"input":{"metadata":{"namespace":"demo","name":"loaded"},"cwd":"/work","sessionId":"native"}}`},
		{name: "load missing session id", method: "session/load", params: `{"input":{"metadata":{"namespace":"demo","name":"loaded"},"runtimeRef":"agent","cwd":"/work"}}`},
		{name: "cancel load missing id", method: "session/cancelLoad", params: `{"session":{"sessionId":"native"}}`},
		{name: "cancel load null id", method: "session/cancelLoad", params: `{"session":{"sessionId":"native"},"loadId":null}`},
		{name: "cancel load unknown field", method: "session/cancelLoad", params: `{"session":{"sessionId":"native"},"loadId":"original","force":true}`},
		{name: "history unknown query field", method: "session/history", params: `{"session":{"sessionId":"native"},"query":{"direction":"next"}}`},
		{name: "history empty types", method: "session/history", params: `{"session":{"sessionId":"native"},"query":{"types":[]}}`},
		{name: "history invalid type", method: "session/history", params: `{"session":{"sessionId":"native"},"query":{"types":["made.up"]}}`},
		{name: "history null types", method: "session/history", params: `{"session":{"sessionId":"native"},"query":{"types":null}}`},
		{name: "history zero limit", method: "session/history", params: `{"session":{"sessionId":"native"},"query":{"limit":0}}`},
		{name: "history unknown order", method: "session/history", params: `{"session":{"sessionId":"native"},"query":{"order":"ASC"}}`},
		{name: "history empty order", method: "session/history", params: `{"session":{"sessionId":"native"},"query":{"order":""}}`},
		{name: "history numeric order", method: "session/history", params: `{"session":{"sessionId":"native"},"query":{"order":1}}`},
		{name: "history null order", method: "session/history", params: `{"session":{"sessionId":"native"},"query":{"order":null}}`},
		{name: "rotation with explicit input", method: "session/resume", params: `{"session":{"sessionId":"native"},"credentialRotation":{},"prompt":{"content":[{"type":"text","text":"once"}]}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			id := "invalid-" + test.name
			sendCall(t, conn, id, test.method, test.params)
			requireRPCError(t, readRPC(t, conn), -32602, fmt.Sprintf("%q", id), "")
		})
	}

	sendCall(t, conn, "invalid-id", "session/get", `{"session":{"sessionId":"."}}`)
	requireServiceRPCError(t, readRPC(t, conn), "invalid_argument", "invalid_session_id")

	sendCall(t, conn, "uuid", "session/create", `{"input":{"metadata":{"namespace":"demo","name":"00000000-0000-0000-0000-000000000000"},"spec":{"runtimeRef":"agent","cwd":"/work"}}}`)
	requireServiceRPCError(t, readRPC(t, conn), "invalid_argument", "session_name_is_uuid")

	sendCall(t, conn, "seed", "session/create", `{"input":{"metadata":{"namespace":"demo","name":"duplicate"},"spec":{"runtimeRef":"agent","cwd":"/work"}}}`)
	require.Nil(t, readRPC(t, conn).Error)
	sendCall(t, conn, "duplicate", "session/create", `{"input":{"metadata":{"namespace":"demo","name":"duplicate"},"spec":{"runtimeRef":"agent","cwd":"/work"}}}`)
	requireServiceRPCError(t, readRPC(t, conn), "conflict", "resource_conflict")

	sendCall(t, conn, "unknown-method", "session.unknown", `{}`)
	requireRPCError(t, readRPC(t, conn), -32601, `"unknown-method"`, "")
}

type blockingSessionAPI struct {
	transport.API
	entered chan struct{}
	release chan struct{}
}

func (a *blockingSessionAPI) CreateSessionWithInput(context.Context, resource.SessionCreateInput) (resource.SessionCreated, error) {
	select {
	case a.entered <- struct{}{}:
	default:
	}
	<-a.release
	return resource.SessionCreated{Status: resource.SessionStatus{SessionID: "slow"}}, nil
}

func (*blockingSessionAPI) ListSessions(resource.SessionQuery) (resource.SessionPage, error) {
	return resource.SessionPage{Items: []resource.Session{}}, nil
}

func TestRPCSlowSessionCallDoesNotBlockReadLoop(t *testing.T) {
	api := &blockingSessionAPI{entered: make(chan struct{}, 1), release: make(chan struct{})}
	server, err := transport.New(api, withTestWriteTimeout(transport.Options{Token: "test-token"}))
	require.NoError(t, err)
	t.Cleanup(server.Shutdown)
	httpServer := httptest.NewServer(server)
	t.Cleanup(httpServer.Close)

	conn := dialRPC(t, httpServer, rpcHeaders("test-token"))
	sendText(t, conn, initializeMessage(`"init"`, rpcwire.Version))
	require.Nil(t, readRPC(t, conn).Error)

	sendCall(t, conn, "slow", "session/create", `{"input":{"metadata":{"namespace":"demo","name":"slow"},"spec":{"runtimeRef":"agent","cwd":"/work"},"initialInput":{"content":[{"type":"text","text":"slow"}]}}}`)
	select {
	case <-api.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("slow create was not dispatched")
	}

	sendCall(t, conn, "fast", "session/list", `{"query":{"page":{"limit":1}}}`)
	fast := readRPC(t, conn)
	require.Nil(t, fast.Error)
	require.Equal(t, `"fast"`, string(fast.ID))
	require.Contains(t, string(fast.Result), `"items":[]`)

	close(api.release)
	slow := readRPC(t, conn)
	require.Nil(t, slow.Error)
	require.Equal(t, `"slow"`, string(slow.ID))
	require.Contains(t, string(slow.Result), `"sessionId":"slow"`)
}

func TestRPCDrainWaitsForAdmittedCall(t *testing.T) {
	api := &blockingSessionAPI{entered: make(chan struct{}, 1), release: make(chan struct{})}
	server, err := transport.New(api, withTestWriteTimeout(transport.Options{Token: "test-token"}))
	require.NoError(t, err)
	t.Cleanup(server.Shutdown)
	httpServer := httptest.NewServer(server)
	t.Cleanup(httpServer.Close)

	conn := dialRPC(t, httpServer, rpcHeaders("test-token"))
	sendText(t, conn, initializeMessage(`"init"`, rpcwire.Version))
	require.Nil(t, readRPC(t, conn).Error)

	sendCall(t, conn, "slow", "session/create", `{"input":{"metadata":{"namespace":"demo","name":"slow"},"spec":{"runtimeRef":"agent","cwd":"/work"},"initialInput":{"content":[{"type":"text","text":"slow"}]}}}`)
	select {
	case <-api.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("slow create was not admitted")
	}

	drained := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		drained <- server.DrainAndClose(ctx)
	}()
	select {
	case err := <-drained:
		close(api.release)
		t.Fatalf("DrainAndClose returned while an admitted call was still running: %v", err)
	case <-time.After(150 * time.Millisecond):
	}

	close(api.release)
	slow := readRPC(t, conn)
	require.Nil(t, slow.Error)
	require.Equal(t, `"slow"`, string(slow.ID))
	select {
	case err := <-drained:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("DrainAndClose did not finish after the admitted call completed")
	}
}

func TestRPCSessionLoadReturnsAcceptanceWhileNativeLoadContinues(t *testing.T) {
	fixture := newSessionRPCFixture(t, true)
	_, err := fixture.svc.StartRuntime(t.Context(), "agent")
	require.NoError(t, err)
	conn := dialRPC(t, fixture.server, rpcHeaders("test-token"))
	sendText(t, conn, initializeMessage(`"init"`, rpcwire.Version))
	require.Nil(t, readRPC(t, conn).Error)

	sendCall(t, conn, "load", "session/load", `{
		"input":{
			"metadata":{"namespace":"demo","name":"loaded","annotations":{"notes":"  imported\n"},"labels":{"example.org/source":"native"}},
			"runtimeRef":"agent",
			"cwd":"/work",
			"sessionId":"native/load ?#",
			"tools":{}
		}
	}`)
	accepted := readRPC(t, conn)
	require.Nil(t, accepted.Error)
	var receipt resource.SessionLoadAccepted
	require.NoError(t, json.Unmarshal(accepted.Result, &receipt))
	require.NotEmpty(t, receipt.LoadID)
	require.Equal(t, "native/load ?#", receipt.Session.Status.NativeID)
	require.Equal(t, receipt.Session.Metadata.UID, receipt.Session.Status.SessionID)
	require.NotEqual(t, receipt.Session.Status.NativeID, receipt.Session.Status.SessionID)
	require.Equal(t, map[string]string{"notes": "  imported\n"}, receipt.Session.Metadata.Annotations)
	require.Equal(t, map[string]string{"example.org/source": "native"}, receipt.Session.Metadata.Labels)
	require.Equal(t, events.SessionState("opening"), receipt.Session.Status.State)
	require.NotNil(t, receipt.Session.Status.HistoryLoad)
	require.Equal(t, "accepted", receipt.Session.Status.HistoryLoad.Phase)

	select {
	case <-fixture.driver.loadEntry:
	case <-time.After(2 * time.Second):
		t.Fatal("native load did not start")
	}

	sendCall(t, conn, "during-load", "session/get", `{"session":{"namespace":"demo","name":"loaded"}}`)
	duringLoad := readRPC(t, conn)
	require.Nil(t, duringLoad.Error)
	require.Contains(t, string(duringLoad.Result), `"phase":"accepted"`)
	var loaded resource.Session
	require.NoError(t, json.Unmarshal(duringLoad.Result, &loaded))
	require.Equal(t, receipt.Session.Metadata.Annotations, loaded.Metadata.Annotations)
	require.Equal(t, receipt.Session.Metadata.Labels, loaded.Metadata.Labels)
	require.Equal(t, receipt.Session.Status.SessionID, loaded.Status.SessionID)

	sendCall(t, conn, "duplicate-load", "session/load", `{"input":{"metadata":{"namespace":"demo","name":"elsewhere"},"runtimeRef":"agent","cwd":"/work","sessionId":"native/load ?#"}}`)
	requireServiceRPCError(t, readRPC(t, conn), "conflict", "resource_conflict")

	sendCall(t, conn, "cancel", "session/cancelLoad", fmt.Sprintf(`{"session":{"sessionId":%q},"loadId":%q}`, receipt.Session.Status.SessionID, receipt.LoadID))
	canceled := readRPC(t, conn)
	require.Nil(t, canceled.Error)
	var status resource.HistoryLoadStatus
	require.NoError(t, json.Unmarshal(canceled.Result, &status))
	require.Equal(t, "canceled", status.Phase)

	closeSignal(fixture.driver.loadRelease)
}

func (d *sessionRPCDriver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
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

func TestRPCConcurrentPlainResume(t *testing.T) {
	for _, initial := range []events.SessionState{"offline", events.Unknown} {
		t.Run(string(initial), func(t *testing.T) {
			f := newSessionRPCFixture(t, false)
			d := f.driver
			d.resumeGate = make(chan struct{})
			d.closeGate = make(chan struct{})
			defer closeSignal(d.resumeGate)
			defer closeSignal(d.closeGate)
			original, err := f.store.Meta.CreateSession(resource.Session{
				Metadata: resource.Metadata{Namespace: "demo", Name: "shared"},
				Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir(), SystemPrompt: "saved"}},
				Status:   resource.SessionStatus{SessionID: rpcTestSessionID("shared-id"), NativeID: "shared-id", State: initial},
				Recovery: rpcFixtureOwner(t, f),
			})
			require.NoError(t, err)
			ref := resource.SessionRef{SessionID: original.Status.SessionID}
			conn := dialRPC(t, f.server, rpcHeaders("test-token"))
			sendText(t, conn, initializeMessage(`"init"`, rpcwire.Version))
			require.Nil(t, readRPC(t, conn).Error)
			waitState := func(state events.SessionState) {
				t.Helper()
				require.Eventually(t, func() bool {
					r, err := f.svc.GetSession(ref)
					return err == nil && r.Status.State == state
				}, 3*time.Second, time.Millisecond)
			}
			byID := fmt.Sprintf(`{"session":{"sessionId":%q},"systemPrompt":"first"}`, ref.SessionID)
			const byName = `{"session":{"namespace":"demo","name":"shared"},"systemPrompt":"ignored"}`
			requestID := 0
			batch := func() {
				t.Helper()
				for range 5 {
					requestID++
					sendCall(t, conn, strconv.Itoa(requestID), "session/resume", byName)
				}
			}
			check := func(count int, state events.SessionState) {
				t.Helper()
				for range count {
					response := readRPC(t, conn)
					require.Nil(t, response.Error)
					var result resource.SessionTransition
					require.NoError(t, json.Unmarshal(response.Result, &result))
					require.Equal(t, original.Metadata.UID, result.Metadata.UID)
					require.Equal(t, ref.SessionID, result.Status.SessionID)
					require.Equal(t, state, result.Status.State)
					require.Equal(t, original.Spec, result.Spec)
					require.Nil(t, result.PromptReceipt)
				}
			}
			sendCall(t, conn, "owner", "session/resume", byID)
			waitState("opening")
			batch()
			close(d.resumeGate)
			check(6, events.Unknown)
			d.mu.Lock()
			source := d.source
			d.mu.Unlock()
			for _, state := range []events.SessionState{events.Idle, events.Running, events.RequiresAction} {
				event, err := events.NewEvent(events.EventBase{
					EventID: uuid.NewString(), Namespace: "demo", SessionName: "shared", SessionID: original.Status.NativeID, Time: time.Now().UTC(),
				}, events.StateUpdate{State: state}, source)
				require.NoError(t, err)
				require.NoError(t, d.pipe.Send(t.Context(), event))
				waitState(state)
				batch()
				check(5, state)
			}
			done := make(chan error, 1)
			go func() {
				if initial == events.Unknown {
					_, err := f.svc.StopRuntime(t.Context(), "agent")
					done <- err
				} else {
					_, err := f.svc.CloseSession(t.Context(), ref)
					done <- err
				}
			}()
			waitState("closing")
			batch()
			reason := runtime.ResumeReasonOwnerConflict
			if initial == events.Unknown {
				reason = runtime.ResumeReasonRuntimeUnavailable
			}
			for range 5 {
				requireServiceRPCError(t, readRPC(t, conn), "conflict", reason)
			}
			close(d.closeGate)
			require.NoError(t, <-done)
			d.mu.Lock()
			defer d.mu.Unlock()
			require.Equal(t, 1, d.plainResumes)
			require.Equal(t, 1, d.subscriptions)
			require.Equal(t, "first", d.resumePrompt)
			require.Zero(t, d.prompts)
			require.Empty(t, d.resumeInputs)
		})
	}
}

func TestRPCConcurrentResumeInput(t *testing.T) {
	f := newSessionRPCFixture(t, false)
	d := f.driver
	d.resumeGate = make(chan struct{})
	defer closeSignal(d.resumeGate)
	original, err := f.store.Meta.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "shared"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
		Status:   resource.SessionStatus{SessionID: rpcTestSessionID("shared-id"), NativeID: "shared-id", State: "offline"},
		Recovery: rpcFixtureOwner(t, f),
	})
	require.NoError(t, err)
	conn := dialRPC(t, f.server, rpcHeaders("test-token"))
	sendText(t, conn, initializeMessage(`"init"`, rpcwire.Version))
	require.Nil(t, readRPC(t, conn).Error)
	sendCall(t, conn, "reject", "session/resume", fmt.Sprintf(`{"session":{"sessionId":%q},"prompt":{"content":[{"type":"text","text":"reject"}]}}`, original.Status.SessionID))
	require.Eventually(t, func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.plainResumes == 1
	}, 3*time.Second, time.Millisecond)
	sendCall(t, conn, "accept", "session/resume", `{"session":{"namespace":"demo","name":"shared"},"prompt":{"content":[{"type":"text","text":"accept"}]}}`)
	close(d.resumeGate)
	var ids []string
	for range 2 {
		response := readRPC(t, conn)
		require.Nil(t, response.Error)
		var result resource.SessionTransition
		require.NoError(t, json.Unmarshal(response.Result, &result))
		require.Equal(t, original.Metadata.UID, result.Metadata.UID)
		require.NotNil(t, result.PromptReceipt)
		ids = append(ids, string(response.ID))
		if string(response.ID) == `"reject"` {
			require.NotNil(t, result.PromptError)
			require.Equal(t, "input_not_sent", result.PromptError.Reason)
			require.Equal(t, runtime.Bool(false), result.PromptReceipt.Acceptance.Sent)
			require.NotContains(t, string(response.Result), `"result":""`)
			require.NotContains(t, string(response.Result), `"submission":""`)
		} else {
			require.Nil(t, result.PromptError)
			require.Equal(t, "resume-submission", result.PromptReceipt.Submission)
		}
	}
	require.ElementsMatch(t, []string{`"reject"`, `"accept"`}, ids)
	d.mu.Lock()
	defer d.mu.Unlock()
	require.Equal(t, 1, d.plainResumes)
	require.Equal(t, 2, d.prompts)
}

func TestRPCSessionLastWorkStateReadback(t *testing.T) {
	fixture := newSessionRPCFixture(t, false)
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
		_, err := fixture.store.Meta.CreateSession(resource.Session{
			Metadata: resource.Metadata{Namespace: "demo", Name: seed.name},
			Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/work"}},
			Status:   resource.SessionStatus{SessionID: rpcTestSessionID(seed.sessionID), NativeID: seed.sessionID, State: seed.state, LastWorkState: seed.lastWorkState},
		})
		require.NoError(t, err)
	}

	conn := dialRPC(t, fixture.server, rpcHeaders("test-token"))
	sendText(t, conn, initializeMessage(`"init"`, rpcwire.Version))
	require.Nil(t, readRPC(t, conn).Error)

	assertStatusJSON := func(raw json.RawMessage, want events.SessionState) {
		t.Helper()
		var envelope struct {
			Status map[string]json.RawMessage `json:"status"`
		}
		require.NoError(t, json.Unmarshal(raw, &envelope))
		value, present := envelope.Status["lastWorkState"]
		if want == "" {
			require.False(t, present, "empty lastWorkState must be omitted from JSON: %s", string(raw))
			return
		}
		require.True(t, present, "expected lastWorkState=%q in JSON: %s", want, string(raw))
		require.JSONEq(t, `"`+string(want)+`"`, string(value))
	}

	for _, seed := range seeds {
		for _, ref := range []struct {
			id     string
			params string
		}{
			{id: "get-id-" + seed.name, params: fmt.Sprintf(`{"session":{"sessionId":%q}}`, rpcTestSessionID(seed.sessionID))},
			{id: "get-name-" + seed.name, params: fmt.Sprintf(`{"session":{"namespace":"demo","name":%q}}`, seed.name)},
		} {
			sendCall(t, conn, ref.id, "session/get", ref.params)
			response := readRPC(t, conn)
			require.Nil(t, response.Error)
			assertStatusJSON(response.Result, seed.lastWorkState)
			var got resource.Session
			require.NoError(t, json.Unmarshal(response.Result, &got))
			require.Equal(t, seed.lastWorkState, got.Status.LastWorkState)
		}
	}

	sendCall(t, conn, "list", "session/list", `{"query":{"namespace":"demo"}}`)
	listResponse := readRPC(t, conn)
	require.Nil(t, listResponse.Error)
	var rawPage struct {
		Items []json.RawMessage `json:"items"`
	}
	require.NoError(t, json.Unmarshal(listResponse.Result, &rawPage))
	var page resource.SessionPage
	require.NoError(t, json.Unmarshal(listResponse.Result, &page))
	require.Len(t, rawPage.Items, len(seeds))
	require.Len(t, page.Items, len(seeds))

	wantByID := make(map[string]events.SessionState, len(seeds))
	for _, seed := range seeds {
		wantByID[rpcTestSessionID(seed.sessionID)] = seed.lastWorkState
	}
	for i, item := range page.Items {
		want := wantByID[item.Status.SessionID]
		require.Equal(t, want, item.Status.LastWorkState)
		assertStatusJSON(rawPage.Items[i], want)
	}

	sendCall(t, conn, "create-last-work-state", "session/create", `{"input":{"metadata":{"namespace":"demo","name":"bad"},"spec":{"runtimeRef":"agent","cwd":"/work"},"status":{"lastWorkState":"running"}}}`)
	requireRPCError(t, readRPC(t, conn), -32602, `"create-last-work-state"`, "")
}
