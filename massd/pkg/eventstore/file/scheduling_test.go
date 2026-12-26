package file

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/wal"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/store"
)

func TestSlowFlushDoesNotBlockHealthyHistory(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })

	first := historyFact(t, "slow", 1, historyMessage())
	second := historyFact(t, "slow", 2, historyMessage())
	appendFacts(t, st, "slow", first)
	awaitProjected(t, st, "slow", first.EventID)
	slow := st.session("slow")
	started, unblock := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(unblock) })
	t.Cleanup(release)
	slow.mu.Lock()
	slow.log.syncLog = func(log *wal.Log) error {
		close(started)
		<-unblock
		return log.Sync()
	}
	slow.mu.Unlock()
	_, err = st.AppendLive("slow", []events.SessionEvent{second})
	require.NoError(t, err)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("slow WAL sync did not start")
	}

	var healthy []events.SessionEvent
	for i := 1; i <= 3; i++ {
		event := historyFact(t, "fast", i, historyMessage())
		healthy = append(healthy, event)
		_, err = st.AppendLive("fast", []events.SessionEvent{event})
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			_, end, err := st.CommittedBounds("fast", "")
			return err == nil && end == uint64(i)
		}, 600*time.Millisecond, 5*time.Millisecond, "healthy durable tail did not reach %d", i)
		require.Eventually(t, func() bool {
			progress, err := st.GetSyncProgress("fast")
			return err == nil && progress != nil && *progress == event.EventID
		}, 600*time.Millisecond, 5*time.Millisecond, "healthy projection did not reach %d", i)
	}
	requireHistoryIDs(t, readHistoryPage(t, st, "slow", store.HistoryQuery{}), first)
	requireHistoryIDs(t, readHistoryPage(t, st, "fast", store.HistoryQuery{}), healthy...)

	last := historyFact(t, "fast", 4, historyMessage())
	healthy = append(healthy, last)
	_, err = st.AppendLive("fast", []events.SessionEvent{last})
	require.NoError(t, err)
	closed := make(chan error, 1)
	go func() { closed <- st.Close() }()
	require.Eventually(t, func() bool {
		st.gate.RLock()
		defer st.gate.RUnlock()
		return st.closed
	}, time.Second, time.Millisecond)
	select {
	case err := <-closed:
		t.Fatalf("Close returned before in-flight Sync was released: %v", err)
	default:
	}
	release()
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not settle the remaining tails")
	}
	reader, err := Open(dir, true)
	require.NoError(t, err)
	defer reader.Close()
	requireHistoryIDs(t, readHistoryPage(t, reader, "fast", store.HistoryQuery{}), healthy...)
	requireHistoryIDs(t, readHistoryPage(t, reader, "slow", store.HistoryQuery{}), first, second)
}

func TestSlowFlushDoesNotBlockProjectionSettlement(t *testing.T) {
	committing, commit := make(chan struct{}), make(chan struct{})
	finishCommit := sync.OnceFunc(func() { close(commit) })
	var firstCommit atomic.Bool
	st, err := openStore(t.TempDir(), false, defaultProjectionLimits(), func(tx *sql.Tx) error {
		if firstCommit.CompareAndSwap(false, true) {
			close(committing)
			<-commit
		}
		return tx.Commit()
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	t.Cleanup(finishCommit)
	syncing, unblock := make(chan struct{}), make(chan struct{})
	finishSync := sync.OnceFunc(func() { close(unblock) })
	t.Cleanup(finishSync)

	first := historyFact(t, "slow", 1, historyMessage())
	appendFacts(t, st, "slow", first)
	select {
	case <-committing:
	case <-time.After(5 * time.Second):
		t.Fatal("first batch did not reach its SQLite commit")
	}

	slow := st.session("slow")
	slow.mu.Lock()
	slow.log.syncLog = func(log *wal.Log) error {
		close(syncing)
		<-unblock
		return log.Sync()
	}
	slow.mu.Unlock()
	second := historyFact(t, "slow", 2, historyMessage())
	_, err = st.AppendLive("slow", []events.SessionEvent{second})
	require.NoError(t, err)
	select {
	case <-syncing:
	case <-time.After(5 * time.Second):
		t.Fatal("next WAL sync did not start")
	}

	fast := historyFact(t, "fast", 1, historyMessage())
	appendFacts(t, st, "fast", fast)
	finishCommit()
	require.Eventually(t, func() bool {
		progress, err := st.GetSyncProgress("fast")
		return err == nil && progress != nil && *progress == fast.EventID
	}, 600*time.Millisecond, 5*time.Millisecond, "projection remained blocked after SQLite commit")
	requireHistoryIDs(t, readHistoryPage(t, st, "slow", store.HistoryQuery{}), first)
	finishSync()
	awaitProjected(t, st, "slow", second.EventID)
}

func TestIdleHistoryReclaimedDuringContinuousProjection(t *testing.T) {
	limits := defaultProjectionLimits()
	limits.flush = time.Hour
	limits.idle = 150 * time.Millisecond
	committing, next, unblock := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var pause atomic.Bool
	st, err := openStore(t.TempDir(), false, limits, func(tx *sql.Tx) error {
		if pause.Load() {
			select {
			case committing <- struct{}{}:
				select {
				case <-next:
				case <-unblock:
				}
			case <-unblock:
			}
		}
		return tx.Commit()
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	t.Cleanup(func() { close(unblock) })

	idle := historyFact(t, "idle", 1, historyMessage())
	appendFacts(t, st, "idle", idle)
	idleSession := st.session("idle")
	idleSession.mu.Lock()
	idleSession.lastUse = time.Now().Add(time.Hour)
	idleSession.mu.Unlock()
	awaitProjected(t, st, "idle", idle.EventID)
	pending := historyFact(t, "pending", 1, historyMessage())
	_, err = st.AppendLive("pending", []events.SessionEvent{pending})
	require.NoError(t, err)

	pause.Store(true)
	facts := make([]events.SessionEvent, projectBatchRecords*3)
	for i := range facts {
		facts[i] = historyFact(t, "hot", i+1, historyMessage())
	}
	appendFacts(t, st, "hot", facts...)
	for round := range 3 {
		select {
		case <-committing:
		case <-time.After(5 * time.Second):
			t.Fatal("hot Session did not reach its next projection commit")
		}
		if progress, err := st.GetSyncProgress("pending"); err != nil || progress != nil {
			t.Fatalf("unsettled WAL unexpectedly projected: progress %v, error %v", progress, err)
		}
		pendingSession := st.session("pending")
		pendingSession.mu.Lock()
		retained := pendingSession.log != nil
		pendingSession.mu.Unlock()
		require.True(t, retained, "idle reclamation closed an unsettled WAL")
		if round == 0 {
			idleSession.mu.Lock()
			present := idleSession.log != nil
			idleSession.lastUse = time.Now().Add(-limits.idle)
			idleSession.mu.Unlock()
			require.True(t, present, "idle WAL was reclaimed before the test made it eligible")
		}
		require.Eventually(t, func() bool {
			idleSession.mu.Lock()
			defer idleSession.mu.Unlock()
			return idleSession.log == nil
		}, 600*time.Millisecond, 5*time.Millisecond, "settled idle WAL remained open during projection")
		next <- struct{}{}
	}
	awaitProjected(t, st, "hot", facts[len(facts)-1].EventID)
	requireHistoryIDs(t, readHistoryPage(t, st, "idle", store.HistoryQuery{}), idle)
	require.NoError(t, st.FlushHistory("pending"))
	pause.Store(false)
}

func TestRebuildDoesNotAccumulateOpenWALs(t *testing.T) {
	dir := t.TempDir()
	writer := storeWithManualFlush(t, dir)
	const maxRebuildHandles = 8
	const histories = 2 * maxRebuildHandles
	history := make(map[string][]events.SessionEvent, histories)
	for i := range histories {
		id := fmt.Sprintf("history-%d", i)
		facts := make([]events.SessionEvent, projectBatchRecords+1)
		for j := range facts {
			facts[j] = historyFact(t, id, j+1, historyMessage())
		}
		appendFacts(t, writer, id, facts...)
		history[id] = facts
	}
	require.NoError(t, writer.Close())
	require.NoError(t, os.Remove(filepath.Join(dir, "history.sqlite")))

	var observations sync.Mutex
	var peak []string
	var injected int
	openErrors := make(map[string]error)
	var st *Store
	st, err := prepareStore(dir, false, defaultProjectionLimits(), func(tx *sql.Tx) error {
		var holders []string
		for _, session := range st.sessionList() {
			session.mu.Lock()
			if session.log != nil {
				holders = append(holders, session.identity.SessionID)
			}
			session.mu.Unlock()
		}
		observations.Lock()
		if len(holders) > len(peak) {
			peak = holders
		}
		observations.Unlock()
		return tx.Commit()
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	sessions := st.sessionList()

	started, unblock := make(chan string, histories), make(chan struct{})
	release := sync.OnceFunc(func() { close(unblock) })
	failure := errors.New("injected cold WAL open failure")
	var repair atomic.Bool
	t.Cleanup(func() {
		repair.Store(true)
		release()
	})
	var failingID string // Set while all initial opens are behind the barrier.
	st.startWorker(func(session *historySession) error {
		select {
		case started <- session.identity.SessionID:
		default:
		}
		<-unblock
		id := session.identity.SessionID
		if id == failingID && !repair.Load() {
			observations.Lock()
			injected++
			observations.Unlock()
			return failure
		}
		err := st.ensureWAL(session)
		if err != nil {
			observations.Lock()
			openErrors[id] = err
			observations.Unlock()
		}
		return err
	})
	for range maxRebuildHandles {
		select {
		case failingID = <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("rebuild did not fill its opening slots")
		}
	}
	require.Never(t, func() bool { return len(started) != 0 }, 100*time.Millisecond, 5*time.Millisecond,
		"a ninth open started while all rebuild slots were occupied")
	t.Logf("%d concurrent cold opens reached the barrier for %d Sessions", maxRebuildHandles, histories)
	release()

	if err := waitForHealthyProjections(history, failingID, st.GetSyncProgress); err != nil {
		// A stalled open holds the Session lock. Report it as unknown without
		// waiting for it or releasing the fault before sampling.
		var holders, unknown []string
		for _, session := range sessions {
			id := session.identity.SessionID
			if !session.mu.TryLock() {
				unknown = append(unknown, id)
				continue
			}
			if session.log != nil {
				holders = append(holders, id)
			}
			session.mu.Unlock()
		}
		observations.Lock()
		t.Logf("WAL open: injected %s x%d (%v), unexpected errors=%v", failingID, injected, failure, openErrors)
		t.Logf("WAL handles: current=%d holders=%v unknown=%v, peak at commit=%d holders=%v",
			len(holders), holders, unknown, len(peak), peak)
		observations.Unlock()
		t.Fatal(err)
	}
	status, err := st.ProjectionStatus(failingID)
	require.NoError(t, err)
	require.ErrorIs(t, status.LastError, failure)
	requireHistoryIDs(t, readHistoryPage(t, st, failingID, store.HistoryQuery{}))
	t.Logf("%d other Sessions fully projected while one cold open kept failing", histories-1)
	repair.Store(true)
	for id, facts := range history {
		awaitProjected(t, st, id, facts[len(facts)-1].EventID)
		requireEventPayloads(t, facts, readHistoryPage(t, st, id, store.HistoryQuery{}).Events)
	}
	require.Eventually(t, func() bool {
		for _, session := range st.sessionList() {
			session.mu.Lock()
			open := session.log != nil
			session.mu.Unlock()
			if open {
				return false
			}
		}
		return true
	}, time.Second, 5*time.Millisecond, "rebuild did not release its handles after catch-up")
	require.NoError(t, st.Close())
	t.Logf("rebuilt %d Sessions with a peak of %d retained WAL handles at SQLite commit", histories, len(peak))
	require.LessOrEqual(t, len(peak), maxRebuildHandles, "rebuild retained too many WAL handles")
}
