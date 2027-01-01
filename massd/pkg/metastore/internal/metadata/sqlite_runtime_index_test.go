package metadata

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/resource"
)

func TestSQLiteRuntimeIndexInstallRetriesAfterCommitFailure(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenSQLite(dir, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	r, err := s.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "saved"}})
	require.NoError(t, err)
	session, err := s.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "saved"},
		Spec:     resource.SessionSpec{RuntimeRef: "saved", Archived: true},
		Status:   resource.SessionStatus{SessionID: sqliteTestSessionID("native"), NativeID: "native", State: "offline"},
	})
	require.NoError(t, err)
	_, err = s.sql.conn.ExecContext(t.Context(), "DROP INDEX session_runtime_name")
	require.NoError(t, err, "a fresh authority must already have the index")
	require.NoError(t, s.Close())

	path := filepath.Join(dir, authorityFile)
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	reader, err := OpenSQLite(dir, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	query := resource.SessionQuery{RuntimeRef: "saved", Archive: resource.SessionArchiveAll, Limit: 1}
	page, err := reader.ListSessions(query)
	require.NoError(t, err)
	require.Equal(t, []resource.Session{session}, page.Items)
	afterRead, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, before, afterRead, "read-only open must not install the index")

	// Keep a shared SQLite lock past the writer's busy timeout to block commit.
	tx, err := reader.sql.conn.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	var format int
	require.NoError(t, tx.QueryRowContext(t.Context(), "SELECT format FROM authority").Scan(&format))
	require.Equal(t, authorityFormat, format)
	failed, err := OpenSQLite(dir, false)
	if failed != nil {
		require.NoError(t, failed.Close())
	}
	require.ErrorContains(t, err, "commit SQLite Session Runtime index")
	require.ErrorContains(t, err, "SQLITE_BUSY")
	t.Log(err)
	require.NoError(t, tx.Rollback())
	require.NoError(t, reader.Close())
	afterFailure, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, before, afterFailure, "failed installation must leave the authority intact")

	for range 2 {
		reopened, err := OpenSQLite(dir, false)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, reopened.Close()) })
		require.Contains(t, explainSessionPage(t, reopened, query, sessionPosition{}, 1), "SEARCH session USING INDEX session_runtime_name (runtime_ref=?)")
		got, err := reopened.GetRuntime("saved")
		require.NoError(t, err)
		require.Equal(t, r, got)
		gotPage, err := reopened.ListSessions(query)
		require.NoError(t, err)
		require.Equal(t, page, gotPage)
		requireAuthorityMarker(t, dir, authorityFormat)
		require.NoError(t, reopened.Close())
	}
}

func TestSQLiteRuntimeIndexSearchesLargeSessionDirectory(t *testing.T) {
	s, err := OpenSQLite(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	_, err = s.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "session-1"},
		Spec:     resource.SessionSpec{RuntimeRef: "unrelated"},
		Status:   resource.SessionStatus{SessionID: sqliteTestSessionID("native-1"), NativeID: "native-1", State: "offline"},
	})
	require.NoError(t, err)
	result, err := s.sql.conn.ExecContext(t.Context(), `
		WITH RECURSIVE ids(n) AS (VALUES (2) UNION ALL SELECT n+1 FROM ids WHERE n < 100000)
		INSERT INTO session (key, uid, namespace, name, runtime_ref, state, archived, payload, resource_version, session_id)
		SELECT 'demo/session-'||n, printf('00000000-0000-4000-8000-%012d', n), namespace, 'session-'||n, runtime_ref, state, archived,
			CAST(json_set(CAST(payload AS TEXT), '$.metadata.name', 'session-'||n,
				'$.metadata.uid', printf('00000000-0000-4000-8000-%012d', n),
				'$.status.sessionId', printf('00000000-0000-4000-8000-%012d', n), '$.status.nativeId', 'native-'||n) AS BLOB), resource_version, 'native-'||n
		FROM ids CROSS JOIN session WHERE key = 'demo/session-1'`)
	require.NoError(t, err)
	inserted, err := result.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 99999, inserted)

	query := resource.SessionQuery{RuntimeRef: "unreferenced", Archive: resource.SessionArchiveAll, Limit: 1}
	plan := explainSessionPage(t, s, query, sessionPosition{}, 1)
	t.Logf("100000 unrelated Sessions: %s", plan)
	require.Contains(t, plan, "SEARCH session USING INDEX session_runtime_name (runtime_ref=?)")
	require.NotContains(t, plan, "TEMP B-TREE")
	page, err := s.ListSessions(query)
	require.NoError(t, err)
	require.Empty(t, page.Items)
	require.Empty(t, page.Next)
}
