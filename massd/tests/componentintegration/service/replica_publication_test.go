package componentintegration_test

import (
	"context"
	"database/sql"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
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
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

// Verify the public boundary with a real SQLite error and a synthetic Driver.
func TestWALPublicationAndReconnectWhileSQLiteLags(t *testing.T) {
	for _, backendName := range []string{"", "file"} {
		name := backendName
		if name == "" {
			name = "default-sqlite"
		}
		t.Run(name, func(t *testing.T) { walPublicationReconnect(t, backendName) })
	}
}

func walPublicationReconnect(t *testing.T, backendName string) {
	dir := t.TempDir()
	meta, err := backend.Open(dir, metastore.Config{Backend: backendName}, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, meta.Close()) })
	st, err := eventfile.Open(dir, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })

	d := &fixture.WorkDriver{Pipe: runtimefixture.NewOutputs(16), Entered: make(chan context.Context, 1), Release: make(chan struct{})}
	svc := service.NewWithOptions(
		meta, st, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": fixture.WorkFactory{Driver: d}}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
	})

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}}})
	require.NoError(t, err)
	_, err = svc.StartRuntime(ctx, "agent")
	require.NoError(t, err)
	created, err := svc.CreateSession(ctx, resource.Session{Metadata: resource.Metadata{Namespace: "one", Name: "demo"}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/synthetic"}}})
	require.NoError(t, err)

	handler, err := transport.New(svc, withServiceTestWriteTimeout(transport.Options{Token: "fixture"}))
	require.NoError(t, err)
	defer handler.Shutdown()
	server := httptest.NewServer(handler)
	defer server.Close()
	ref := resource.SessionRef{Namespace: created.Metadata.Namespace, Name: created.Metadata.Name}
	c := newServiceTestClient(t, "ws"+strings.TrimPrefix(server.URL, "http")+"/jsonrpc", "fixture")
	defer c.Close()
	sub, err := c.Subscribe(ctx, ref)
	require.NoError(t, err)
	defer sub.Close()

	fact := func(item string) events.SessionEvent {
		e, err := events.NewEvent(events.EventBase{EventID: uuid.NewString(), Namespace: "one", SessionName: "demo", SessionID: "original", ItemID: item, Time: time.Now().UTC()}, events.AgentMessage{MessageID: item, Content: []events.ContentBlock{events.Text(item)}}, d.Source)
		require.NoError(t, err)
		return e
	}
	seed, liveA, liveB, missed := fact("seed"), fact("live-a"), fact("live-b"), fact("missed")
	observed := make(chan string, 8)
	broadcast, err := svc.EventBroadcast(ref)
	require.NoError(t, err)
	require.NoError(t, broadcast.AddHandler(&observingHandler{handle: func(e events.SessionEvent) error {
		if e.Persistent() {
			observed <- e.EventID
		}
		return nil
	}}))
	require.NoError(t, d.Pipe.Send(ctx, seed))
	got, err := sub.Next(ctx)
	require.NoError(t, err)
	require.Equal(t, seed.EventID, got.EventID)
	var initial store.HistoryPage
	require.Eventually(t, func() bool {
		err := fixture.SaveResult(&initial)(c.HistoryV7(ctx, ref, store.HistoryQuery{Order: store.HistoryOrderDesc}))
		return err == nil && initial.SyncedEventID != nil && *initial.SyncedEventID == seed.EventID
	}, 3*time.Second, 10*time.Millisecond)
	require.NotEmpty(t, initial.ResumeAfter)

	// Force every subsequent projection transaction to fail until reconnect.
	// The last successful history snapshot remains readable.
	dsn := (&url.URL{Scheme: "file", Path: filepath.Join(dir, "history.sqlite")}).String()
	db, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	_, err = db.ExecContext(ctx, "PRAGMA busy_timeout=1000")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `CREATE TRIGGER fail_projection BEFORE INSERT ON event WHEN NEW.session_id='original' BEGIN SELECT RAISE(ABORT, 'publication test'); END`)
	require.NoError(t, err)
	defer func() { _, _ = db.ExecContext(context.WithoutCancel(ctx), "DROP TRIGGER IF EXISTS fail_projection") }()

	for _, e := range []events.SessionEvent{liveA, liveB} {
		require.NoError(t, d.Pipe.Send(ctx, e))
		got, err := sub.Next(ctx)
		require.NoError(t, err)
		require.Equal(t, e.EventID, got.EventID)
	}
	var behind store.HistoryPage
	q := store.HistoryQuery{After: initial.ResumeAfter, Order: store.HistoryOrderAsc, Limit: 1}
	require.NoError(t, fixture.SaveResult(&behind)(c.HistoryV7(ctx, ref, q)))
	require.Empty(t, behind.Events)
	require.Empty(t, behind.Next)
	require.Equal(t, &seed.EventID, behind.SyncedEventID)
	require.Equal(t, initial.ResumeAfter, behind.ResumeAfter)

	require.NoError(t, sub.Close())
	// This subscriber witnesses the durable fact while the reconnecting
	// observer is absent. No new event is emitted after the reconnect.
	witness, err := svc.SubscribeEvents(ref)
	require.NoError(t, err)
	defer witness.Close()
	require.NoError(t, d.Pipe.Send(ctx, missed))
	select {
	case e := <-witness.Events():
		require.Equal(t, missed.EventID, e.EventID)
	case <-ctx.Done():
		t.Fatal("offline fact was not published")
	}

	reconnected, err := c.Subscribe(ctx, ref)
	require.NoError(t, err)
	defer reconnected.Close()
	var beforeCatchup store.HistoryPage
	require.NoError(t, fixture.SaveResult(&beforeCatchup)(c.HistoryV7(ctx, ref, q)))
	require.Empty(t, beforeCatchup.Events)
	require.Equal(t, initial.ResumeAfter, beforeCatchup.ResumeAfter)
	_, err = db.ExecContext(ctx, "DROP TRIGGER fail_projection")
	require.NoError(t, err)

	// Match the existing application's reconnect pattern: subscribe first,
	// then poll the ascending snapshot from the last projected cursor even
	// when no event arrives to trigger another history pull.
	var caught []string
	rendered := map[string]bool{seed.EventID: true, liveA.EventID: true, liveB.EventID: true}
	require.Eventually(t, func() bool {
		var page store.HistoryPage
		if err := fixture.SaveResult(&page)(c.HistoryV7(ctx, ref, q)); err != nil {
			return false
		}
		for _, event := range page.Events {
			caught = append(caught, event.EventID)
			rendered[event.EventID] = true
		}
		q.After = page.ResumeAfter
		return page.SyncedEventID != nil && *page.SyncedEventID == missed.EventID && page.Next == ""
	}, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, []string{liveA.EventID, liveB.EventID, missed.EventID}, caught)
	require.Len(t, rendered, 4)
	quiet, stop := context.WithTimeout(ctx, 50*time.Millisecond)
	_, err = reconnected.Next(quiet)
	stop()
	require.ErrorIs(t, err, context.DeadlineExceeded)
	for _, want := range []events.SessionEvent{seed, liveA, liveB, missed} {
		select {
		case id := <-observed:
			require.Equal(t, want.EventID, id)
		case <-ctx.Done():
			t.Fatal("ordinary handler did not observe expected event")
		}
	}
	require.Empty(t, observed, "projection and catch-up must not replay business handlers")

	require.NoError(t, svc.Shutdown(ctx))
	require.NoError(t, st.Close())
	reopened, err := eventfile.Open(dir, false)
	require.NoError(t, err)
	defer reopened.Close()
	var restored store.HistoryPage
	require.Eventually(t, func() bool {
		restored, err = reopened.ListHistory(created.Status.SessionID, store.HistoryQuery{Order: store.HistoryOrderAsc})
		return err == nil && len(restored.Events) == 4
	}, 3*time.Second, 10*time.Millisecond)
	require.Equal(t, &missed.EventID, restored.SyncedEventID)
}
