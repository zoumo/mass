package server

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/transport"
	mcppkg "github.com/zoumo/mass/superagent/core/pkg/mcp"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
)

type replaySubmission struct {
	sessionID string
	input     runtime.PromptInput
}

type replayRouterAPI struct {
	transport.API
	session  resource.Session
	received chan replaySubmission
}

func (api *replayRouterAPI) GetSession(ref resource.SessionRef) (resource.Session, error) {
	if ref.Namespace != api.session.Metadata.Namespace || ref.Name != api.session.Metadata.Name {
		return resource.Session{}, transport.Invalid()
	}
	return api.session, nil
}

func (api *replayRouterAPI) SendPromptV7(_ context.Context, ref resource.SessionRef, input runtime.PromptInput, _ *resource.SessionPromptPrecondition) (runtime.InputReceipt, error) {
	api.received <- replaySubmission{ref.Name, input}
	return runtime.InputReceipt{}, nil
}

func TestMCPRoleReplacementReplay(t *testing.T) {
	ctx := t.Context()
	store, err := OpenStore(ctx, testStoreConfig(t), TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	tx, err := store.database().BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	old, err := readBinding(ctx, storage.EntClientForTx(tx).SessionBinding)
	require.NoError(t, err)
	old.State, old.SessionID, old.SessionUID = "ready", "original", old.Namespace+"/"+old.Name
	require.NoError(t, saveBinding(ctx, tx, old))
	const eventID = "queued-before-replacement"
	require.NoError(t, enqueueInternalEvent(ctx, tx, internalEvent{
		ID: eventID, Kind: "binding_recovered", Sender: eventIdentity{Kind: "core"},
		Recipient: eventIdentity{Kind: "router"}, InternalInfo: json.RawMessage(`{}`),
	}))
	_, err = tx.ExecContext(ctx, "UPDATE internal_events SET created_at=? WHERE event_id=?", after(-time.Minute), eventID)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	batch, err := store.selectInternalBatch(ctx, old, allEventSequences)
	require.NoError(t, err)
	require.Len(t, batch.items, 1)
	require.Equal(t, eventID, batch.items[0].ID)
	require.Equal(t, old.ID, batch.bindingID)
	require.Equal(t, "start_or_steer", batch.method)

	require.NoError(t, store.resetReadyBindings(ctx))
	pending, oldToken, err := store.bindingCredentials(ctx, old.ID)
	require.NoError(t, err)
	spec, err := makeSpec(store.config, old)
	old.IdentityDigest = sessionpkg.SpecDigest(spec, true)
	require.NoError(t, err)
	pending.Recovery = &sessionpkg.Recovery{ID: "recover", Status: "observing", SessionID: old.SessionID, SessionUID: old.SessionUID}
	require.NoError(t, store.updateBindingAtRevision(ctx, pending, pending.Generation))
	release := sessionpkg.BindingClose{Method: "conditional_close", ResourceVersion: "2", At: model.Now()}
	require.NoError(t, store.replaceSession(ctx, pending, pending.Generation, release))
	retired, _, err := store.bindingCredentials(ctx, old.ID)
	require.NoError(t, err)
	require.Equal(t, "revoked", retired.State)
	require.NotNil(t, retired.Recovery)
	next, nextToken, err := store.bindingCredentials(ctx, retired.Recovery.ReplacementSessionBindingID)
	require.NoError(t, err)
	require.NotEqual(t, old.ID, next.ID)
	require.NotEqual(t, oldToken, nextToken)
	require.Equal(t, old.Role, next.Role)
	require.Equal(t, old.OwnerID, next.OwnerID)
	next.State, next.SessionID, next.SessionUID = "ready", "successor", next.Namespace+"/"+next.Name
	require.NoError(t, store.updateBinding(ctx, next))

	// Keep the retired target reachable so only Core's final admission prevents submission.
	peer := &replayRouterAPI{session: resource.Session{
		Metadata: resource.Metadata{Namespace: old.Namespace, Name: old.Name, UID: old.SessionUID, Generation: 1},
		Status:   resource.SessionStatus{NativeID: old.SessionID, State: "idle", AppliedGeneration: 1}, Spec: spec,
	}, received: make(chan replaySubmission, 1)}
	config := store.config
	config.Massd = &MassdConfig{Endpoint: replayRoleEndpoint(t, peer)}
	srv := &Server{store: store, config: config}
	handler := srv.newHTTPAPI().router
	discover := func(token string) (string, string) {
		t.Helper()
		reply := replayMCPPost(t, handler, "router", token, "server/discover", "", "", mcpTestMeta, http.StatusOK, "router discovery")
		if reply.Error.Code != 0 {
			return "", reply.Error.Data.Code
		}
		var identity sessionpkg.SessionBinding
		require.NoError(t, json.Unmarshal(reply.Result.Meta[mcppkg.BindingMeta], &identity))
		require.Equal(t, "ready", identity.State)
		return identity.ID, ""
	}
	currentID, code := discover(nextToken)
	require.Empty(t, code)
	require.Equal(t, next.ID, currentID)
	oldID, code := discover(oldToken)
	require.NotEqual(t, next.ID, oldID, "retired bearer discovered ready successor")
	require.Equal(t, "stale_binding", code)

	// Compare two distinct authenticated snapshots against the same database snapshot.
	previous, err := store.authenticateRole(ctx, "Bearer "+oldToken)
	require.NoError(t, err)
	current, err := store.authenticateRole(ctx, "Bearer "+nextToken)
	require.NoError(t, err)
	require.Equal(t, old.ID, previous.ID)
	require.Equal(t, next.ID, current.ID)
	read, err := store.database().BeginTx(ctx, nil)
	require.NoError(t, err)
	defer read.Rollback()
	require.NoError(t, checkBinding(ctx, read, current))
	denied := checkBinding(ctx, read, previous)
	require.Error(t, denied, "two router generations passed authorization together")
	require.Equal(t, "stale_binding", errorCode(denied))
	require.NoError(t, read.Commit())

	var admission error
	attempt, _ := srv.dispatchSessionInput(ctx, old, sessionpkg.Attempt{ID: "late"}, batch, func(resource.Session) error {
		admission = store.admitInternalBatch(ctx, old, batch, "late")
		return admission
	})
	require.Equal(t, "stale_binding", errorCode(admission))
	select {
	case got := <-peer.received:
		require.Equal(t, old.SessionID, got.sessionID)
		raw, err := json.Marshal(got.input)
		require.NoError(t, err)
		require.Contains(t, string(raw), eventID)
		t.Fatal("retired router session received queued event")
	default:
		require.Equal(t, "dispatch_no_longer_admitted", attempt.ErrorCode)
	}
}
