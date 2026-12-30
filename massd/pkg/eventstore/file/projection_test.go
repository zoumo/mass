package file

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/wal"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/store"
)

func awaitProjected(t *testing.T, st *Store, id, last string) {
	t.Helper()
	require.Eventually(t, func() bool {
		got, err := st.GetSyncProgress(id)
		return err == nil && got != nil && *got == last
	}, 5*time.Second, 5*time.Millisecond, "SQLite did not reach %s for %s", last, id)
}

func appendFacts(t *testing.T, st *Store, id string, facts ...events.SessionEvent) {
	t.Helper()
	_, err := st.Append(id, facts)
	require.NoError(t, err)
}

func TestPrivateInputProgressSurvivesReadOnlyAndWritableReopen(t *testing.T) {
	dir := t.TempDir()
	writer, err := Open(dir, false)
	require.NoError(t, err)
	for _, test := range []struct {
		id     string
		public bool
	}{{id: "private"}, {id: "mixed", public: true}} {
		base := historyFact(t, test.id, 1, historyMessage())
		if test.public {
			appendFacts(t, writer, test.id, base)
		}
		privateBase := base.EventBase
		privateBase.EventID, privateBase.ItemID = uuid.NewString(), "request"
		private, err := events.NewEvent(privateBase, events.InputJournal{
			Request: agent.UserSubmitRequest{
				InputID: "request", AttemptID: uuid.NewString(),
				Purpose: agent.UserInputPurposeUser, Original: []agent.ContentBlock{events.Text("unpublished original")},
			},
			NativeID: "native", Generation: 1,
		}, events.Source{})
		require.NoError(t, err)
		appendFacts(t, writer, test.id, private)
		require.Eventually(t, func() bool {
			tx, err := writer.readProjection()
			if err != nil {
				return false
			}
			defer tx.Rollback()
			last, _, err := historyProgress(tx, test.id)
			return err == nil && last != nil && *last == private.EventID
		}, 5*time.Second, 5*time.Millisecond)
	}
	require.NoError(t, writer.Close())
	for _, readOnly := range []bool{true, false} {
		reader, err := Open(dir, readOnly)
		require.NoError(t, err)
		hidden := readHistoryPage(t, reader, "private", store.HistoryQuery{})
		require.Empty(t, hidden.Events)
		require.Nil(t, hidden.SyncedEventID)
		mixed := readHistoryPage(t, reader, "mixed", store.HistoryQuery{})
		require.Len(t, mixed.Events, 1)
		require.Equal(t, &mixed.Events[0].EventID, mixed.SyncedEventID)
		require.NoError(t, reader.Close())
	}
}

func holdProjectionWriter(t *testing.T, dir string) func() {
	t.Helper()
	db, err := projectionDB(filepath.Join(dir, "history.sqlite"), "rw", 1)
	require.NoError(t, err)
	conn, err := db.Conn(t.Context())
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), "BEGIN IMMEDIATE")
	require.NoError(t, err)
	return func() {
		_, err := conn.ExecContext(context.Background(), "ROLLBACK")
		require.NoError(t, err)
		require.NoError(t, conn.Close())
		require.NoError(t, db.Close())
	}
}

func TestLockedProjectionDoesNotBlockDurableAppendOrRead(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir, false)
	require.NoError(t, err)
	defer st.Close()
	one := historyFact(t, "first", 1, historyMessage())
	two := historyFact(t, "first", 2, historyMessage())
	other := historyFact(t, "second", 1, historyMessage())
	appendFacts(t, st, "first", one)
	awaitProjected(t, st, "first", one.EventID)
	release := holdProjectionWriter(t, dir)
	t.Cleanup(func() {
		if release != nil {
			release()
		}
	})
	appendFacts(t, st, "first", two)
	appendFacts(t, st, "second", other)
	require.Eventually(t, func() bool {
		status, e := st.ProjectionStatus("first")
		return e == nil && status.PendingRecords == 1 && status.PendingBytes > 0 && status.LastError != nil
	}, time.Second, 5*time.Millisecond)
	appendFacts(t, st, "first", two) // dedup still covers an unprojected fact
	conflict := two
	conflict.Time = conflict.Time.Add(time.Second)
	_, err = st.Append("first", []events.SessionEvent{conflict})
	require.ErrorContains(t, err, "conflict")

	reader, err := Open(dir, true)
	require.NoError(t, err)
	defer reader.Close()
	page := readHistoryPage(t, reader, "first", store.HistoryQuery{})
	requireHistoryIDs(t, page, one)
	require.Equal(t, &one.EventID, page.SyncedEventID)
	requireHistoryIDs(t, readHistoryPage(t, reader, "second", store.HistoryQuery{}))
	start, end, err := st.CommittedBounds("first", one.EventID)
	require.NoError(t, err)
	require.EqualValues(t, 1, start)
	require.EqualValues(t, 2, end)
	committed, err := st.ReadCommitted("first", 2)
	require.NoError(t, err)
	require.Equal(t, two.EventID, committed.EventID)
	_, err = reader.ReadCommitted("first", 2)
	require.ErrorIs(t, err, store.ErrReadOnly)
	release()
	release = nil
	awaitProjected(t, reader, "first", two.EventID)
	awaitProjected(t, reader, "second", other.EventID)
	require.NoError(t, st.Close())
}

func TestProjectionSettlesCommitWithUnknownReply(t *testing.T) {
	dir := t.TempDir()
	firstCommit, proceed := make(chan struct{}), make(chan struct{})
	var attempts atomic.Int32
	st, err := openStore(dir, false, defaultProjectionLimits(), func(tx *sql.Tx) error {
		if attempts.Add(1) != 1 {
			return tx.Commit()
		}
		close(firstCommit)
		select {
		case <-proceed:
		case <-time.After(5 * time.Second):
			return errors.New("projection test did not release transaction")
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		return errors.New("lost SQLite commit reply")
	})
	require.NoError(t, err)
	defer st.Close()

	one := historyFact(t, "ordered", 1, historyMessage())
	two := historyFact(t, "ordered", 2, historyMessage())
	revision := historyFact(t, "ordered", 3, historyMessage())
	revision.ItemID = one.ItemID
	appendFacts(t, st, "ordered", one, revision)
	select {
	case <-firstCommit:
	case <-time.After(5 * time.Second):
		t.Fatal("projection did not reach commit")
	}
	appendFacts(t, st, "ordered", two)
	requireHistoryIDs(t, readHistoryPage(t, st, "ordered", store.HistoryQuery{}))
	close(proceed)
	awaitProjected(t, st, "ordered", two.EventID)
	requireHistoryIDs(t, readHistoryPage(t, st, "ordered", store.HistoryQuery{}), revision, two)
}

func TestHistoryRevisionsPreservePositionAndWAL(t *testing.T) {
	const session = "revisions"
	dir := t.TempDir()
	first := historyFact(t, session, 1, historyMessage())
	first.Meta = map[string]any{"old": true}
	second := historyFact(t, session, 2, historyMessage())
	revision := historyFact(t, session, 3, events.AgentMessage{
		MessageID: "history", Content: []events.ContentBlock{events.Text("replacement")},
	})
	revision.ItemID = first.ItemID
	revision.Time = first.Time.Add(-time.Hour)
	st, err := Open(dir, false)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, st.Close()) })
	written, err := st.AppendLive(session, []events.SessionEvent{first, second, revision, first})
	require.NoError(t, err)
	require.Equal(t, map[string]struct{}{first.EventID: {}, second.EventID: {}, revision.EventID: {}}, written)
	require.NoError(t, st.FlushHistory(session))
	awaitProjected(t, st, session, revision.EventID)
	front := readHistoryPage(t, st, session, store.HistoryQuery{Order: store.HistoryOrderAsc, Limit: 1})
	requireHistoryIDs(t, front, revision)
	require.Equal(t, revision.Payload(), front.Events[0].Payload())
	require.Equal(t, revision.Time, front.Events[0].Time)
	require.Empty(t, front.Events[0].Meta)
	require.NotEmpty(t, front.Next)
	require.NoError(t, st.Close())

	for _, mode := range []string{"read-only", "restart", "corrupt"} {
		t.Run(mode, func(t *testing.T) {
			if mode == "corrupt" {
				db, err := projectionDB(filepath.Join(dir, "history.sqlite"), "rw", 1)
				require.NoError(t, err)
				t.Cleanup(func() { assert.NoError(t, db.Close()) })
				_, err = db.ExecContext(t.Context(), `UPDATE event SET payload=x'00' WHERE position=1`)
				require.NoError(t, err)
				require.NoError(t, db.Close())
			}
			reader, err := Open(dir, mode == "read-only")
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, reader.Close()) })
			awaitProjected(t, reader, session, revision.EventID)
			page := readHistoryPage(t, reader, session, store.HistoryQuery{})
			requireHistoryIDs(t, page, revision, second)
			require.Equal(t, &revision.EventID, page.SyncedEventID)
			requireHistoryIDs(t, readHistoryPage(t, reader, session, store.HistoryQuery{After: front.Next}), second)
			if mode == "read-only" {
				return
			}
			progress, err := reader.Append(session, []events.SessionEvent{first})
			require.NoError(t, err)
			require.Equal(t, &revision.EventID, progress)
			conflict := revision
			conflict.EventID = first.EventID
			_, err = reader.Append(session, []events.SessionEvent{conflict})
			require.ErrorContains(t, err, "conflict")
			for index, want := range []events.SessionEvent{first, second, revision} {
				got, err := reader.ReadCommitted(session, uint64(index+1))
				require.NoError(t, err)
				require.Equal(t, want.EventID, got.EventID)
			}
		})
	}
}

func TestProjectionFreezeAndOrderedRecovery(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir, false)
	require.NoError(t, err)
	defer st.Close()
	first := historyFact(t, "ordered", 1, historyMessage())
	second := historyFact(t, "ordered", 2, historyMessage())
	third := historyFact(t, "ordered", 3, historyMessage())
	appendFacts(t, st, "ordered", first)
	awaitProjected(t, st, "ordered", first.EventID)

	release := holdProjectionWriter(t, dir)
	t.Cleanup(func() {
		if release != nil {
			release()
		}
	})
	appendFacts(t, st, "ordered", second)
	session := st.session("ordered")
	session.mu.Lock()
	original := session.log.writeBatch
	session.log.writeBatch = func(log *wal.Log, b *wal.Batch) error {
		if err := original(log, b); err != nil {
			return err
		}
		return errors.New("lost WAL write reply")
	}
	session.mu.Unlock()
	_, err = st.Append("ordered", []events.SessionEvent{third})
	require.ErrorIs(t, err, store.ErrReplicaNotReady)
	release()
	release = nil
	other := historyFact(t, "healthy", 1, historyMessage())
	appendFacts(t, st, "healthy", other)
	awaitProjected(t, st, "healthy", other.EventID)
	requireHistoryIDs(t, readHistoryPage(t, st, "ordered", store.HistoryQuery{}), first)
	_, _, err = st.CommittedBounds("ordered", "")
	require.ErrorIs(t, err, store.ErrReplicaNotReady)
	session.mu.Lock()
	session.log.writeBatch = original
	session.mu.Unlock()
	appendFacts(t, st, "ordered", third)
	awaitProjected(t, st, "ordered", third.EventID)
	requireHistoryIDs(t, readHistoryPage(t, st, "ordered", store.HistoryQuery{}), first, second, third)
}

func TestProjectionAdmissionAndIdleHandle(t *testing.T) {
	dir := t.TempDir()
	limits := defaultProjectionLimits()
	limits.records = 2
	limits.idle = 15 * time.Millisecond
	st, err := openStore(dir, false, limits, (*sql.Tx).Commit)
	require.NoError(t, err)
	defer st.Close()
	release := holdProjectionWriter(t, dir)
	t.Cleanup(func() {
		if release != nil {
			release()
		}
	})
	one := historyFact(t, "admission", 1, historyMessage())
	two := historyFact(t, "admission", 2, historyMessage())
	three := historyFact(t, "admission", 3, historyMessage())
	appendFacts(t, st, "admission", one, two)
	appendFacts(t, st, "admission", one)
	_, err = st.Append("admission", []events.SessionEvent{three})
	require.ErrorIs(t, err, errHistoryBacklog)
	release()
	release = nil
	awaitProjected(t, st, "admission", two.EventID)
	session := st.session("admission")
	require.Eventually(t, func() bool {
		session.mu.Lock()
		defer session.mu.Unlock()
		return session.log == nil
	}, time.Second, 5*time.Millisecond)
	appendFacts(t, st, "admission", three)
	require.NoError(t, st.Close())
	reader, err := Open(dir, true)
	require.NoError(t, err)
	defer reader.Close()
	requireHistoryIDs(t, readHistoryPage(t, reader, "admission", store.HistoryQuery{}), one, two, three)
}

func TestRejectedInitialBatchDoesNotBind(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir, false)
	require.NoError(t, err)
	defer st.Close()
	one := historyFact(t, "initial", 1, historyMessage())
	conflict := one
	conflict.Time = one.Time.Add(time.Second)
	_, err = st.Append("initial", []events.SessionEvent{one, conflict})
	require.ErrorContains(t, err, "conflict")
	require.Nil(t, st.session("initial"))
	require.NoDirExists(t, filepath.Join(dir, "sessions"))
	one.Namespace = "retry"
	appendFacts(t, st, "initial", one)
	awaitProjected(t, st, "initial", one.EventID)
}

func TestWritableStartupRejectsCheckpointAheadWithoutRewritingHistory(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir, false)
	require.NoError(t, err)
	fact := historyFact(t, "ordered", 1, historyMessage())
	appendFacts(t, st, "ordered", fact)
	require.NoError(t, st.Close())
	path := filepath.Join(dir, "history.sqlite")
	db, err := projectionDB(path, "rw", 1)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), "UPDATE sync_progress SET position=2")
	require.NoError(t, err)
	require.NoError(t, db.Close())
	before, err := os.ReadFile(path)
	require.NoError(t, err)

	reopened, err := Open(dir, false)
	require.Nil(t, reopened)
	require.ErrorIs(t, err, errProjectionAhead)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestWritableStartupRejectsCorruptWALReadonlyUsesSQLite(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir, false)
	require.NoError(t, err)
	fact := historyFact(t, "ordered", 1, historyMessage())
	appendFacts(t, st, "ordered", fact)
	require.NoError(t, st.Close())
	binding, err := walBinding(dir, identity{Namespace: "default", Name: "ordered", SessionID: "ordered"}, false)
	require.NoError(t, err)
	path := filepath.Join(binding, firstWALSegment)
	saved, err := os.ReadFile(path)
	require.NoError(t, err)
	damaged := append(bytes.Clone(saved), 0x80) // incomplete size prefix
	require.NoError(t, os.WriteFile(path, damaged, 0o600))
	reader, err := Open(dir, true)
	require.NoError(t, err)
	requireHistoryIDs(t, readHistoryPage(t, reader, "ordered", store.HistoryQuery{}), fact)
	require.NoError(t, reader.Close())
	reopened, err := Open(dir, false)
	require.Nil(t, reopened)
	require.ErrorIs(t, err, errWALCorrupt)
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, damaged, got)
}

func TestRejectedDiskReserveDoesNotBind(t *testing.T) {
	dir := t.TempDir()
	limits := defaultProjectionLimits()
	limits.freeBytes = ^uint64(0) / 2
	st, err := openStore(dir, false, limits, (*sql.Tx).Commit)
	require.NoError(t, err)
	defer st.Close()
	one := historyFact(t, "initial", 1, historyMessage())
	_, err = st.Append("initial", []events.SessionEvent{one})
	require.ErrorIs(t, err, errHistoryDisk)
	require.NoDirExists(t, filepath.Join(dir, "sessions"))
}

func TestProjectionFairRound(t *testing.T) {
	dir := t.TempDir()
	hotCommit, releaseHot := make(chan struct{}), make(chan struct{})
	smallAt := make(chan uint64, 1)
	var first atomic.Bool
	st, err := openStore(dir, false, defaultProjectionLimits(), func(tx *sql.Tx) error {
		if first.CompareAndSwap(false, true) {
			close(hotCommit)
			select {
			case <-releaseHot:
			case <-time.After(5 * time.Second):
				return errors.New("projection test did not release first transaction")
			}
		}
		_, small, err := historyProgress(tx, "small")
		if err != nil {
			return err
		}
		if small != 0 {
			_, hot, err := historyProgress(tx, "hot")
			if err != nil {
				return err
			}
			select {
			case smallAt <- hot:
			default:
			}
		}
		return tx.Commit()
	})
	require.NoError(t, err)
	defer st.Close()
	hot := make([]events.SessionEvent, projectBatchRecords*3)
	for i := range hot {
		hot[i] = historyFact(t, "hot", i+1, historyMessage())
	}
	small := historyFact(t, "small", 1, historyMessage())
	appendFacts(t, st, "hot", hot...)
	select {
	case <-hotCommit:
	case <-time.After(5 * time.Second):
		t.Fatal("hot Session did not start projection")
	}
	appendFacts(t, st, "small", small)
	close(releaseHot)
	select {
	case hotBeforeSmall := <-smallAt:
		require.GreaterOrEqual(t, hotBeforeSmall, uint64(projectBatchRecords))
		require.LessOrEqual(t, hotBeforeSmall, uint64(2*projectBatchRecords))
	case <-time.After(5 * time.Second):
		t.Fatal("small Session did not receive its turn")
	}
	awaitProjected(t, st, "small", small.EventID)
	awaitProjected(t, st, "hot", hot[len(hot)-1].EventID)
	got := readHistoryPage(t, st, "hot", store.HistoryQuery{Limit: len(hot)})
	requireHistoryIDs(t, got, hot...)
}

func TestCloseWithLockedProjectionReturnsErrorAndReleasesWriter(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir, false)
	require.NoError(t, err)
	release := holdProjectionWriter(t, dir)
	t.Cleanup(func() {
		if release != nil {
			release()
		}
	})
	fact := historyFact(t, "pending", 1, historyMessage())
	appendFacts(t, st, "pending", fact)
	require.ErrorContains(t, st.Close(), "project Session pending")
	release()
	release = nil
	reopened, err := Open(dir, false)
	require.NoError(t, err, "Close must release the writer lock on projection error")
	defer reopened.Close()
	awaitProjected(t, reopened, "pending", fact.EventID)
	requireHistoryIDs(t, readHistoryPage(t, reopened, "pending", store.HistoryQuery{}), fact)
}

func TestStartupBusyProjectionIsNotReplaced(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir, false)
	require.NoError(t, err)
	fact := historyFact(t, "ordered", 1, historyMessage())
	appendFacts(t, st, "ordered", fact)
	require.NoError(t, st.Close())
	path := filepath.Join(dir, "history.sqlite")
	before, err := os.Stat(path)
	require.NoError(t, err)
	db, err := projectionDB(path, "rw", 1)
	require.NoError(t, err)
	defer db.Close()
	conn, err := db.Conn(t.Context())
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.ExecContext(t.Context(), "BEGIN EXCLUSIVE")
	require.NoError(t, err)
	reopened, err := Open(dir, false)
	require.Nil(t, reopened)
	require.ErrorContains(t, err, "locked")
	_, err = conn.ExecContext(t.Context(), "ROLLBACK")
	require.NoError(t, err)
	after, err := os.Stat(path)
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after))
}

func TestProjectionByteLimitAllowsSingleOversizeEvent(t *testing.T) {
	dir := t.TempDir()
	limits := defaultProjectionLimits()
	limits.bytes = 1
	st, err := openStore(dir, false, limits, (*sql.Tx).Commit)
	require.NoError(t, err)
	defer st.Close()
	release := holdProjectionWriter(t, dir)
	t.Cleanup(func() {
		if release != nil {
			release()
		}
	})
	first := historyFact(t, "ordered", 1, historyMessage())
	next := historyFact(t, "ordered", 2, historyMessage())
	appendFacts(t, st, "ordered", first)
	_, err = st.Append("ordered", []events.SessionEvent{next})
	require.ErrorIs(t, err, errHistoryBacklog)
	_, err = st.Append("oversize", []events.SessionEvent{
		historyFact(t, "oversize", 1, historyMessage()),
		historyFact(t, "oversize", 2, historyMessage()),
	})
	require.ErrorIs(t, err, errHistoryBacklog)
	require.Nil(t, st.session("oversize"))
	release()
	release = nil
	awaitProjected(t, st, "ordered", first.EventID)
	appendFacts(t, st, "ordered", next)
}
