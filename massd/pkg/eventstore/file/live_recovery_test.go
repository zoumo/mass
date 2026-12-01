package file

import (
	"bytes"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/internal/fileio"
	"github.com/zoumo/mass/massd/pkg/store"
)

func liveStore(t *testing.T) (*Store, *sql.DB) {
	t.Helper()
	st, err := Open(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: filepath.Join(st.dir, "history.sqlite")}).String())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return st, db
}

func liveFact(t *testing.T, sessionID, text string) events.SessionEvent {
	t.Helper()
	id := uuid.NewString()
	e, err := events.NewEvent(events.EventBase{
		EventID: id, Namespace: "default", SessionName: "demo", SessionID: sessionID, ItemID: id, Time: time.Now().UTC(),
	}, events.AgentMessage{MessageID: id, Content: []events.ContentBlock{events.Text(text)}}, events.NewSource())
	require.NoError(t, err)
	return e
}

func liveAppend(t *testing.T, st *Store, facts ...events.SessionEvent) string {
	t.Helper()
	got, err := st.Append(facts[0].SessionID, facts)
	require.NoError(t, err)
	require.NotNil(t, got)
	return *got
}

func liveCheckpoint(t *testing.T, q sqlQueryer, id string, expected historyIndex) {
	t.Helper()
	got, err := readSQLCheckpoint(q, id)
	require.NoError(t, err)
	require.Equal(t, expected, got)
	var rows int
	err = q.QueryRowContext(t.Context(), "SELECT count(*) FROM event WHERE session_id=?", id).Scan(&rows)
	require.NoError(t, err)
	require.Equal(t, expected.Count, rows)
	t.Logf("SQL %s: rows=%d file_end=%d synced=%s hash=%x", id, rows, got.End, got.Last, got.Hash)
}

func liveBytes(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}

func verifyLiveBatch(t *testing.T, st *Store, db *sql.DB, id string, facts ...events.SessionEvent) {
	t.Helper()
	page, err := st.ListHistory(id, store.HistoryQuery{})
	require.NoError(t, err)
	require.Len(t, page.Events, len(facts))
	for i, fact := range facts {
		require.True(t, fileio.Equal(fact, page.Events[i]))
	}
	require.Equal(t, facts[len(facts)-1].EventID, *page.SyncedEventID)
	progress, err := st.GetSyncProgress(id)
	require.NoError(t, err)
	require.Equal(t, page.SyncedEventID, progress)
	r := st.identities[id]
	path := st.historyPath(r)
	actual, err := scanHistory(bytes.NewReader(liveBytes(t, path)), r)
	require.NoError(t, err)
	require.NoError(t, st.checkCommit(r, actual))
	liveCheckpoint(t, db, id, *actual)
	require.NoFileExists(t, st.intentPath())
}

func TestLiveRecoveryAfterSQLiteCommitRollback(t *testing.T) {
	st, db := liveStore(t)
	old := liveFact(t, "native", "first committed")
	middle := liveFact(t, "native", "second committed")
	liveAppend(t, st, old, middle)
	prefix := *st.histories["native"]
	logPath := st.historyPath(st.identities["native"])
	oldCommit := liveBytes(t, st.commitPath(st.identities["native"]))
	oldLog := liveBytes(t, logPath)
	page, err := st.ListHistory("native", store.HistoryQuery{Limit: 1})
	require.NoError(t, err)

	// A real reader holds the rollback journal's shared lock. INSERT and the
	// progress UPDATE succeed, then SQLite COMMIT fails and rolls them back.
	reader, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { _ = reader.Rollback() }()
	liveCheckpoint(t, reader, "native", prefix)
	one := liveFact(t, "native", "pending one")
	two := liveFact(t, "native", "pending two")
	other := liveFact(t, "other", "cross-session write")
	_, err = st.Append("native", []events.SessionEvent{one, two})
	require.ErrorIs(t, err, store.ErrAppendPending)
	require.ErrorContains(t, err, "SQLITE_BUSY")
	intent := st.pending.intent
	durableLog := liveBytes(t, logPath)
	require.Equal(t, append(bytes.Clone(oldLog), intent.Data...), durableLog)
	require.Equal(t, oldCommit, liveBytes(t, st.commitPath(st.identities["native"])))
	t.Logf("COMMIT blocked: intent offset=%d bytes=%d final file end=%d", intent.Offset, len(intent.Data), len(durableLog))
	_, err = st.ListHistory("native", store.HistoryQuery{})
	require.ErrorIs(t, err, store.ErrReplicaNotReady)
	_, err = st.GetSyncProgress("native")
	require.ErrorIs(t, err, store.ErrReplicaNotReady)
	_, err = st.Append("other", []events.SessionEvent{other})
	require.ErrorIs(t, err, store.ErrAppendPending)
	require.NotContains(t, st.identities, "other")
	liveCheckpoint(t, reader, "native", prefix)
	require.NoError(t, reader.Rollback())

	// Keep this guard through recovery to catch any rewrite of the old prefix.
	_, err = db.ExecContext(t.Context(), `CREATE TRIGGER reject_prefix_rewrite BEFORE INSERT ON event
		WHEN NEW.session_id='native' AND NEW.position<=2
		BEGIN SELECT RAISE(ABORT,'old row rewritten'); END`)
	require.NoError(t, err)
	info := st.sql.fileInfo
	require.Equal(t, other.EventID, liveAppend(t, st, other))
	require.True(t, os.SameFile(info, st.sql.fileInfo))
	require.Equal(t, durableLog, liveBytes(t, logPath))
	verifyLiveBatch(t, st, db, "native", old, middle, one, two)
	verifyLiveBatch(t, st, db, "other", other)

	next, err := st.ListHistory("native", store.HistoryQuery{After: page.Next})
	require.NoError(t, err)
	require.Equal(t, middle.EventID, next.Events[0].EventID)
	require.Equal(t, two.EventID, liveAppend(t, st, one, two))
	changed := one
	changed.ItemID = "conflict"
	_, err = st.Append("native", []events.SessionEvent{changed})
	require.ErrorContains(t, err, "eventId content conflict")
}

func TestLiveRecoveryAfterUnknownSQLiteCommit(t *testing.T) {
	for _, fault := range []string{"lost-result", "tampered-row", "incompatible-schema"} {
		t.Run(fault, func(t *testing.T) {
			st, db := liveStore(t)
			old, next := liveFact(t, "native", "old"), liveFact(t, "native", "new")
			liveAppend(t, st, old)
			r := st.identities["native"]
			oldCommit := liveBytes(t, st.commitPath(r))
			var commits int
			st.appendCommit = func(tx *sql.Tx) error {
				if err := tx.Commit(); err != nil {
					return err
				}
				commits++
				if commits == 1 {
					return errors.New("injected lost SQLite commit result")
				}
				return nil
			}
			_, err := st.Append("native", []events.SessionEvent{next})
			require.ErrorIs(t, err, store.ErrAppendPending)
			require.ErrorContains(t, err, "lost SQLite commit result")
			liveCheckpoint(t, db, "native", *st.pending.target)
			require.Equal(t, oldCommit, liveBytes(t, st.commitPath(r)))
			durableLog := liveBytes(t, st.historyPath(r))
			t.Logf("unknown COMMIT: intent offset=%d final file end=%d", st.pending.intent.Offset, len(durableLog))
			info := st.sql.fileInfo
			switch fault {
			case "tampered-row":
				_, err = db.ExecContext(t.Context(), "UPDATE event SET type='invalid' WHERE session_id='native' AND position=2")
				require.NoError(t, err)
			case "incompatible-schema":
				_, err = db.ExecContext(t.Context(), "DROP INDEX event_type")
				require.NoError(t, err)
			}
			require.Equal(t, next.EventID, liveAppend(t, st, next))
			require.Equal(t, durableLog, liveBytes(t, st.historyPath(r)))
			if fault == "lost-result" {
				require.Equal(t, 1, commits, "recovery must not commit the SQL batch again")
				require.True(t, os.SameFile(info, st.sql.fileInfo))
			} else {
				require.Equal(t, 2, commits, "invalid SQL must rebuild and write the original batch once")
				require.False(t, os.SameFile(info, st.sql.fileInfo))
				require.NoError(t, db.Close())
				db, err = sql.Open("sqlite", (&url.URL{Scheme: "file", Path: filepath.Join(st.dir, "history.sqlite")}).String())
				require.NoError(t, err)
				defer db.Close()
			}
			verifyLiveBatch(t, st, db, "native", old, next)
		})
	}
}

func TestLiveRecoveryVerifiesAndCatchesUpEarlierSQLCheckpoint(t *testing.T) {
	st, db := liveStore(t)
	one, two, pending := liveFact(t, "native", "one"), liveFact(t, "native", "two"), liveFact(t, "native", "pending")
	liveAppend(t, st, one)
	first := *st.histories["native"]
	liveAppend(t, st, two)
	_, err := db.ExecContext(t.Context(), `CREATE TRIGGER block_progress BEFORE UPDATE ON sync_progress
		BEGIN SELECT RAISE(ABORT,'blocked'); END`)
	require.NoError(t, err)
	_, err = st.Append("native", []events.SessionEvent{pending})
	require.ErrorIs(t, err, store.ErrAppendPending)

	tx, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(t.Context(), `DROP TRIGGER block_progress;
		DELETE FROM event WHERE session_id='native' AND position>1;
		CREATE TRIGGER reject_prefix_rewrite BEFORE INSERT ON event WHEN NEW.position=1
		BEGIN SELECT RAISE(ABORT,'first row rewritten'); END`)
	require.NoError(t, err)
	require.NoError(t, checkpoint(tx, "native", &first))
	require.NoError(t, tx.Commit())
	liveCheckpoint(t, db, "native", first)
	info := st.sql.fileInfo

	require.Equal(t, pending.EventID, liveAppend(t, st, pending))
	require.True(t, os.SameFile(info, st.sql.fileInfo))
	verifyLiveBatch(t, st, db, "native", one, two, pending)
}

func TestLiveRecoveryRejectsChangedAuthorityBeforeRepair(t *testing.T) {
	for _, damage := range []string{"divergent-tail", "changed-prefix", "other-session", "changed-intent"} {
		t.Run(damage, func(t *testing.T) {
			st, db := liveStore(t)
			old := liveFact(t, "native", "original prefix")
			other := liveFact(t, "other", "original other")
			liveAppend(t, st, old)
			liveAppend(t, st, other)
			prefix := *st.histories["native"]
			logPath := st.historyPath(st.identities["native"])
			realOpen := st.appendOpen
			st.appendOpen = func(path string) (appendFile, error) {
				f, err := realOpen(path)
				if err != nil {
					return nil, err
				}
				return failingAppendFile{File: f.(*os.File), stage: "partial-write"}, nil
			}
			pending := liveFact(t, "native", "pending")
			_, err := st.Append("native", []events.SessionEvent{pending})
			require.ErrorContains(t, err, "outcome_unknown")
			require.NotErrorIs(t, err, store.ErrAppendPending)
			st.appendOpen = realOpen

			switch damage {
			case "divergent-tail":
				data := liveBytes(t, logPath)
				data[prefix.End] = '!'
				require.NoError(t, os.WriteFile(logPath, data, 0o600))
			case "changed-prefix":
				data := bytes.Replace(liveBytes(t, logPath), []byte("original prefix"), []byte("modified prefix"), 1)
				require.NoError(t, os.WriteFile(logPath, data, 0o600))
			case "other-session":
				path := st.historyPath(st.identities["other"])
				data := bytes.Replace(liveBytes(t, path), []byte("original other"), []byte("modified other"), 1)
				require.NoError(t, os.WriteFile(path, data, 0o600))
			case "changed-intent":
				intent := st.pending.intent
				intent.Data = bytes.Replace(intent.Data, []byte("pending"), []byte("changed"), 1)
				require.NoError(t, fileio.AtomicFile(st.intentPath(), intent))
			}
			log, intent := liveBytes(t, logPath), liveBytes(t, st.intentPath())
			_, err = st.Append("native", []events.SessionEvent{pending})
			require.ErrorContains(t, err, "outcome_unknown")
			require.NotErrorIs(t, err, store.ErrAppendPending)
			require.Equal(t, log, liveBytes(t, logPath))
			require.Equal(t, intent, liveBytes(t, st.intentPath()))
			liveCheckpoint(t, db, "native", prefix)
			t.Logf("rejected %s: JSONL bytes=%d and intent preserved", damage, len(log))
		})
	}
}
