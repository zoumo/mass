package server

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	massstore "github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

func TestInternalEventInputEvidenceSettlesOnlyExactBatch(t *testing.T) {
	ctx := t.Context()
	store, err := OpenStore(ctx, testStoreConfig(t), TelemetryOptions{})
	require.NoError(t, err)
	defer store.Close()
	tx, err := store.database().BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	var binding sessionpkg.SessionBinding
	require.NoError(t, readJSON(ctx, tx, "SELECT body FROM session_bindings WHERE role='router'", &binding))
	binding.State = "ready"
	binding.SessionID, binding.SessionUID = "public-session", "public-session"
	require.NoError(t, saveBinding(ctx, tx, binding))
	batch := internalEventBatch{bindingID: binding.ID}
	for _, item := range []struct{ id, attempt, method string }{
		{"first", "target-batch", "start_or_steer"},
		{"second", "target-batch", "start_or_steer"},
		{"same-text", "other-batch", "start_or_steer"},
		{"injected", "inject-batch", "inject"},
		{"old-unowned", "old-history", ""},
	} {
		view := internalEvent{
			ID: item.id, Kind: "binding_recovered",
			Sender: eventIdentity{Kind: "core"}, Recipient: eventIdentity{Kind: "router"}, InternalInfo: json.RawMessage(`{}`),
		}
		require.NoError(t, enqueueInternalEvent(ctx, tx, view))
		entry, err := json.Marshal([]eventAttempt{{
			ID: item.attempt, BindingID: binding.ID, BindingGeneration: binding.Generation,
			SessionID: binding.SessionID, SessionUID: binding.SessionUID, Method: item.method, InputHash: "identical-text",
		}})
		require.NoError(t, err)
		view.attempts, view.deliveryStatus = string(entry), "dispatching"
		_, err = tx.ExecContext(ctx, "UPDATE internal_events SET delivery_status=?,attempts=? WHERE event_id=?", view.deliveryStatus, view.attempts, item.id)
		require.NoError(t, err)
		batch.items = append(batch.items, view)
	}
	require.NoError(t, tx.Commit())

	session := resource.Session{Metadata: resource.Metadata{Generation: 7}, Status: resource.SessionStatus{NativeID: "native"}}
	status := func(id string) string {
		t.Helper()
		var value string
		require.NoError(t, store.database().QueryRowContext(ctx, "SELECT delivery_status FROM internal_events WHERE event_id=?", id).Scan(&value))
		return value
	}
	for _, purpose := range []agent.UserInputPurpose{agent.UserInputPurposeUser, agent.UserInputPurposeInternal} {
		seen := make(map[string]bool)
		reconciled, err := store.reconcileEventInput(ctx, func(_ context.Context, ref resource.SessionRef, id string, evidence *runtime.InputEvidence) error {
			require.Equal(t, binding.SessionID, ref.SessionID)
			seen[id] = true
			if id != "target-batch" {
				return model.Problem("not_found", "no matching durable input")
			}
			*evidence = runtime.InputEvidence{
				Purpose: purpose, NativeID: "native", Generation: 7, Applied: true, InputHash: "identical-text",
				Receipt: runtime.InputReceipt{InputID: id, Result: agent.InputApplied, Acceptance: runtime.Acceptance{Sent: new(true)}},
			}
			return nil
		}, binding, session, batch)
		require.NoError(t, err)
		require.NotContains(t, seen, "inject-batch")
		require.NotContains(t, seen, "old-history")
		if purpose == agent.UserInputPurposeUser {
			require.False(t, reconciled)
			require.Equal(t, "dispatching", status("first"))
		} else {
			require.True(t, reconciled)
			require.Equal(t, "sent", status("first"))
			require.Equal(t, "sent", status("second"))
		}
		require.Equal(t, "dispatching", status("same-text"))
		require.Equal(t, "dispatching", status("injected"))
		require.Equal(t, "dispatching", status("old-unowned"))
	}
}

type retryApprovalAPI struct {
	transport.API
	session resource.Session
	lookups atomic.Int32
	sent    atomic.Int32
}

func (api *retryApprovalAPI) GetSession(resource.SessionRef) (resource.Session, error) {
	return api.session, nil
}

func (api *retryApprovalAPI) InputEvidence(resource.SessionRef, string) (runtime.InputEvidence, error) {
	api.lookups.Add(1)
	return runtime.InputEvidence{}, massstore.ErrNotFound
}

func (api *retryApprovalAPI) SendPrompt(_ context.Context, _ resource.SessionRef, input runtime.Input) (runtime.InputReceipt, error) {
	api.sent.Add(1)
	return runtime.InputReceipt{InputID: input.InputID, Result: agent.InputApplied, Acceptance: runtime.Acceptance{Sent: new(true)}}, nil
}

func TestRetryApprovalRequiresExplicitCurrentGenerationBeforeRPC(t *testing.T) {
	config := testStoreConfig(t)
	ctx := t.Context()
	db, err := OpenStore(ctx, config, TelemetryOptions{})
	require.NoError(t, err)
	defer db.Close()
	binding := sessionpkg.SessionBinding{
		ID: "binding", Role: "router", State: "ready", RuntimeType: "codex", RuntimeRef: "runtime",
		Namespace: "default", Name: "router", SessionID: "session", SessionUID: "session",
		Generation: 3, StartEventID: "start",
	}
	session := resource.Session{
		Metadata: resource.Metadata{Namespace: binding.Namespace, Name: binding.Name, UID: binding.SessionUID, Generation: 1},
		Spec:     resource.SessionSpec{RuntimeRef: binding.RuntimeRef},
		Status:   resource.SessionStatus{SessionID: binding.SessionID, NativeID: "native", State: events.Idle, AppliedGeneration: 1},
	}
	require.NoError(t, config.applySessionTools(binding, &session.Spec))
	binding.IdentityDigest = sessionpkg.SpecDigest(session.Spec, true)
	api := &retryApprovalAPI{session: session}
	rpc, err := transport.New(api, transport.Options{WriteTimeout: time.Second, ServerVersion: "retry-approval"})
	require.NoError(t, err)
	endpoint := httptest.NewServer(rpc)
	defer endpoint.Close()
	defer rpc.Shutdown()
	config.Massd = &MassdConfig{Endpoint: "ws" + strings.TrimPrefix(endpoint.URL, "http") + "/jsonrpc"}
	server := &Server{config: config, store: db}
	content := []events.ContentBlock{events.Text("retry input")}
	for _, test := range []struct {
		name       string
		generation string
		want       int32
		lookups    int32
	}{
		{name: "omitted", lookups: 1},
		{name: "zero", generation: ",\"bindingGeneration\":0", lookups: 1},
		{name: "stale", generation: ",\"bindingGeneration\":2"},
		{name: "current", generation: ",\"bindingGeneration\":3", want: 1, lookups: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			api.sent.Store(0)
			api.lookups.Store(0)
			prior, err := json.Marshal(eventAttempt{
				ID: "prior-attempt", BindingID: binding.ID, SessionID: binding.SessionID, SessionUID: binding.SessionUID,
				StartEventID: binding.StartEventID, Method: "start_or_steer", InputHash: inputHash(content), RetryApproved: true,
			})
			require.NoError(t, err)
			batch := internalEventBatch{
				items:  []internalEvent{{Kind: "binding_recovered", deliveryStatus: "dispatching", attempts: "[" + strings.TrimSuffix(string(prior), "}") + test.generation + "}]"}},
				method: "start_or_steer", input: runtime.Input{Content: content},
			}
			admitted := 0
			attempt, _ := server.dispatchSessionInput(ctx, binding, sessionpkg.Attempt{ID: "new-attempt"}, batch, func() error {
				admitted++
				return nil
			})
			require.Equal(t, test.lookups, api.lookups.Load(), "%+v", attempt)
			require.Equal(t, test.want, api.sent.Load(), "%+v", attempt)
			require.EqualValues(t, test.want, admitted)
			if test.want == 0 {
				require.Equal(t, "dispatch_effect_unconfirmed", attempt.ErrorCode)
			} else {
				require.Equal(t, "delivered", attempt.Status)
			}
		})
	}
}

func TestUnconfirmedDispatchRequiresCurrentOperatorApproval(t *testing.T) {
	binding := sessionpkg.SessionBinding{ID: "binding", SessionID: "session", SessionUID: "session", Generation: 3, StartEventID: "start"}
	approved := eventAttempt{
		ID: "attempt", BindingID: binding.ID, BindingGeneration: binding.Generation, StartEventID: binding.StartEventID,
		SessionID: binding.SessionID, SessionUID: binding.SessionUID, InputHash: "digest", RetryApproved: true,
	}
	makeBatch := func(attempts ...eventAttempt) internalEventBatch {
		t.Helper()
		batch := internalEventBatch{}
		for _, attempt := range attempts {
			raw, err := json.Marshal([]eventAttempt{attempt})
			require.NoError(t, err)
			batch.items = append(batch.items, internalEvent{deliveryStatus: "dispatching", attempts: string(raw)})
		}
		return batch
	}
	require.False(t, hasUnapprovedDispatch(binding, makeBatch(approved)))
	for _, edit := range []func(*eventAttempt){
		func(attempt *eventAttempt) { attempt.RetryApproved = false },
		func(attempt *eventAttempt) { attempt.SessionUID = "old" },
		func(attempt *eventAttempt) { attempt.BindingGeneration-- },
		func(attempt *eventAttempt) { attempt.StartEventID = "old-start" },
		func(attempt *eventAttempt) { attempt.DeferredBy = "new-work" },
		func(attempt *eventAttempt) { attempt.InputHash = "" },
	} {
		unapproved := approved
		edit(&unapproved)
		require.True(t, hasUnapprovedDispatch(binding, makeBatch(approved, unapproved)))
	}
}
