package transport

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	rpc2 "github.com/sourcegraph/jsonrpc2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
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
	sendPromptV7TestRequest(t, first, "session/import", valid)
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
	require.NoError(t, first.SetReadDeadline(time.Now().Add(3*time.Second)))
	var reply promptV7TestReply
	require.NoError(t, first.ReadJSON(&reply))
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
	require.Nil(t, open.InitialInput)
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
