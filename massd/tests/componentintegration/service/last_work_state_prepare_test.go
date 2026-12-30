package componentintegration_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	eventfile "github.com/zoumo/mass/massd/pkg/eventstore/file"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/metastore/backend"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
)

func TestPrepareLastWorkStateAcrossRestart(t *testing.T) {
	type prepareCase struct {
		name              string
		initialState      events.SessionState
		initialLast       events.SessionState
		historyLoad       *resource.HistoryLoadStatus
		futureState       bool
		wantState         events.SessionState
		wantLast          events.SessionState
		wantUnchanged     bool
		wantRestartReason bool
	}
	unresolvedLoad := &resource.HistoryLoadStatus{LoadID: "pending-load", Phase: "replaying", NativeVerified: true, NativeResumed: true}
	completedLoad := &resource.HistoryLoadStatus{LoadID: "done-load", Phase: "completed", NativeVerified: true, NativeResumed: true, NativeCompleted: true, DeliveryCompleted: true, CleanupCompleted: true}

	cases := []prepareCase{
		{name: "running-empty", initialState: events.Running, wantState: events.Unknown, wantLast: events.Running, wantRestartReason: true},
		{name: "running-stale", initialState: events.Running, initialLast: events.RequiresAction, wantState: events.Unknown, wantLast: events.Running, wantRestartReason: true},
		{name: "requires-action-empty", initialState: events.RequiresAction, wantState: events.Unknown, wantLast: events.RequiresAction, wantRestartReason: true},
		{name: "idle-empty", initialState: events.Idle, wantState: events.Unknown, wantLast: "", wantRestartReason: true},
		{name: "idle-stale", initialState: events.Idle, initialLast: events.Running, wantState: events.Unknown, wantLast: "", wantRestartReason: true},
		{name: "closing-with-last", initialState: "closing", initialLast: events.Running, wantState: events.Unknown, wantLast: events.Running, wantRestartReason: true},
		{name: "closing-empty", initialState: "closing", wantState: events.Unknown, wantLast: "", wantRestartReason: true},
		{name: "opening-with-last", initialState: "opening", initialLast: events.RequiresAction, wantState: events.Unknown, wantLast: events.RequiresAction, wantRestartReason: true},
		{name: "opening-empty", initialState: "opening", wantState: events.Unknown, wantLast: "", wantRestartReason: true},
		{name: "offline-unresolved-with-last", initialState: "offline", initialLast: events.Running, historyLoad: unresolvedLoad, wantState: events.Unknown, wantLast: events.Running, wantRestartReason: true},
		{name: "offline-unresolved-empty", initialState: "offline", historyLoad: unresolvedLoad, wantState: events.Unknown, wantLast: "", wantRestartReason: true},
		{name: "offline-nil-running", initialState: "offline", initialLast: events.Running, wantState: "offline", wantLast: events.Running, wantUnchanged: true},
		{name: "offline-nil-action", initialState: "offline", initialLast: events.RequiresAction, wantState: "offline", wantLast: events.RequiresAction, wantUnchanged: true},
		{name: "offline-nil-empty", initialState: "offline", wantState: "offline", wantLast: "", wantUnchanged: true},
		{name: "offline-completed-running", initialState: "offline", initialLast: events.Running, historyLoad: completedLoad, wantState: "offline", wantLast: events.Running, wantUnchanged: true},
		{name: "offline-completed-action", initialState: "offline", initialLast: events.RequiresAction, historyLoad: completedLoad, wantState: "offline", wantLast: events.RequiresAction, wantUnchanged: true},
		{name: "offline-completed-empty", initialState: "offline", historyLoad: completedLoad, wantState: "offline", wantLast: "", wantUnchanged: true},
		{name: "unknown-running", initialState: events.Unknown, initialLast: events.Running, wantState: events.Unknown, wantLast: events.Running, wantUnchanged: true},
		{name: "unknown-action", initialState: events.Unknown, initialLast: events.RequiresAction, wantState: events.Unknown, wantLast: events.RequiresAction, wantUnchanged: true},
		{name: "unknown-empty", initialState: events.Unknown, wantState: events.Unknown, wantLast: "", wantUnchanged: true},
		{name: "future-state-empty", initialState: events.Unknown, futureState: true, wantState: events.Unknown, wantLast: "", wantRestartReason: true},
		{name: "future-state-running", initialState: events.Unknown, initialLast: events.Running, futureState: true, wantState: events.Unknown, wantLast: events.Running, wantRestartReason: true},
	}

	for _, backendName := range []string{"sqlite", "file"} {
		t.Run(backendName, func(t *testing.T) {
			dir := t.TempDir()
			config := metastore.Config{Backend: backendName}
			meta, err := backend.Open(dir, config, false)
			require.NoError(t, err)
			_, err = meta.CreateRuntime(resource.Runtime{
				Metadata: resource.Metadata{Name: "agent"},
				Spec:     resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}},
				Status:   resource.RuntimeStatus{State: "stopped"},
			})
			require.NoError(t, err)

			seeded := make(map[string]resource.Session, len(cases))
			for _, tc := range cases {
				created, createErr := meta.CreateSession(resource.Session{
					Metadata: resource.Metadata{Namespace: "default", Name: tc.name},
					Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/synthetic"}},
					Status: resource.SessionStatus{
						HistoryLoad:   tc.historyLoad,
						SessionID:     uuid.NewString(),
						NativeID:      "native-" + tc.name,
						State:         tc.initialState,
						LastWorkState: tc.initialLast,
					},
				})
				require.NoError(t, createErr)
				seeded[tc.name] = created
			}
			require.NoError(t, meta.Close())

			for _, tc := range cases {
				if !tc.futureState {
					continue
				}
				future := seeded[tc.name]
				future.Status.State = "future_state"
				rewriteStoredSessionForPrepare(t, dir, backendName, future)
			}

			firstPass := runPrepareOnce(t, dir, config)
			for _, tc := range cases {
				got := firstPass[tc.name]
				require.Equal(t, tc.wantState, got.Status.State, tc.name)
				require.Equal(t, tc.wantLast, got.Status.LastWorkState, tc.name)
				if tc.wantRestartReason {
					require.Equal(t, "state_unconfirmed_after_restart", got.Status.Reason, tc.name)
				}
				if tc.wantUnchanged {
					require.Equal(t, seeded[tc.name].Metadata.ResourceVersion, got.Metadata.ResourceVersion, tc.name)
				}
				raw, marshalErr := json.Marshal(got.Status)
				require.NoError(t, marshalErr)
				if tc.wantLast == "" {
					require.NotContains(t, string(raw), "lastWorkState", tc.name)
				} else {
					require.Contains(t, string(raw), `"lastWorkState":"`+string(tc.wantLast)+`"`, tc.name)
				}
				rawStored := readStoredStatusForPrepare(t, dir, backendName, got)
				if tc.wantLast == "" {
					_, ok := rawStored["lastWorkState"]
					require.False(t, ok, tc.name)
				} else {
					require.JSONEq(t, `"`+string(tc.wantLast)+`"`, string(rawStored["lastWorkState"]), tc.name)
				}
			}

			// Simulate a consecutive restart and confirm idempotent preservation.
			secondPass := runPrepareOnce(t, dir, config)
			for _, tc := range cases {
				require.Equal(t, firstPass[tc.name].Status.State, secondPass[tc.name].Status.State, tc.name)
				require.Equal(t, firstPass[tc.name].Status.Reason, secondPass[tc.name].Status.Reason, tc.name)
				require.Equal(t, firstPass[tc.name].Status.LastWorkState, secondPass[tc.name].Status.LastWorkState, tc.name)
				require.Equal(t, firstPass[tc.name].Metadata.ResourceVersion, secondPass[tc.name].Metadata.ResourceVersion, tc.name)
			}
		})
	}
}

func runPrepareOnce(t *testing.T, dir string, config metastore.Config) map[string]resource.Session {
	t.Helper()
	meta, err := backend.Open(dir, config, false)
	require.NoError(t, err)
	defer func() { require.NoError(t, meta.Close()) }()
	history, err := eventfile.Open(dir, false)
	require.NoError(t, err)
	defer func() { require.NoError(t, history.Close()) }()

	factory := &ticket03Factory{}
	svc := service.NewWithOptions(
		meta, history, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": factory}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
	}()

	require.NoError(t, svc.Prepare(t.Context()))
	require.Zero(t, factory.created.Load(), "Prepare must not construct a Driver")

	page, err := svc.ListSessions(resource.SessionQuery{Archive: resource.SessionArchiveAll, Limit: 100})
	require.NoError(t, err)
	require.Empty(t, page.Next)
	results := make(map[string]resource.Session, len(page.Items))
	for _, item := range page.Items {
		got, err := svc.GetSession(resource.SessionRef{SessionID: item.Status.SessionID})
		require.NoError(t, err)
		require.Equal(t, item, got)
		results[item.Metadata.Name] = got
	}
	return results
}

func rewriteStoredSessionForPrepare(t *testing.T, dir, backendName string, session resource.Session) {
	t.Helper()
	payload, err := json.Marshal(session)
	require.NoError(t, err)
	switch backendName {
	case "sqlite":
		db, err := sql.Open("sqlite", filepath.Join(dir, "metadata-authority.sqlite"))
		require.NoError(t, err)
		defer func() { require.NoError(t, db.Close()) }()
		result, err := db.ExecContext(t.Context(), "UPDATE session SET state=?, payload=? WHERE session_id=?", string(session.Status.State), payload, session.Status.SessionID)
		require.NoError(t, err)
		count, err := result.RowsAffected()
		require.NoError(t, err)
		require.EqualValues(t, 1, count)
	case "file":
		path := filepath.Join(dir, "sessions", session.Metadata.Namespace, session.Metadata.Name, "state.json")
		require.NoError(t, os.WriteFile(path, payload, 0o600))
	default:
		t.Fatalf("unknown backend %q", backendName)
	}
}

func readStoredStatusForPrepare(t *testing.T, dir, backendName string, session resource.Session) map[string]json.RawMessage {
	t.Helper()
	var payload []byte
	switch backendName {
	case "sqlite":
		db, err := sql.Open("sqlite", filepath.Join(dir, "metadata-authority.sqlite"))
		require.NoError(t, err)
		defer func() { require.NoError(t, db.Close()) }()
		require.NoError(t, db.QueryRowContext(t.Context(), "SELECT payload FROM session WHERE session_id=?", session.Status.SessionID).Scan(&payload))
	case "file":
		var err error
		payload, err = os.ReadFile(filepath.Join(dir, "sessions", session.Metadata.Namespace, session.Metadata.Name, "state.json"))
		require.NoError(t, err)
	default:
		t.Fatalf("unknown backend %q", backendName)
	}
	var envelope struct {
		Status map[string]json.RawMessage `json:"status"`
	}
	require.NoError(t, json.Unmarshal(payload, &envelope))
	return envelope.Status
}
