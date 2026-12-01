package componentintegration_test

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/internal/massdtest/fixture"
	"github.com/zoumo/mass/massd/pkg/events"
	eventfile "github.com/zoumo/mass/massd/pkg/eventstore/file"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/metastore/backend"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
)

// Real file/SQLite failure through the existing synthetic Driver seam. No model
// or native Agent behavior is claimed by these RPC assertions.
func TestSQLReplicaFailureNeverPublishesUncoordinatedFact(t *testing.T) {
	for _, authority := range []string{"", "file"} {
		name := authority
		if name == "" {
			name = "default-sqlite"
		}
		t.Run(name, func(t *testing.T) { sqlReplicaPublication(t, authority, false) })
	}
}

func TestSQLReplicaRetryPublishesOriginalFactsInOrder(t *testing.T) {
	sqlReplicaPublication(t, "", true)
}

func sqlReplicaPublication(t *testing.T, authority string, automatic bool) {
	dir := t.TempDir()
	meta, err := backend.Open(dir, metastore.Config{Backend: authority}, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, meta.Close()) })
	st, err := eventfile.Open(dir, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	d := &fixture.WorkDriver{Pipe: events.NewEventPipe(16), Entered: make(chan context.Context, 1), Release: make(chan struct{})}
	svc := service.NewWithOptions(
		meta, st, runtime.NewRegistry(map[string]runtime.Factory{"fixture": fixture.WorkFactory{Driver: d}}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	t.Cleanup(func() {
		_ = st.Reconcile()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = svc.ReconcileHistory(ctx, resource.SessionRef{SessionID: "original"})
		require.NoError(t, svc.Shutdown(ctx))
	})
	_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}}})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, err = svc.StartRuntime(ctx, "agent")
	require.NoError(t, err)
	_, err = svc.CreateSession(ctx, resource.Session{Metadata: resource.Metadata{Namespace: "one", Name: "demo"}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/synthetic"}}})
	require.NoError(t, err)
	handler, err := transport.New(svc, withServiceTestWriteTimeout(transport.Options{Token: "fixture"}))
	require.NoError(t, err)
	defer handler.Shutdown()
	server := httptest.NewServer(handler)
	defer server.Close()
	ref := resource.SessionRef{SessionID: "original"}
	c := newServiceTestClient(t, "ws"+strings.TrimPrefix(server.URL, "http")+"/jsonrpc", "fixture")
	defer c.Close()
	sub, err := c.Subscribe(ctx, ref)
	require.NoError(t, err)
	defer sub.Close()
	// An actual SQLite trigger aborts the event/progress transaction after the
	// authoritative append. The Store must seal all potentially incomplete reads.
	dsn := (&url.URL{Scheme: "file", Path: filepath.Join(dir, "history.sqlite")}).String()
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	// Trigger removal can overlap a Service retry. Let the fault-injection
	// connection wait for that short transaction to release its lock.
	_, err = db.ExecContext(ctx, "PRAGMA busy_timeout=1000")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `CREATE TRIGGER fail_progress BEFORE UPDATE ON sync_progress BEGIN SELECT RAISE(ABORT, 'publication failure'); END`)
	require.NoError(t, err)
	fact, err := events.NewEvent(events.EventBase{EventID: uuid.NewString(), Namespace: "one", SessionName: "demo", SessionID: "original", ItemID: "fact", Time: time.Now().UTC()}, events.AgentMessage{MessageID: "fact", Content: []events.ContentBlock{events.Text("committed before SQL failure")}}, d.Source)
	require.NoError(t, err)
	var next events.SessionEvent
	observed := make(chan string, 2)
	if automatic {
		next, err = events.NewEvent(events.EventBase{EventID: uuid.NewString(), Namespace: "one", SessionName: "demo", SessionID: "original", ItemID: "next", Time: time.Now().UTC()}, events.AgentMessage{MessageID: "next", Content: []events.ContentBlock{events.Text("queued behind the pending fact")}}, d.Source)
		require.NoError(t, err)
		broadcast, err := svc.EventBroadcast(ref)
		require.NoError(t, err)
		require.NoError(t, broadcast.AddHandler(&observingHandler{required: true, handle: func(e events.SessionEvent) error {
			if e.EventID != fact.EventID && e.EventID != next.EventID {
				return nil
			}
			page, err := st.ListHistory(e.SessionID, store.HistoryQuery{})
			if err != nil {
				return err
			}
			if page.SyncedEventID == nil || *page.SyncedEventID != e.EventID {
				return fmt.Errorf("published event %q before it became readable", e.EventID)
			}
			select {
			case observed <- e.EventID:
			default:
				return fmt.Errorf("unexpected repeated publication of %q", e.EventID)
			}
			return nil
		}}))
	}
	require.NoError(t, d.Pipe.Send(ctx, fact))

	frames := make(chan events.SessionEvent, 1)
	go func() { event, _ := sub.Next(ctx); frames <- event }()
	require.Eventually(t, func() bool { _, e := os.Stat(filepath.Join(dir, ".events.append.pending.json")); return e == nil }, time.Second, time.Millisecond)
	if automatic {
		require.NoError(t, d.Pipe.Send(ctx, next))
	}
	select {
	case frame := <-frames:
		t.Fatalf("uncommitted publication: %+v", frame)
	case <-time.After(100 * time.Millisecond):
	}
	bytes, err := os.ReadFile(filepath.Join(dir, "sessions", "one", "demo", "eventlogs", base64.RawURLEncoding.EncodeToString([]byte("original")), "events.jsonl"))
	require.NoError(t, err)
	require.Contains(t, string(bytes), fact.EventID)
	pending, err := os.ReadFile(filepath.Join(dir, ".events.append.pending.json"))
	require.NoError(t, err)
	var intent struct {
		Data []byte `json:"data"`
	}
	require.NoError(t, json.Unmarshal(pending, &intent))
	require.Contains(t, string(intent.Data), fact.EventID)
	var sealed store.HistoryPage
	err = c.History(ctx, ref, store.HistoryQuery{}, &sealed)
	var public *runtime.OperationError
	require.ErrorAs(t, err, &public)
	require.Equal(t, "unavailable", public.Code)
	require.Equal(t, "history_replica_not_ready", public.Reason)
	// Metadata remains readable and writable while event SQL is sealed.
	before, err := meta.GetRuntime("agent")
	require.NoError(t, err)
	before.Spec.Config["updated"] = true
	updated, err := meta.UpdateRuntime(before)
	require.NoError(t, err)
	require.Greater(t, updated.Metadata.Generation, before.Metadata.Generation)
	var oldSQLCount, oldSQLEnd int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT file_count,file_end FROM sync_progress WHERE session_id='original'`).Scan(&oldSQLCount, &oldSQLEnd))
	require.Zero(t, oldSQLCount)
	require.Zero(t, oldSQLEnd)
	t.Logf("trigger blocking: JSONL bytes=%d; SQL count=%d end=%d; subscription received zero frames", len(bytes), oldSQLCount, oldSQLEnd)
	if automatic {
		_, err = db.ExecContext(ctx, "DROP TRIGGER fail_progress")
		require.NoError(t, err)
	} else {
		// Leave the fault active until automatic retries exhaust. The lane
		// keeps its original UUID for the same explicit settlement as before.
		require.Eventually(t, func() bool {
			e := svc.ReconcileHistory(ctx, ref)
			return e != nil && strings.Contains(e.Error(), "outcome_unknown")
		}, 4*time.Second, 10*time.Millisecond)
		require.NoError(t, db.Close())
		require.NoError(t, st.Reconcile())
		require.NoError(t, svc.ReconcileHistory(ctx, ref))
	}

	select {
	case event := <-frames:
		require.Equal(t, fact.EventID, event.EventID)
	case <-ctx.Done():
		t.Fatal("settled event was not published")
	}
	wantIDs := []string{fact.EventID}
	if automatic {
		second, err := sub.Next(ctx)
		require.NoError(t, err)
		require.Equal(t, next.EventID, second.EventID)
		wantIDs = append(wantIDs, next.EventID)
		quiet, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		_, err = sub.Next(quiet)
		cancel()
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Len(t, observed, 2)
		require.Equal(t, fact.EventID, <-observed)
		require.Equal(t, next.EventID, <-observed)
		encoded, err := json.Marshal(next)
		require.NoError(t, err)
		bytes = append(append(bytes, encoded...), '\n')
	}
	page, err := svc.ListHistoryEvents(resource.SessionRef{SessionID: "original"}, store.HistoryQuery{})
	require.NoError(t, err)
	require.Len(t, page.Events, len(wantIDs))
	for i, id := range wantIDs {
		require.Equal(t, id, page.Events[i].EventID)
	}
	require.Equal(t, wantIDs[len(wantIDs)-1], *page.SyncedEventID)
	after, err := os.ReadFile(filepath.Join(dir, "sessions", "one", "demo", "eventlogs", base64.RawURLEncoding.EncodeToString([]byte("original")), "events.jsonl"))
	require.NoError(t, err)
	require.Equal(t, bytes, after)
	t.Logf("settled: JSONL bytes=%d; history and subscription IDs=%v; synced=%s", len(after), wantIDs, *page.SyncedEventID)
	require.NoError(t, svc.Shutdown(ctx))
	require.NoError(t, st.Close())
	require.NoError(t, meta.Close())
	reopened, err := eventfile.Open(dir, false)
	require.NoError(t, err)
	defer reopened.Close()
	// An empty registry makes any accidental Runtime activation fail. Startup and
	// RPC history queries still return the original full fact without replay.
	restoredMeta, err := backend.Open(dir, metastore.Config{Backend: authority}, false)
	require.NoError(t, err)
	defer restoredMeta.Close()
	queryOnly := service.NewWithOptions(
		restoredMeta, reopened, runtime.NewRegistry(nil),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	defer func() { require.NoError(t, queryOnly.Shutdown(ctx)) }()
	broadcast, err := queryOnly.EventBroadcast(ref)
	require.NoError(t, err)
	var replayed atomic.Int32
	require.NoError(t, broadcast.AddHandler(&observingHandler{handle: func(events.SessionEvent) error {
		replayed.Add(1)
		return nil
	}}))
	serviceSub, err := queryOnly.SubscribeEvents(ref)
	require.NoError(t, err)
	defer serviceSub.Close()
	// Rebuild while consumers are registered: projection is independent of both
	// handlers and the (empty) Runtime registry, not just a quiet startup path.
	require.NoError(t, reopened.Reconcile())
	readHandler, err := transport.New(queryOnly, withServiceTestWriteTimeout(transport.Options{Token: "fixture"}))
	require.NoError(t, err)
	defer readHandler.Shutdown()
	readServer := httptest.NewServer(readHandler)
	defer readServer.Close()
	readClient := newServiceTestClient(t, "ws"+strings.TrimPrefix(readServer.URL, "http")+"/jsonrpc", "fixture")
	defer readClient.Close()
	var restored store.HistoryPage
	require.NoError(t, readClient.History(ctx, ref, store.HistoryQuery{Types: []string{"agent.message"}, Limit: 1}, &restored))
	require.Len(t, restored.Events, 1)
	require.Equal(t, fact.EventID, restored.Events[0].EventID)
	require.NotContains(t, string(after), "agent.message_chunk")
	t.Log("projection rebuild delivered zero events to existing subscribers and handlers")
	require.Zero(t, replayed.Load(), "history/rebuild must not invoke ordinary handlers")
	require.Empty(t, serviceSub.Events(), "history/rebuild must not supplement realtime delivery")
}
