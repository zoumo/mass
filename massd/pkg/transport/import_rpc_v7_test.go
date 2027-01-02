package transport

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	rpc2 "github.com/sourcegraph/jsonrpc2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	eventfile "github.com/zoumo/mass/massd/pkg/eventstore/file"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

type importV7Core struct {
	runtime.Core
	started chan struct{}
	release chan struct{}
	reads   atomic.Int32
}

func (core *importV7Core) ReadImportHistory(ctx context.Context, _ string, _ runtime.SessionSpec) (runtime.ImportHistory, error) {
	if core.reads.Add(1) == 1 {
		close(core.started)
		select {
		case <-ctx.Done():
			return runtime.ImportHistory{}, ctx.Err()
		case <-core.release:
		}
	}
	var result runtime.ImportHistory
	for index := range 125 {
		record := fmt.Sprintf("item-%03d", index)
		result.Facts = append(result.Facts, runtime.ImportFact{
			RecordID: record, ParentID: "turn",
			Payload: agent.AgentMessage{MessageID: record, Content: []agent.ContentBlock{events.Text("same text")}},
		})
	}
	return result, nil
}

type importV7Factory struct {
	lifecycleV7Factory
	cores map[string]*importV7Core
}

type importV7AppendFault struct {
	*eventfile.Store
	fail atomic.Bool
	uid  atomic.Pointer[string]
}

func (history *importV7AppendFault) Append(uid string, records []events.SessionEvent) (*string, error) {
	checkpoint, err := history.Store.Append(uid, records)
	if err == nil && history.fail.Swap(false) {
		history.uid.Store(&uid)
		return nil, runtime.Unavailable("fixture_import_ack_lost")
	}
	return checkpoint, err
}

func (factory importV7Factory) New(name string, _ runtime.Config) (runtime.Core, error) {
	return factory.cores[name], nil
}

type importResumeV7Driver struct {
	*lifecycleV7Driver
	owner chan runtime.SessionInfo
}

func (driver *importResumeV7Driver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	info, err := driver.lifecycleV7Driver.Open(ctx, address, request)
	if err == nil {
		info.HistoryCoverage = &agent.HistoryCoverageReport{Status: agent.HistoryCoverageGap, GapReason: "delivery_boundary_unverified"}
		driver.owner <- info
	}
	return info, err
}

func TestImportV7RPCReservationsAndResume(t *testing.T) {
	driver := &importResumeV7Driver{
		lifecycleV7Driver: &lifecycleV7Driver{promptV7TestDriver: newPromptV7TestDriver("original"), requests: make(chan runtime.OpenRequest, 2)},
		owner:             make(chan runtime.SessionInfo, 1),
	}
	reader := &importV7Core{Core: runtimefixture.New(driver), started: make(chan struct{}), release: make(chan struct{})}
	api, _, _ := newObserveV7Fixture(t, "sqlite", map[string]runtime.CoreFactory{
		"codex": importV7Factory{cores: map[string]*importV7Core{
			"agent": reader, "other": {Core: runtimefixture.New(newPromptV7TestDriver("other")), started: make(chan struct{}), release: make(chan struct{})},
		}},
	})
	addPromptV7TestRuntime(t, api, "agent", "codex")
	addPromptV7TestRuntime(t, api, "other", "codex")
	_, err := api.StartRuntime(t.Context(), "agent")
	require.NoError(t, err)
	_, err = api.StartRuntime(t.Context(), "other")
	require.NoError(t, err)
	endpoint := servePromptV7Test(t, api)
	request := func(name, runtimeName, id string) string {
		return fmt.Sprintf(`{"metadata":{"namespace":"demo","name":%q},"spec":{"runtimeRef":{"name":%q},"cwd":"/remote","disableNativeEvents":true},"sessionId":%q}`, name, runtimeName, id)
	}
	first, observer := dialPromptV7Test(t, endpoint), dialPromptV7Test(t, endpoint)
	valid := request("imported", "agent", "original")
	for _, invalid := range []string{
		valid[:len(valid)-1] + `,"loadId":"old"}`,
		valid[:len(valid)-1] + `,"prompt":null}`,
		request("imported", "agent", ""),
		`{"metadata":{"namespace":"demo","name":"imported"},"spec":{"runtimeRef":{"name":"agent"},"cwd":"/remote","DisableNativeEvents":true},"sessionId":"original"}`,
	} {
		reply := callPromptV7Test(t, observer, "session/import", invalid)
		require.NotNil(t, reply.Error)
		require.EqualValues(t, rpc2.CodeInvalidParams, reply.Error.Code)
	}
	require.Zero(t, reader.reads.Load())
	requestID := sendPromptV7TestRequest(t, first, "session/import", valid)
	select {
	case <-reader.started:
	case <-time.After(3 * time.Second):
		t.Fatal("import did not reach the native read")
	}
	for _, params := range []string{request("imported", "other", "new"), request("other", "other", "original")} {
		reply := callPromptV7Test(t, observer, "session/import", params)
		require.NotNil(t, reply.Error)
		require.JSONEq(t, `{"code":"conflict","reason":"resource_conflict","message":"Resource conflict"}`, string(reply.Error.Data))
	}
	for _, method := range []string{"session/get", "session/history", "session/close", "session/resume"} {
		for _, ref := range []string{`{"sessionRef":{"namespace":"demo","name":"imported"}}`, `{"sessionRef":{"sessionId":"original"}}`} {
			reply := callPromptV7Test(t, observer, method, ref)
			require.NotNil(t, reply.Error, method)
			require.Contains(t, string(reply.Error.Data), `"code":"not_found"`, method)
		}
	}
	list := callPromptV7Test(t, observer, "session/list", `{"page":{"limit":1}}`)
	require.Nil(t, list.Error)
	require.JSONEq(t, `{"items":[]}`, string(list.Result))
	require.EqualValues(t, 1, reader.reads.Load())
	require.Zero(t, driver.opens.Load())
	close(reader.release)
	reply := readPromptV7TestReply(t, first, "session/import", fmt.Sprintf("%q", requestID))
	require.Nil(t, reply.Error)
	require.NotContains(t, string(reply.Result), `"uid"`)
	require.NotContains(t, string(reply.Result), `"loadId"`)
	var imported rpcwire.SessionV7
	require.NoError(t, json.Unmarshal(reply.Result, &imported))
	require.EqualValues(t, "offline", imported.Status.State)
	require.Equal(t, "original", imported.Status.Agent.SessionID)
	require.True(t, imported.Spec.DisableNativeEvents)
	ref := resource.SessionRef{NativeID: "original"}
	page, err := api.ListHistoryEvents(ref, store.HistoryQuery{})
	require.NoError(t, err)
	require.Len(t, page.Events, 100)
	tail, err := api.ListHistoryEvents(ref, store.HistoryQuery{After: page.Next})
	require.NoError(t, err)
	require.Len(t, tail.Events, 25)
	require.NotEqual(t, page.Events[0].ItemID, page.Events[1].ItemID)

	ws := newLifecycleV7Client(t, endpoint)
	conflictSpec := resource.SessionSpec{RuntimeRef: "agent", Cwd: "/remote"}
	_, err = ws.ImportSessionV7(t.Context(), resource.Metadata{Namespace: "demo", Name: "another"}, conflictSpec, "original")
	require.Error(t, err)
	resumed, err := ws.ResumeSessionV7(t.Context(), ref, resource.SessionResumeV7{})
	require.NoError(t, err)
	require.Equal(t, imported.Status.Agent, resumed.Status.Agent)
	require.EqualValues(t, "idle", resumed.Status.State)
	open := nextLifecycleV7Open(t, driver.lifecycleV7Driver)
	require.Equal(t, "original", open.ResumeID)
	require.True(t, open.Spec.DisableNativeEvents)
	require.Zero(t, driver.Calls.Load())
	info := <-driver.owner
	for _, record := range []string{"item-124", "new-same-text"} {
		recovered, err := events.NewEvent(events.EventBase{
			EventID: uuid.NewString(), Namespace: "demo", SessionName: "imported", SessionID: "original",
			ItemID: record, Time: time.Now().UTC(), Meta: map[string]any{"codex": map[string]any{"turnId": "turn", "itemId": record}},
		}, events.AgentMessage{MessageID: record, Content: []agent.ContentBlock{events.Text("same text")}}, info.Source)
		require.NoError(t, err)
		require.NoError(t, driver.Outputs().Send(t.Context(), recovered))
	}
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		final, err := api.ListHistoryEvents(ref, store.HistoryQuery{After: page.Next})
		require.NoError(collect, err)
		require.Len(collect, final.Events, 27)
		require.Equal(collect, events.HistoryCoverage{Status: agent.HistoryCoverageGap, Reason: "delivery_boundary_unverified"}, final.Events[25].Payload())
		require.Equal(collect, "new-same-text", final.Events[26].Payload().(events.AgentMessage).MessageID)
	}, 3*time.Second, 10*time.Millisecond)
}

func TestHandoffThenImportV7RPC(t *testing.T) {
	for _, authority := range []string{"file", "sqlite"} {
		t.Run(authority, func(t *testing.T) {
			assertHandoffThenImportV7RPC(t, authority)
		})
	}
}

func assertHandoffThenImportV7RPC(t *testing.T, authority string) {
	t.Helper()
	socket, original, stores, _, source, target := openHandoffV7Fixture(t, authority)
	addPromptV7TestRuntime(t, original, "reader", "codex")
	created := handoffV7Snapshot(t, callPromptV7Test(t, socket, "session/create", sessionV7CreateParams("review", "source")))
	oldNative := created.Status.Agent.SessionID
	review := resource.SessionRef{Namespace: "demo", Name: "review"}
	before, err := original.GetSession(review)
	require.NoError(t, err)
	oldAnswer, err := events.NewEvent(events.EventBase{
		EventID: uuid.NewString(), Namespace: review.Namespace, SessionName: review.Name,
		SessionID: oldNative, ItemID: "old-answer", Time: time.Now(),
	}, events.AgentMessage{MessageID: "old-answer", Content: []events.ContentBlock{events.Text("Original history")}}, *source.firstSource.Load())
	require.NoError(t, err)
	require.NoError(t, source.Pipe.Session(review.Namespace, review.Name).Send(t.Context(), oldAnswer))
	source.holdFirst.Store(true)
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		_, err := stores.Events.CommittedPosition(before.Status.SessionID, oldAnswer.EventID)
		require.NoError(collect, err)
	}, 5*time.Second, 10*time.Millisecond, "WAL did not confirm old answer %s before handoff", oldAnswer.EventID)

	handoff := handoffV7Switch(t, socket, handoffV7Named, "target")
	require.Equal(t, resource.SessionWarningSourceCleanupUnconfirmed, requireWarningCode(t, handoff.Warnings))
	require.Empty(t, source.sent)
	require.Empty(t, target.sent)
	require.Error(t, original.Shutdown(t.Context()))

	driver := &importResumeV7Driver{
		lifecycleV7Driver: &lifecycleV7Driver{promptV7TestDriver: newPromptV7TestDriver(oldNative), requests: make(chan runtime.OpenRequest, 2)},
		owner:             make(chan runtime.SessionInfo, 1),
	}
	released := make(chan struct{})
	close(released)
	reader := &importV7Core{Core: runtimefixture.New(driver), started: make(chan struct{}), release: released}
	history := &importV7AppendFault{Store: stores.Events}
	restarted := service.NewWithOptions(stores.Meta, history, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{
		"codex": importV7Factory{cores: map[string]*importV7Core{"reader": reader}},
	}), service.Options{})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		require.NoError(t, restarted.Shutdown(ctx))
	})
	require.NoError(t, restarted.Prepare(t.Context()))
	_, err = restarted.StartRuntime(t.Context(), "reader")
	require.NoError(t, err)
	afterRestart, err := restarted.GetSession(review)
	require.NoError(t, err)
	retired, exists := afterRestart.Recovery.Retired[before.Recovery.Route]
	require.True(t, exists)
	require.Equal(t, oldNative, retired.NativeID)
	require.False(t, retired.ReleaseConfirmed)
	require.Equal(t, handoff.Session.Status.Agent.SessionID, afterRestart.Status.NativeID)
	require.Equal(t, before.Status.SessionID, afterRestart.Status.SessionID)
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		progress, err := stores.Events.GetSyncProgress(afterRestart.Status.SessionID)
		require.NoError(collect, err)
		require.Equal(collect, &oldAnswer.EventID, progress)
	}, 5*time.Second, 10*time.Millisecond, "history projection did not reach old answer %s before first query", oldAnswer.EventID)

	query := store.HistoryQuery{Types: []string{string(agent.EventAgentMessage)}}
	oldHistory, err := restarted.ListHistoryEvents(review, query)
	require.NoError(t, err)
	require.Len(t, oldHistory.Events, 1, "first query after projecting old answer %s", oldAnswer.EventID)
	require.Equal(t, oldAnswer.EventID, oldHistory.Events[0].EventID)
	require.Equal(t, &events.AgentOrigin{RuntimeName: "source", SessionID: oldNative}, oldHistory.Events[0].Agent)

	params := fmt.Sprintf(`{"metadata":{"namespace":"demo","name":"imported"},"spec":{"runtimeRef":{"name":"reader"},"cwd":"/remote"},"sessionId":%q}`, oldNative)
	openEndpoint := func() string {
		rpc, err := New(restarted, Options{WriteTimeout: time.Second})
		require.NoError(t, err)
		server := httptest.NewServer(rpc)
		t.Cleanup(server.Close)
		t.Cleanup(rpc.Shutdown)
		return observeV7URL(server)
	}
	endpoint := openEndpoint()
	importSocket := dialPromptV7Test(t, endpoint)
	for _, method := range []string{"session/inputEvidence", "session/promptEvidence"} {
		for _, connection := range []*websocket.Conn{importSocket} {
			for _, params := range []string{
				`{"session":{"namespace":"demo","name":"review"},"inputId":"unavailable"}`,
				`{"sessionRef":{"namespace":"demo","name":"review"},"inputId":"unavailable"}`,
			} {
				reply := callPromptV7Test(t, connection, method, params)
				require.NotNil(t, reply.Error)
				require.EqualValues(t, rpc2.CodeMethodNotFound, reply.Error.Code)
			}
		}
	}
	blocked := callPromptV7Test(t, importSocket, "session/import", params)
	require.NotNil(t, blocked.Error)
	require.Contains(t, string(blocked.Error.Data), `"code":"conflict"`)
	require.Zero(t, reader.reads.Load())

	source.holdFirst.Store(false)
	_, err = original.StopRuntime(t.Context(), "source")
	require.NoError(t, err)
	confirmed, err := restarted.GetSession(review)
	require.NoError(t, err)
	require.True(t, confirmed.Recovery.Retired[before.Recovery.Route].ReleaseConfirmed)

	history.fail.Store(true)
	failed := callPromptV7Test(t, importSocket, "session/import", params)
	require.NotNil(t, failed.Error)
	require.EqualValues(t, 1, reader.reads.Load())
	failedUID := history.uid.Load()
	require.NotNil(t, failedUID)
	namedRef := resource.SessionRef{Namespace: "demo", Name: "imported"}
	nativeRef := resource.SessionRef{NativeID: oldNative}
	for _, ref := range []resource.SessionRef{namedRef, nativeRef, {SessionID: *failedUID}} {
		_, err := stores.Meta.GetSession(ref)
		require.ErrorIs(t, err, store.ErrNotFound)
	}
	discarded, err := history.ListHistory(*failedUID, store.HistoryQuery{})
	require.NoError(t, err)
	require.Empty(t, discarded.Events)

	reply := callPromptV7Test(t, importSocket, "session/import", params)
	imported := handoffV7Snapshot(t, reply)
	require.NotContains(t, string(reply.Result), `"uid"`)
	require.Equal(t, "imported", imported.Metadata.Name)
	require.Equal(t, events.SessionState("offline"), imported.Status.State)
	require.Equal(t, oldNative, imported.Status.Agent.SessionID)
	require.EqualValues(t, 2, reader.reads.Load())
	stalePrompt, err := json.Marshal(map[string]any{
		"sessionRef":   rpcwire.SessionRefV7{Namespace: review.Namespace, Name: review.Name},
		"precondition": rpcwire.PromptPrecondition{SessionID: oldNative},
		"promptId":     "before-handoff",
		"content":      []events.ContentBlock{events.Text("must not reach either bound Session")},
	})
	require.NoError(t, err)
	promptV7Failure(t, callPromptV7Test(t, importSocket, "session/prompt", string(stalePrompt)),
		"conflict", "prompt_precondition_failed", "before-handoff",
		rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceNo, Accepted: rpcwire.EvidenceUnknown})
	saved, err := restarted.GetSession(nativeRef)
	require.NoError(t, err)
	require.NotEqual(t, before.Metadata.UID, saved.Metadata.UID)
	require.NotEqual(t, *failedUID, saved.Metadata.UID)
	require.Zero(t, driver.opens.Load())

	ws := newLifecycleV7Client(t, endpoint)
	resumed, err := ws.ResumeSessionV7(t.Context(), nativeRef, resource.SessionResumeV7{})
	require.NoError(t, err)
	require.Equal(t, imported.Status.Agent, resumed.Status.Agent)
	request := nextLifecycleV7Open(t, driver.lifecycleV7Driver)
	require.Equal(t, oldNative, request.ResumeID)
	require.Zero(t, driver.Calls.Load())
	info := <-driver.owner
	for _, record := range []string{"item-124", "new-same-text"} {
		recovered, err := events.NewEvent(events.EventBase{
			EventID: uuid.NewString(), Namespace: namedRef.Namespace, SessionName: namedRef.Name, SessionID: oldNative,
			ItemID: record, Time: time.Now(), Meta: map[string]any{"codex": map[string]any{"turnId": "turn", "itemId": record}},
		}, events.AgentMessage{MessageID: record, Content: []agent.ContentBlock{events.Text("same text")}}, info.Source)
		require.NoError(t, err)
		require.NoError(t, driver.Outputs().Send(t.Context(), recovered))
	}
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		final, err := restarted.ListHistoryEvents(namedRef, store.HistoryQuery{Limit: 130, Types: query.Types})
		require.NoError(collect, err)
		require.Len(collect, final.Events, 126)
		require.Equal(collect, "item-124", final.Events[124].Payload().(events.AgentMessage).MessageID)
		require.Equal(collect, "new-same-text", final.Events[125].Payload().(events.AgentMessage).MessageID)
	}, 3*time.Second, 10*time.Millisecond)
	stillOriginal, err := restarted.ListHistoryEvents(review, query)
	require.NoError(t, err)
	require.Equal(t, oldHistory.Events, stillOriginal.Events)
}
