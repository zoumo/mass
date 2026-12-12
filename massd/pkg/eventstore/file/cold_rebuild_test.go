package file

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/store"
)

func TestColdRebuildDoesNotBlockHealthyProjection(t *testing.T) {
	dir := t.TempDir()
	cold := seedColdRebuild(t, dir, "cold")
	st, err := prepareStore(dir, false, defaultProjectionLimits(), (*sql.Tx).Commit)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })

	opening, unblock := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(unblock) })
	t.Cleanup(release)
	st.startWorker(func(session *historySession) error {
		if session.identity.SessionID == "cold" {
			close(opening)
			<-unblock
		}
		return st.ensureWAL(session)
	})
	select {
	case <-opening:
	case <-time.After(5 * time.Second):
		t.Fatal("background cold WAL open did not reach the barrier")
	}

	var healthy []events.SessionEvent
	for i := 1; i <= 3; i++ {
		fact := historyFact(t, "healthy", i, events.AgentMessage{
			MessageID: "history", Content: []events.ContentBlock{events.Text(fmt.Sprintf("healthy round %d", i))},
		})
		healthy = append(healthy, fact)
		added, err := st.AppendLive("healthy", []events.SessionEvent{fact})
		require.NoError(t, err)
		require.Contains(t, added, fact.EventID)
		require.Eventually(t, func() bool {
			_, end, err := st.CommittedBounds("healthy", "")
			return err == nil && end == uint64(i)
		}, 2*time.Second, 5*time.Millisecond, "healthy background flush did not reach round %d", i)
		t.Logf("barrier held: healthy WAL durable through round %d", i)
		require.Eventually(t, func() bool {
			progress, err := st.GetSyncProgress("healthy")
			return err == nil && progress != nil && *progress == fact.EventID
		}, 2*time.Second, 5*time.Millisecond, "healthy SQLite progress did not reach round %d", i)
		page := readHistoryPage(t, st, "healthy", store.HistoryQuery{})
		requireEventPayloads(t, healthy, page.Events)
		require.Equal(t, &fact.EventID, page.SyncedEventID)
		t.Logf("barrier held: healthy SQLite returned %d ordered events through %s", i, fact.EventID)
	}
	requireHistoryIDs(t, readHistoryPage(t, st, "cold", store.HistoryQuery{}))

	release()
	awaitProjected(t, st, "cold", cold[len(cold)-1].EventID)
	requireEventPayloads(t, cold, readHistoryPage(t, st, "cold", store.HistoryQuery{}).Events)
	t.Logf("barrier released: cold SQLite returned all %d ordered events", len(cold))
}

func requireEventPayloads(t *testing.T, want, got []events.SessionEvent) {
	t.Helper()
	expected, err := json.Marshal(want)
	require.NoError(t, err)
	actual, err := json.Marshal(got)
	require.NoError(t, err)
	require.Equal(t, string(expected), string(actual))
}

func TestColdRebuildHandleTransfersToActiveWriter(t *testing.T) {
	dir := t.TempDir()
	cold := seedColdRebuild(t, dir, "cold")
	committing, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	var first sync.Once
	st, err := prepareStore(dir, false, defaultProjectionLimits(), func(tx *sql.Tx) error {
		first.Do(func() {
			close(committing)
			<-resume
		})
		return tx.Commit()
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	t.Cleanup(release)
	st.startWorker(st.ensureWAL)
	select {
	case <-committing:
	case <-time.After(5 * time.Second):
		t.Fatal("cold replay did not reach its first SQLite commit")
	}

	session := st.session("cold")
	session.mu.Lock()
	coldHandle := session.log
	session.mu.Unlock()
	require.NotNil(t, coldHandle)

	fact := historyFact(t, "cold", len(cold)+1, historyMessage())
	added, err := st.AppendLive("cold", []events.SessionEvent{cold[0], fact})
	require.NoError(t, err)
	require.Equal(t, map[string]struct{}{fact.EventID: {}}, added)
	require.NoError(t, st.FlushHistory("cold"))
	_, end, err := st.CommittedBounds("cold", "")
	require.NoError(t, err)
	require.Equal(t, uint64(len(cold)+1), end)

	release()
	awaitProjected(t, st, "cold", fact.EventID)
	session.mu.Lock()
	activeHandle := session.log
	session.mu.Unlock()
	require.Same(t, coldHandle, activeHandle)
	requireEventPayloads(t, append(cold, fact), readHistoryPage(t, st, "cold", store.HistoryQuery{}).Events)
	t.Logf("active writer reused the rebuild handle; SQLite and WAL reached %d unique events", end)
}

func TestCloseDrainsColdRebuildAndUnflushedHistory(t *testing.T) {
	dir := t.TempDir()
	cold := seedColdRebuild(t, dir, "cold")
	limits := defaultProjectionLimits()
	limits.flush = time.Hour
	st, err := prepareStore(dir, false, limits, (*sql.Tx).Commit)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })

	opening, unblock := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(unblock) })
	t.Cleanup(release)
	st.startWorker(func(session *historySession) error {
		close(opening)
		<-unblock
		return st.ensureWAL(session)
	})
	select {
	case <-opening:
	case <-time.After(5 * time.Second):
		t.Fatal("background cold WAL open did not reach the barrier")
	}

	last := historyFact(t, "healthy", 1, historyMessage())
	added, err := st.AppendLive("healthy", []events.SessionEvent{last})
	require.NoError(t, err)
	require.Contains(t, added, last.EventID)
	_, end, err := st.CommittedBounds("healthy", "")
	require.NoError(t, err)
	require.Zero(t, end)

	closed := make(chan error, 1)
	go func() { closed <- st.Close() }()
	require.Eventually(t, func() bool {
		st.gate.RLock()
		defer st.gate.RUnlock()
		return st.closed
	}, time.Second, time.Millisecond)
	select {
	case err := <-closed:
		t.Fatalf("Close returned while background cold WAL open was held: %v", err)
	default:
	}
	release()
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not drain both Sessions after the barrier was released")
	}
	reader, err := Open(dir, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	requireEventPayloads(t, cold, readHistoryPage(t, reader, "cold", store.HistoryQuery{}).Events)
	requireEventPayloads(t, []events.SessionEvent{last}, readHistoryPage(t, reader, "healthy", store.HistoryQuery{}).Events)
	t.Logf("after Close, read-only SQLite returned %d cold events and the final healthy event", len(cold))
}

func seedColdRebuild(t *testing.T, dir, id string) []events.SessionEvent {
	t.Helper()
	writer := storeWithManualFlush(t, dir)
	facts := make([]events.SessionEvent, projectBatchRecords+1)
	for i := range facts {
		facts[i] = historyFact(t, id, i+1, historyMessage())
	}
	appendFacts(t, writer, id, facts...)
	require.NoError(t, writer.Close())
	require.NoError(t, os.Remove(filepath.Join(dir, "history.sqlite")))
	return facts
}
