package file

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/wal"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/store"
)

func TestIndexReadFailureRecoversInPlace(t *testing.T) {
	dir := t.TempDir()
	st := storeWithManualFlush(t, dir)
	const id = "live"
	first := historyFact(t, id, 1, historyMessage())
	second := historyFact(t, id, 2, historyMessage())
	appendFacts(t, st, id, first)
	awaitProjected(t, st, id, first.EventID)

	// Leave a durable backlog so the worker also exercises the failing
	// index. Take the Session lock across the fault and durability barrier.
	session := st.session(id)
	_, err := st.AppendLive(id, []events.SessionEvent{second})
	require.NoError(t, err)
	empty, err := os.CreateTemp(dir, "empty-index")
	require.NoError(t, err)
	blockedDir := filepath.Join(dir, "no-index-directory")
	t.Setenv("TMPDIR", blockedDir)
	session.mu.Lock()
	original := session.log.index.file
	session.log.index.file = empty
	flushErr := st.flushHistoryLocked(session)
	session.mu.Unlock()
	require.NoError(t, original.Close())
	require.NoError(t, flushErr)

	require.Eventually(t, func() bool {
		status, err := st.ProjectionStatus(id)
		return err == nil && status.PendingRecords == 1 && errors.Is(status.LastError, errWALIndex)
	}, time.Second, time.Millisecond)
	_, err = st.ReadCommitted(id, 1)
	require.ErrorIs(t, err, errWALIndex)
	require.NotErrorIs(t, err, errWALCorrupt)
	third := historyFact(t, id, 3, historyMessage())
	_, err = st.AppendLive(id, []events.SessionEvent{third})
	require.ErrorIs(t, err, errWALIndex)
	require.NotErrorIs(t, err, store.ErrReplicaNotReady)
	requireHistoryIDs(t, readHistoryPage(t, st, id, store.HistoryQuery{}), first)

	// Restore scratch space without replacing the Store, WAL, or SQLite.
	require.NoError(t, os.Mkdir(blockedDir, 0o700))
	awaitProjected(t, st, id, second.EventID)
	got, err := st.ReadCommitted(id, 1)
	require.NoError(t, err)
	require.Equal(t, first.EventID, got.EventID)
	added, err := st.AppendLive(id, []events.SessionEvent{first, second, third})
	require.NoError(t, err)
	require.Equal(t, map[string]struct{}{third.EventID: {}}, added)
	conflict := first
	conflict.Time = conflict.Time.Add(time.Second)
	_, err = st.AppendLive(id, []events.SessionEvent{conflict})
	require.ErrorContains(t, err, "content conflict")
	require.NoError(t, st.FlushHistory(id))
	awaitProjected(t, st, id, third.EventID)
	requireHistoryIDs(t, readHistoryPage(t, st, id, store.HistoryQuery{}), first, second, third)
	require.NoError(t, st.Close())
}

func TestIndexLookupFailureIsRetryable(t *testing.T) {
	st := storeWithManualFlush(t, t.TempDir())
	const id = "live"
	first := historyFact(t, id, 1, historyMessage())
	appendFacts(t, st, id, first)
	awaitProjected(t, st, id, first.EventID)
	session := st.session(id)
	session.mu.Lock()
	// Change an ID byte so the faulty index would otherwise miss a retry.
	_, err := session.log.index.file.WriteAt([]byte{'x'}, 0)
	session.mu.Unlock()
	require.NoError(t, err)
	_, err = st.CommittedPosition(id, first.EventID)
	require.ErrorIs(t, err, errWALIndexMismatch)
	position, err := st.CommittedPosition(id, first.EventID)
	require.NoError(t, err)
	require.EqualValues(t, 1, position)

	session.mu.Lock()
	_, err = session.log.index.file.WriteAt([]byte{'x'}, 0)
	session.mu.Unlock()
	require.NoError(t, err)
	_, err = st.AppendLive(id, []events.SessionEvent{first})
	require.ErrorIs(t, err, errWALIndexMismatch)
	added, err := st.AppendLive(id, []events.SessionEvent{first})
	require.NoError(t, err)
	require.Empty(t, added)
}

func TestIndexDigestMismatchVerifiesWAL(t *testing.T) {
	for _, tamperWAL := range []bool{false, true} {
		name := "scratch-only"
		if tamperWAL {
			name = "authority-changed"
		}
		t.Run(name, func(t *testing.T) {
			st := storeWithManualFlush(t, t.TempDir())
			const id = "live"
			first := historyFact(t, id, 1, historyMessage())
			appendFacts(t, st, id, first)
			awaitProjected(t, st, id, first.EventID)
			session := st.session(id)
			session.mu.Lock()
			index := session.log.index
			segment := filepath.Join(session.log.path, firstWALSegment)
			var leaf [indexLeafSize]byte
			_, readErr := index.file.ReadAt(leaf[:], 0)
			leaf[walIDSize] ^= 1
			setIndexChecksum(leaf[:])
			_, writeErr := index.file.WriteAt(leaf[:], 0)
			var damaged []byte
			if tamperWAL {
				changed := first
				changed.Time = changed.Time.Add(time.Second)
				damaged = walFrame(t, changed)
				writeErr = errors.Join(writeErr, os.WriteFile(segment, damaged, 0o600))
			}
			session.mu.Unlock()
			require.NoError(t, readErr)
			require.NoError(t, writeErr)

			got, err := st.ReadCommitted(id, 1)
			if tamperWAL {
				require.ErrorIs(t, err, errWALCorrupt)
				require.NotErrorIs(t, err, errWALIndex)
				require.ErrorContains(t, err, "confirmed WAL prefix changed")
				_, err = st.AppendLive(id, []events.SessionEvent{first})
				require.ErrorIs(t, err, errWALCorrupt)
				require.ErrorIs(t, st.Close(), errWALCorrupt)
				still, err := os.ReadFile(segment)
				require.NoError(t, err)
				require.Equal(t, damaged, still)
				return
			}
			require.NoError(t, err)
			require.Equal(t, first.EventID, got.EventID)
			added, err := st.AppendLive(id, []events.SessionEvent{first})
			require.NoError(t, err)
			require.Empty(t, added)
		})
	}
}

func TestIdleIndexCloseErrorDoesNotRetainClosedHandle(t *testing.T) {
	limits := defaultProjectionLimits()
	limits.flush = time.Hour
	limits.idle = 100 * time.Millisecond
	st, err := openStore(t.TempDir(), false, limits, (*sql.Tx).Commit)
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	const id = "idle"
	first := historyFact(t, id, 1, historyMessage())
	appendFacts(t, st, id, first)
	session := st.session(id)
	session.mu.Lock()
	session.lastUse = time.Now().Add(time.Hour)
	session.mu.Unlock()
	awaitProjected(t, st, id, first.EventID)

	// A WAL close failure leaves ownership with the Session. A later close
	// reaches the already closed scratch file and must release ownership.
	closeAttempt := make(chan struct{}, 1)
	retryable := errors.New("injected retryable WAL close failure")
	session.mu.Lock()
	w := session.log
	oldWAL, oldIndex := w.log, w.index.file
	err = oldIndex.Close()
	w.closeLog = func(*wal.Log) error {
		select {
		case closeAttempt <- struct{}{}:
		default:
		}
		return retryable
	}
	session.lastUse = time.Now().Add(-time.Hour)
	session.mu.Unlock()
	require.NoError(t, err)
	select {
	case <-closeAttempt:
	case <-time.After(time.Second):
		t.Fatal("idle worker did not attempt close")
	}

	session.mu.Lock()
	retained := session.log == w && !w.closed && w.log == oldWAL
	w.closeLog = closeWALHandle
	session.mu.Unlock()
	require.True(t, retained)
	require.Eventually(t, func() bool {
		session.mu.Lock()
		defer session.mu.Unlock()
		return session.log == nil
	}, time.Second, time.Millisecond)
	require.ErrorIs(t, oldWAL.Sync(), wal.ErrClosed)
	require.NoError(t, w.close())

	var callers sync.WaitGroup
	readErrors := make(chan error, 8)
	for range cap(readErrors) {
		callers.Go(func() {
			_, err := st.ReadCommitted(id, 1)
			readErrors <- err
		})
	}
	callers.Wait()
	close(readErrors)
	for err := range readErrors {
		require.NoError(t, err)
	}
	session.mu.Lock()
	reopened := session.log
	session.mu.Unlock()
	require.NotSame(t, w, reopened)

	closeErrors := make(chan error, 8)
	for range cap(closeErrors) {
		callers.Go(func() { closeErrors <- st.Close() })
	}
	callers.Wait()
	close(closeErrors)
	for err := range closeErrors {
		require.NoError(t, err)
	}
	require.True(t, reopened.closed)
	require.Nil(t, reopened.log)
	require.Nil(t, reopened.index)
}

func TestIndexInsertFailureSettlesUnpublishedBatch(t *testing.T) {
	dir := t.TempDir()
	st := storeWithManualFlush(t, dir)
	const id = "live"
	first := historyFact(t, id, 1, historyMessage())
	second := historyFact(t, id, 2, historyMessage())
	third := historyFact(t, id, 3, historyMessage())
	appendFacts(t, st, id, first)
	awaitProjected(t, st, id, first.EventID)
	session := st.session(id)

	// Lookups still work using the copied scratch index. Its descriptor
	// rejects insertion only after WriteBatch has accepted the WAL bytes.
	var leaf [indexRecordSize]byte
	session.mu.Lock()
	_, err := session.log.index.file.ReadAt(leaf[:], 0)
	session.mu.Unlock()
	require.NoError(t, err)
	copyPath := filepath.Join(dir, "read-only-index")
	require.NoError(t, os.WriteFile(copyPath, leaf[:], 0o600))
	readOnly, err := os.Open(copyPath)
	require.NoError(t, err)
	session.mu.Lock()
	original := session.log.index.file
	session.log.index.file = readOnly
	session.mu.Unlock()
	require.NoError(t, original.Close())

	added, err := st.AppendLive(id, []events.SessionEvent{second, third})
	require.ErrorIs(t, err, store.ErrReplicaNotReady)
	require.ErrorIs(t, err, errWALIndex)
	require.ErrorContains(t, err, "write WAL index")
	require.Empty(t, added)
	require.ErrorIs(t, st.FlushHistory(id), store.ErrReplicaNotReady)
	requireHistoryIDs(t, readHistoryPage(t, st, id, store.HistoryQuery{}), first)

	_, err = st.AppendLive(id, []events.SessionEvent{third})
	require.ErrorContains(t, err, "retry must match")
	added, err = st.AppendLive(id, []events.SessionEvent{first, second, third})
	require.NoError(t, err)
	require.Equal(t, map[string]struct{}{second.EventID: {}, third.EventID: {}}, added)
	added, err = st.AppendLive(id, []events.SessionEvent{second, third})
	require.NoError(t, err)
	require.Empty(t, added)
	conflict := third
	conflict.Time = conflict.Time.Add(time.Second)
	_, err = st.AppendLive(id, []events.SessionEvent{conflict})
	require.ErrorContains(t, err, "content conflict")
	require.NoError(t, st.FlushHistory(id))
	awaitProjected(t, st, id, third.EventID)
	requireHistoryIDs(t, readHistoryPage(t, st, id, store.HistoryQuery{}), first, second, third)
	require.NoError(t, st.Close())
}
