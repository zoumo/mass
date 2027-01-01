package transport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/client"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

type receiptV7Driver struct {
	*promptV7TestDriver
	evidence runtime.Acceptance
	err      error
	cancel   string
	injected atomic.Int32
	answers  chan string
	configs  atomic.Int32
}

func (driver *receiptV7Driver) Inject(_ context.Context, id string, input runtime.Input) (runtime.InjectReceipt, error) {
	driver.injected.Add(1)
	if id != driver.nativeID || input.InputID != "" || input.Purpose != "" || len(input.Content) != 1 {
		return runtime.InjectReceipt{}, runtime.InvalidArgument("inject shape")
	}
	return runtime.InjectReceipt{Acceptance: driver.evidence}, driver.err
}

func (driver *receiptV7Driver) AnswerInteraction(_ context.Context, id, ref string, answer any) (runtime.Acceptance, error) {
	driver.answers <- ref
	if id != driver.nativeID || answer != nil {
		return runtime.Acceptance{}, runtime.InvalidArgument("answer target or content")
	}
	return driver.evidence, driver.err
}

func (driver *receiptV7Driver) Cancel(context.Context, string) (runtime.CancelReceipt, error) {
	return runtime.CancelReceipt{Result: driver.cancel, Acceptance: driver.evidence}, driver.err
}

func (driver *receiptV7Driver) SetSessionConfig(_ context.Context, _ string, change runtime.ConfigChange) (runtime.ConfigReceipt, error) {
	driver.configs.Add(1)
	return runtime.ConfigReceipt{Change: change, Acceptance: driver.evidence}, driver.err
}

type receiptV7Factory struct {
	promptV7TestFactory
	work *receiptV7Driver
}

func (factory receiptV7Factory) New(string, runtime.Config) (runtime.Core, error) {
	return runtimefixture.New(factory.work), nil
}

type receiptV7Meta struct {
	metastore.MetaStore
	fail bool
}

func (metadata receiptV7Meta) UpdateSession(session resource.Session) (resource.Session, error) {
	if metadata.fail && session.Spec.Config != nil && session.Spec.Config.Model == "next" {
		return resource.Session{}, errors.New("synthetic write failure")
	}
	return metadata.MetaStore.UpdateSession(session)
}

func newReceiptV7Fixture(t *testing.T, driver *receiptV7Driver, failPersistence bool) (string, *service.Service) {
	t.Helper()
	driver.promptV7TestDriver = newPromptV7TestDriver("native")
	driver.answers = make(chan string, 8)
	stores, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, stores.Close()) })
	svc := service.NewWithOptions(receiptV7Meta{stores.Meta, failPersistence}, stores.Events,
		runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": receiptV7Factory{work: driver}}), service.Options{})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
	})
	require.NoError(t, svc.Prepare(t.Context()))
	addPromptV7TestRuntime(t, svc, "agent", "fixture")
	_, err = svc.CreateSession(t.Context(), resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "review"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/remote"}},
	})
	require.NoError(t, err)
	return servePromptV7Test(t, svc), svc
}

func TestSessionReceiptV7Evidence(t *testing.T) {
	for _, test := range []struct {
		name     string
		evidence runtime.Acceptance
		code     string
		sdkCode  string
		sent     string
		accepted string
		cancel   string
	}{
		{"unsent", runtime.Acceptance{Sent: new(false)}, "conflict", "conflict", "no", "unknown", ""},
		{"partial", runtime.Acceptance{}, "outcome_unknown", "unavailable", "unknown", "unknown", ""},
		{"full then disconnect", runtime.Acceptance{Sent: new(true)}, "outcome_unknown", "outcome_unknown", "yes", "unknown", ""},
		{"rejected", runtime.Acceptance{Sent: new(true), NativeAccepted: new(false)}, "native_rejected", "native_rejected", "yes", "no", ""},
		{"success", runtime.Acceptance{Sent: new(true), NativeAccepted: new(true), NativeRecorded: new(true)}, "", "", "yes", "yes", "controlAcknowledged"},
	} {
		t.Run(test.name, func(t *testing.T) {
			driver := &receiptV7Driver{evidence: test.evidence, cancel: test.cancel}
			if test.sdkCode != "" {
				driver.err = &runtime.OperationError{Code: test.sdkCode, Reason: "synthetic", Message: "Synthetic outcome"}
			}
			endpoint, _ := newReceiptV7Fixture(t, driver, false)
			socket := dialPromptV7Test(t, endpoint)
			evidence := fmt.Sprintf(`"evidence":{"sent":%q,"accepted":%q}`, test.sent, test.accepted)
			const named = `"sessionRef":{"namespace":"demo","name":"review"}`
			const native = `"sessionRef":{"sessionId":"native"}`
			cancel := ""
			if test.cancel != "" {
				cancel = fmt.Sprintf(`,"result":%q`, test.cancel)
			}
			for _, call := range []struct {
				method string
				params string
				want   string
			}{
				{"session/inject", `{` + named + `,"content":[{"type":"text","text":"context"}]}`, `{` + evidence + `}`},
				{"session/answer", `{` + native + `,"interaction":"original","answer":null}`, `{"interaction":"original",` + evidence + `}`},
				{"session/cancel", `{` + named + `}`, `{` + evidence + cancel + `}`},
			} {
				reply := callPromptV7Test(t, socket, call.method, call.params)
				require.JSONEq(t, call.want, string(receiptV7Data(t, reply, test.code)))
			}
			params := `{` + named + `,"change":{"id":"model","value":"next"}}`
			reply := callPromptV7Test(t, socket, "session/setConfig", params)
			persistence := "not_attempted"
			raw := receiptV7Data(t, reply, test.code)
			if test.code == "" {
				persistence = "committed"
				var result rpcwire.ConfigUpdatedV7
				require.NoError(t, rpcwire.DecodeFixed(raw, &result))
				require.Equal(t, "native", result.Session.Status.Agent.SessionID)
				require.Equal(t, "next", result.Session.Spec.Config.Model)
				require.NotContains(t, string(raw), `"uid"`)
				var err error
				raw, err = json.Marshal(result.Receipt)
				require.NoError(t, err)
			}
			require.JSONEq(t, fmt.Sprintf(`{"change":{"id":"model","value":"next"},%s,"persistence":%q}`, evidence, persistence), string(raw))
			require.EqualValues(t, 1, driver.injected.Load())
			require.Zero(t, driver.Calls.Load(), "inject must not dispatch a prompt")
			require.Len(t, driver.answers, 1)
			require.Equal(t, "original", <-driver.answers)
			require.EqualValues(t, 1, driver.configs.Load())
		})
	}
}

func receiptV7Data(t *testing.T, reply promptV7TestReply, code string) json.RawMessage {
	t.Helper()
	if code == "" {
		require.Nil(t, reply.Error)
		return reply.Result
	}
	require.Empty(t, reply.Result)
	require.NotNil(t, reply.Error)
	require.Equal(t, rpcwire.CodeServiceError, reply.Error.Code)
	var data struct {
		runtime.OperationError
		Receipt json.RawMessage `json:"receipt"`
	}
	require.NoError(t, json.Unmarshal(reply.Error.Data, &data))
	require.Equal(t, code, data.Code)
	return data.Receipt
}

func TestSessionReceiptV7ClientPersistenceFailure(t *testing.T) {
	driver := &receiptV7Driver{
		evidence: runtime.Acceptance{Sent: new(true), NativeAccepted: new(true)},
	}
	endpoint, svc := newReceiptV7Fixture(t, driver, true)
	peer, err := client.New(endpoint, "", client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: 1})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, peer.Close()) })
	ref := rpcwire.SessionRefV7{SessionID: "native"}
	change := runtime.ConfigChange{ID: agent.ConfigModel, Value: "next"}
	updated := rpcwire.ConfigUpdatedV7{Receipt: rpcwire.ConfigReceipt{Persistence: runtime.ConfigPersistenceCommitted}}
	err = peer.SetSessionConfigV7(t.Context(), ref, change, &updated)
	var receiptErr *client.ReceiptError
	require.ErrorAs(t, err, &receiptErr)
	var problem *runtime.OperationError
	require.ErrorAs(t, err, &problem)
	require.Equal(t, "config_persistence_failed", problem.Reason)
	require.Equal(t, &rpcwire.ConfigReceipt{
		Change: change, Evidence: rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceYes, Accepted: rpcwire.EvidenceYes},
		Persistence: runtime.ConfigPersistenceFailed,
	}, receiptErr.Receipt)
	require.Zero(t, updated, "failure must not return a success snapshot")
	session, err := svc.GetSession(resource.SessionRef{NativeID: "native"})
	require.NoError(t, err)
	require.Nil(t, session.Spec.Config)
}

func TestSessionReceiptV7InvalidParamsAndNoActiveWork(t *testing.T) {
	driver := &receiptV7Driver{cancel: "noActiveWork", evidence: runtime.Acceptance{Sent: new(false)}}
	endpoint, _ := newReceiptV7Fixture(t, driver, false)
	socket := dialPromptV7Test(t, endpoint)
	for _, sample := range []struct {
		method, params string
		code           int64
	}{
		{"session/inject", `{"session":{"sessionId":"native"},"input":{"content":[{"type":"text","text":"context"}]}}`, -32602},
		{"session/inject", `{"sessionRef":{"sessionId":"native"},"content":[{"type":"text","text":"context"}],"purpose":"context"}`, -32602},
		{"session/inject", `{"sessionRef":{"sessionId":"native"},"content":[]}`, -32602},
		{"session/inject", `{"sessionRef":{"sessionId":"native"},"content":null}`, -32602},
		{"session/answer", `{"sessionRef":{"sessionId":"native"},"interaction":"original"}`, -32602},
		{"session/answer", `{"sessionRef":{"sessionId":"native"},"interaction":"original","answer":null,"Answer":null}`, -32602},
		{"session/cancel", `{"sessionRef":{"sessionId":"native","namespace":"demo","name":"review"}}`, -32602},
		{"session/setConfig", `{"sessionRef":{"sessionId":"native"},"change":{"id":"model","value":"next","value":"other"}}`, -32600},
		{"session/setConfig", `{"sessionRef":{"sessionId":"native"},"change":{"id":"model","Value":"next"}}`, -32602},
	} {
		var reply promptV7TestReply
		if sample.code == -32600 {
			sendPromptV7TestRequest(t, socket, sample.method, sample.params)
			reply = readPromptV7TestReply(t, socket, sample.method, "null")
		} else {
			reply = callPromptV7Test(t, socket, sample.method, sample.params)
		}
		require.NotNil(t, reply.Error, "%s %s", sample.method, sample.params)
		require.Equal(t, sample.code, reply.Error.Code, "%s %s", sample.method, sample.params)
	}
	reply := callPromptV7Test(t, socket, "session/cancel", `{"sessionRef":{"sessionId":"native"}}`)
	require.JSONEq(t, `{"result":"noActiveWork","evidence":{"sent":"no","accepted":"unknown"}}`, string(receiptV7Data(t, reply, "")))
	require.Zero(t, driver.injected.Load())
	require.Empty(t, driver.answers)
	require.Zero(t, driver.configs.Load())
}
