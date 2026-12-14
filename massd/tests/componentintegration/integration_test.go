package componentintegration_test

import (
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/zoumo/mass/internal/massdtest"
	"github.com/zoumo/mass/internal/massdtest/fixture"
	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/codex"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
)

type IntegrationSuite struct{ suite.Suite }

// Blocks the identity commit while the real adapter already emitted initial idle.
type identityGate struct {
	metastore.MetaStore
	entered chan struct{}
	release chan struct{}
}

func (g *identityGate) CreateSession(r resource.Session) (resource.Session, error) {
	close(g.entered)
	<-g.release
	return g.MetaStore.CreateSession(r)
}

func (integrationSuite *IntegrationSuite) TestCodexIntegration() {
	t := integrationSuite.T()
	c := fixture.Context(t)
	path, work := fixture.CodexScenario(t)
	dir := t.TempDir()
	st, err := massdtest.OpenFileStores(dir, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	registry := runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"codex": codex.Factory{}})
	gate := &identityGate{MetaStore: st.Meta, entered: make(chan struct{}), release: make(chan struct{})}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(gate.release) }) }
	defer release()
	svc := service.NewWithOptions(
		gate, st.Events, registry,
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	t.Cleanup(func() { require.NoError(t, svc.Shutdown(fixture.Context(t))) })
	r, err := svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "codex"}, Spec: resource.RuntimeSpec{Type: "codex", Config: runtime.Config{"launch": map[string]any{"executable": mock, "scenario": path}}}})
	require.NoError(t, err)
	require.EqualValues(t, 1, r.Metadata.Generation)
	require.Equal(t, "stopped", r.Status.State)
	require.Zero(t, r.Status.AppliedGeneration)
	r, err = svc.StartRuntime(c, "codex")
	require.NoError(t, err)
	require.EqualValues(t, 1, r.Status.AppliedGeneration)
	type createdResult struct {
		value resource.Session
		err   error
	}
	created := make(chan createdResult, 1)
	go func() {
		value, createErr := svc.CreateSession(c, resource.Session{Metadata: resource.Metadata{Namespace: "default", Name: "demo"}, Spec: resource.SessionSpec{RuntimeRef: "codex", SessionSpec: runtime.SessionSpec{Cwd: work}}})
		created <- createdResult{value: value, err: createErr}
	}()
	select {
	case <-gate.entered:
	case <-c.Done():
		t.Fatal(c.Err())
	}
	_, err = svc.GetSession(resource.SessionRef{Namespace: "default", Name: "demo"})
	require.ErrorIs(t, err, store.ErrNotFound)
	_, err = svc.ListHistoryEvents(resource.SessionRef{SessionID: "codex-session"}, store.HistoryQuery{})
	require.ErrorIs(t, err, store.ErrNotFound)
	uncommitted, err := st.Events.ListHistory("codex-session", store.HistoryQuery{})
	require.NoError(t, err)
	require.Empty(t, uncommitted.Events)
	require.Nil(t, uncommitted.SyncedEventID)
	release()
	var opened createdResult
	select {
	case opened = <-created:
	case <-c.Done():
		t.Fatal(c.Err())
	}
	session, err := opened.value, opened.err
	require.NoError(t, err)
	require.Equal(t, "codex-session", session.Status.SessionID)
	id := resource.SessionRef{SessionID: session.Status.SessionID}
	name := resource.SessionRef{Namespace: "default", Name: "demo"}
	require.Eventually(t, func() bool { r, e := svc.GetSession(id); return e == nil && r.Status.State == events.Idle }, time.Second, 5*time.Millisecond)
	byID, err := svc.GetSession(id)
	require.NoError(t, err)
	byName, err := svc.GetSession(name)
	require.NoError(t, err)
	require.Equal(t, byID, byName)
	before, err := svc.ListHistoryEvents(id, store.HistoryQuery{})
	require.NoError(t, err)
	require.Empty(t, before.Events)
	require.Nil(t, before.SyncedEventID)
	t.Log("PASS no-input native identity; strict peer is waiting for separate turn/start")
	sub, err := svc.SubscribeEvents(name)
	require.NoError(t, err)
	defer sub.Close()
	observer, err := svc.SubscribeEvents(id)
	require.NoError(t, err)
	require.NoError(t, observer.Close())
	receipt, err := svc.SendPrompt(c, id, runtime.Input{Content: []events.ContentBlock{events.Text("hello")}})
	require.NoError(t, err)
	require.Equal(t, "turn-1", receipt.Submission)
	require.Equal(t, "turn-1", receipt.WorkID)
	require.Equal(t, runtime.Bool(true), receipt.Acceptance.NativeAccepted)
	persisted := []events.SessionEvent{}
	chunks := []string{}
	running := false
	for {
		event, err := nextSubscription(sub, c)
		require.NoError(t, err)
		require.Equal(t, "default", event.Namespace)
		require.Equal(t, "demo", event.SessionName)
		require.Equal(t, events.Source{}, event.Source(), "runtime source stays private")
		wire, err := json.Marshal(event)
		require.NoError(t, err)
		var envelope map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(wire, &envelope))
		if event.Native != nil {
			require.Equal(t, "codex", event.Native.AgentType)
			delete(envelope, "native")
		}
		if _, ok := event.Payload().(events.NativeEventPayload); ok {
			require.NotNil(t, event.Native)
			require.NotContains(t, envelope, "work")
			require.False(t, event.Persistent())
			continue
		}
		expectedWork := map[string]string{"id": receipt.WorkID}
		if state, ok := event.Payload().(events.StateUpdate); ok {
			require.NotNil(t, state.State)
			switch state.State {
			case events.Running:
				expectedWork["status"] = "active"
			case events.Idle:
				expectedWork["status"] = "terminal"
			default:
				t.Fatalf("unexpected state %q", state.State)
			}
		}
		workJSON, err := json.Marshal(expectedWork)
		require.NoError(t, err)
		require.JSONEq(t, string(workJSON), string(envelope["work"]))
		delete(envelope, "work")
		var meta map[string]json.RawMessage
		if raw, ok := envelope["_meta"]; ok {
			require.NoError(t, json.Unmarshal(raw, &meta))
		}
		if event.Type() == "user.message" {
			var codexMeta map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(meta["codex"], &codexMeta))
			require.JSONEq(t, `"turn-1"`, string(codexMeta["turnId"]))
		}
		// Only native provenance is opaque; sibling metadata must not expose work association.
		delete(meta, "codex")
		if meta != nil {
			envelope["_meta"], err = json.Marshal(meta)
			require.NoError(t, err)
		}
		projection, err := json.Marshal(envelope)
		require.NoError(t, err)
		for _, forbidden := range []string{`"seq"`, `"schemaVersion"`, `"run"`, `"work"`, `"turn-1"`} {
			require.NotContains(t, string(projection), forbidden)
		}
		if event.Persistent() {
			if event.Type() != "agent.tool_call" {
				require.Equal(t, time.Date(2026, 10, 20, 1, 2, 3, 0, time.UTC), event.Time)
			}
			persisted = append(persisted, event.WithoutNative())
		}
		if chunk, ok := event.Payload().(events.MessageChunk); ok {
			require.Equal(t, "message-1", chunk.MessageID)
			require.NotEmpty(t, event.ItemID)
			require.NotNil(t, chunk.Content[0].Text)
			chunks = append(chunks, chunk.Content[0].Text.Text)
		}
		if state, ok := event.Payload().(events.StateUpdate); ok && state.State != events.Unknown {
			if state.State == events.Running {
				running = true
			}
			if running && state.State == events.Idle {
				break
			}
		}
	}
	require.Equal(t, []string{"preview ", "only"}, chunks)
	require.Len(t, persisted, 4)
	require.Equal(t, events.Text("complete answer"), persisted[3].Payload().(events.AgentMessage).Content[0])
	page := awaitServiceHistory(t, svc, id, persisted[len(persisted)-1].EventID)
	for _, event := range persisted {
		requireCommittedFact(t, st.Events, event)
	}
	require.Equal(t, persisted, page.Events)
	for _, event := range page.Events {
		require.True(t, event.Persistent())
	}
	progress, err := st.Events.Append(session.Status.SessionID, persisted)
	require.NoError(t, err)
	require.Equal(t, page.SyncedEventID, progress)
	page2, err := st.Events.ListHistory(session.Status.SessionID, store.HistoryQuery{})
	require.NoError(t, err)
	require.Len(t, page2.Events, 4)
	require.NoError(t, sub.Close())
	t.Log("PASS separate input, typed events, delta-only previews, commit-before-publish, UUID retry")
	require.NoError(t, svc.Shutdown(c))
	require.NoError(t, st.Close())
	reopened, err := massdtest.OpenFileStores(dir, true)
	require.NoError(t, err)
	defer reopened.Close()
	offline := service.NewWithOptions(
		reopened.Meta, reopened.Events, nil,
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	savedID, err := offline.GetSession(id)
	require.NoError(t, err)
	savedName, err := offline.GetSession(name)
	require.NoError(t, err)
	require.Equal(t, savedID, savedName)
	require.Equal(t, session.Metadata.UID, savedID.Metadata.UID)
	history, err := offline.ListHistoryEvents(id, store.HistoryQuery{})
	require.NoError(t, err)
	require.Equal(t, page2, history)
	_, err = offline.SendPrompt(c, id, runtime.Input{Content: []events.ContentBlock{events.Text("no")}})
	require.Error(t, err)
	t.Log("PASS reopened read-only identity/history with no Registry or Driver")
}

func TestIntegrationSuite(t *testing.T) { suite.Run(t, new(IntegrationSuite)) }

// A live persistent event must already be in the authoritative WAL. Query
// visibility is asserted separately against a projected history snapshot.
func requireCommittedFact(t *testing.T, history service.EventStore, live events.SessionEvent) {
	t.Helper()
	position, err := history.CommittedPosition(live.SessionID, live.EventID)
	require.NoError(t, err)
	require.Positive(t, position)
	saved, err := history.ReadCommitted(live.SessionID, position)
	require.NoError(t, err)
	a, err := json.Marshal(live.WithoutNative())
	require.NoError(t, err)
	b, err := json.Marshal(saved)
	require.NoError(t, err)
	require.JSONEq(t, string(a), string(b))
}

func awaitServiceHistory(t *testing.T, svc *service.Service, ref resource.SessionRef, eventID string) store.HistoryPage {
	t.Helper()
	return fixture.AwaitHistory(t, eventID, func(page *store.HistoryPage) error {
		var err error
		*page, err = svc.ListHistoryEvents(ref, store.HistoryQuery{})
		return err
	})
}

func awaitRPCHistory(t *testing.T, c *client.Client, ref resource.SessionRef, query store.HistoryQuery, eventID string) store.HistoryPage {
	t.Helper()
	ctx := fixture.Context(t)
	return fixture.AwaitHistory(t, eventID, func(page *store.HistoryPage) error {
		return c.History(ctx, ref, query, page)
	})
}
