package file

import (
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/wal"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/store"
)

func storeWithManualFlush(t *testing.T, dir string) *Store {
	t.Helper()
	limits := defaultProjectionLimits()
	limits.flush = time.Hour
	st, err := openStore(dir, false, limits, (*sql.Tx).Commit)
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestLiveAppendCoalescesBeforeDurableProjection(t *testing.T) {
	st := storeWithManualFlush(t, t.TempDir())
	id := "live"
	first := historyFact(t, id, 1, historyMessage())
	second := historyFact(t, id, 2, historyMessage())
	for _, fact := range []events.SessionEvent{first, second} {
		added, err := st.AppendLive(id, []events.SessionEvent{fact})
		require.NoError(t, err)
		require.Equal(t, map[string]struct{}{fact.EventID: {}}, added)
	}
	duplicate, err := st.AppendLive(id, []events.SessionEvent{first})
	require.NoError(t, err)
	require.Empty(t, duplicate)
	_, err = st.CommittedPosition(id, first.EventID)
	require.ErrorIs(t, err, store.ErrNotFound)

	session := st.session(id)
	syncStarted, release := make(chan struct{}), make(chan struct{})
	reader := make(chan error, 1)
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	session.mu.Lock()
	session.log.syncLog = func(log *wal.Log) error {
		close(syncStarted)
		<-release
		return log.Sync()
	}
	session.mu.Unlock()
	go func() { reader <- st.flushHistoryRound() }()
	select {
	case <-syncStarted:
	case <-time.After(time.Second):
		t.Fatal("background WAL sync did not start")
	}
	requireHistoryIDs(t, readHistoryPage(t, st, id, store.HistoryQuery{}))
	releaseOnce.Do(func() { close(release) })
	require.NoError(t, <-reader)
	awaitProjected(t, st, id, second.EventID)
	requireHistoryIDs(t, readHistoryPage(t, st, id, store.HistoryQuery{}), first, second)
}

func TestLiveAppendFlushFailurePreservesDurablePrefix(t *testing.T) {
	dir := t.TempDir()
	st := storeWithManualFlush(t, dir)
	id := "live"
	first := historyFact(t, id, 1, historyMessage())
	second := historyFact(t, id, 2, historyMessage())
	third := historyFact(t, id, 3, historyMessage())
	appendFacts(t, st, id, first)
	awaitProjected(t, st, id, first.EventID)
	_, err := st.AppendLive(id, []events.SessionEvent{second})
	require.NoError(t, err)
	session := st.session(id)
	failure := errors.New("injected sync failure")
	session.mu.Lock()
	session.log.syncLog = func(*wal.Log) error { return failure }
	session.mu.Unlock()
	require.ErrorIs(t, st.flushHistoryRound(), failure)
	_, err = st.AppendLive(id, []events.SessionEvent{third})
	require.ErrorIs(t, err, failure)
	_, end, err := st.CommittedBounds(id, "")
	require.NoError(t, err)
	require.EqualValues(t, 1, end)
	requireHistoryIDs(t, readHistoryPage(t, st, id, store.HistoryQuery{}), first)

	session.mu.Lock()
	session.log.syncLog = (*wal.Log).Sync
	session.mu.Unlock()
	require.NoError(t, st.flushHistoryRound())
	awaitProjected(t, st, id, second.EventID)
	added, err := st.AppendLive(id, []events.SessionEvent{second, third})
	require.NoError(t, err)
	require.Equal(t, map[string]struct{}{third.EventID: {}}, added)
	require.NoError(t, st.Close())
	reopened, err := Open(dir, false)
	require.NoError(t, err)
	defer reopened.Close()
	requireHistoryIDs(t, readHistoryPage(t, reopened, id, store.HistoryQuery{}), first, second, third)
}

func TestReopenAfterLossOfUnflushedTail(t *testing.T) {
	const id = "live"
	if dir := os.Getenv("MASS_EVENTSTORE_UNFLUSHED_CRASH_DIR"); dir != "" {
		st := storeWithManualFlush(t, dir)
		second := historyFact(t, id, 2, historyMessage())
		added, err := st.AppendLive(id, []events.SessionEvent{second})
		require.NoError(t, err)
		require.Contains(t, added, second.EventID)
		_, durable, err := st.CommittedBounds(id, "")
		require.NoError(t, err)
		require.EqualValues(t, 1, durable)
		os.Exit(77)
	}

	dir := t.TempDir()
	st := storeWithManualFlush(t, dir)
	first := historyFact(t, id, 1, historyMessage())
	appendFacts(t, st, id, first)
	awaitProjected(t, st, id, first.EventID)
	segment := filepath.Join(st.session(id).log.path, "00000000000000000001")
	stat, err := os.Stat(segment)
	require.NoError(t, err)
	require.NoError(t, st.Close())

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestReopenAfterLossOfUnflushedTail$")
	cmd.Env = append(os.Environ(), "MASS_EVENTSTORE_UNFLUSHED_CRASH_DIR="+dir)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit, string(out))
	require.Equal(t, 77, exit.ExitCode(), string(out))
	written, err := os.Stat(segment)
	require.NoError(t, err)
	require.Greater(t, written.Size(), stat.Size())
	// Process exit leaves the OS cache intact. Drop the complete unflushed
	// suffix explicitly to exercise the power-loss recovery invariant.
	require.NoError(t, os.Truncate(segment, stat.Size()))

	reopened, err := Open(dir, false)
	require.NoError(t, err)
	defer reopened.Close()
	requireHistoryIDs(t, readHistoryPage(t, reopened, id, store.HistoryQuery{}), first)
	_, durable, err := reopened.CommittedBounds(id, "")
	require.NoError(t, err)
	require.EqualValues(t, 1, durable)
}
