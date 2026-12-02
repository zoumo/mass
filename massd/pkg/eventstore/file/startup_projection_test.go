package file

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/store"
)

func TestStartupUsesCommittedProjectionAndCatchesUpValidPrefix(t *testing.T) {
	st, db := liveStore(t)
	id := "native"
	first := liveFact(t, id, "first")
	second := liveFact(t, id, "second")
	liveAppend(t, st, first)
	prefix := *st.histories[id]
	liveAppend(t, st, second)
	expected := *st.histories[id]
	path := filepath.Join(st.dir, "history.sqlite")

	require.NoError(t, st.Close())
	full, err := os.Stat(path)
	require.NoError(t, err)

	tx, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(t.Context(), "DELETE FROM event WHERE session_id=? AND position>?", id, prefix.Count)
	require.NoError(t, err)
	require.NoError(t, checkpoint(tx, id, &prefix))
	require.NoError(t, tx.Commit())
	require.NoError(t, db.Close())

	catchUp, err := Open(st.dir, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, catchUp.Close()) })
	got, err := catchUp.ListHistory(id, store.HistoryQuery{})
	require.NoError(t, err)
	require.Len(t, got.Events, expected.Count)
	require.Equal(t, first.EventID, got.Events[0].EventID)
	require.Equal(t, second.EventID, *got.SyncedEventID)
	require.Equal(t, expected, *catchUp.histories[id])
	require.True(t, os.SameFile(full, catchUp.sql.fileInfo), "valid prefix must be caught up in place")
	require.NoError(t, catchUp.Close())
	done, err := os.ReadFile(path)
	require.NoError(t, err)

	for range 2 {
		reopened, err := Open(st.dir, false)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, reopened.Close()) })
		require.True(t, os.SameFile(full, reopened.sql.fileInfo), "healthy startup must retain the same projection")
		require.NoError(t, reopened.Close())
		unchanged, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, done, unchanged, "healthy startup must not write history")
	}
}

func TestStartupPropagatesSQLiteBusyWithoutReplacingProjection(t *testing.T) {
	st, db := liveStore(t)
	id := "native"
	liveAppend(t, st, liveFact(t, id, "authority"))
	path := filepath.Join(st.dir, "history.sqlite")
	require.NoError(t, st.Close())
	full, err := os.Stat(path)
	require.NoError(t, err)
	conn, err := db.Conn(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	_, err = conn.ExecContext(t.Context(), "BEGIN EXCLUSIVE")
	require.NoError(t, err)
	defer func() { _, _ = conn.ExecContext(t.Context(), "ROLLBACK") }()
	reopened, err := Open(st.dir, false)
	if reopened != nil {
		t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	}
	require.ErrorContains(t, err, "SQLITE_BUSY")
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.True(t, os.SameFile(full, info))
}
