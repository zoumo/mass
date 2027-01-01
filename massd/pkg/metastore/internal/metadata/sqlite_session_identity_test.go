package metadata

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "embed"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/internal/cursorkeys"
	"github.com/zoumo/mass/massd/pkg/internal/fileio"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/store"
)

//go:embed migrations/004_authority.sql
var v5AuthorityDDL string

func nativeIDMigrationFixture(t *testing.T, nativeIDs ...string) (string, []resource.Session) {
	t.Helper()
	dir := t.TempDir()
	_, err := cursorkeys.Load(dir, false)
	require.NoError(t, err)
	path := filepath.Join(dir, authorityFile)
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	_, err = db.ExecContext(t.Context(), v5AuthorityDDL+"INSERT INTO authority VALUES(5)")
	require.NoError(t, err)
	require.NoError(t, fileio.AtomicFile(filepath.Join(dir, authorityMarker), authorityIdentity{Format: 5}))
	var sessions []resource.Session
	for index, nativeID := range nativeIDs {
		name := []string{"first", "second", "third"}[index]
		uid := sqliteTestSessionID(name)
		session := resource.Session{
			Metadata: resource.Metadata{Namespace: "one", Name: name, UID: uid, ResourceVersion: "original-version", Generation: 2, CreatedAt: time.Now().UTC()},
			Spec:     resource.SessionSpec{RuntimeRef: name, Archived: true},
			Status:   resource.SessionStatus{SessionID: uid, NativeID: nativeID, State: "offline"},
		}
		_, payload, err := encodeSQLRecord(storedSession(session))
		require.NoError(t, err)
		_, err = db.ExecContext(t.Context(), `INSERT INTO session
			(key, session_id, namespace, name, runtime_ref, state, archived, payload, resource_version)
			VALUES (?, ?, 'one', ?, ?, 'offline', 1, ?, 'original-version')`, "one/"+name, uid, name, name, payload)
		require.NoError(t, err)
		sessions = append(sessions, session)
	}
	return dir, sessions
}

func TestSQLiteNativeSessionIDMigration(t *testing.T) {
	const nativeID = "  native/会話#  "
	dir, originals := nativeIDMigrationFixture(t, nativeID, "", "")
	_, err := OpenSQLite(dir, true)
	require.ErrorContains(t, err, "requires offline migrate-metastore")
	requireAuthorityMarker(t, dir, 5)

	db := &database{}
	require.NoError(t, db.connect(t.Context(), filepath.Join(dir, authorityFile), false))
	require.NoError(t, upgradeNativeSessionIDs(t.Context(), db.conn))
	require.NoError(t, db.close())
	requireAuthorityMarker(t, dir, 5)
	require.NoError(t, MigrateSQLite(t.Context(), dir))
	require.NoError(t, MigrateSQLite(t.Context(), dir))
	requireAuthorityMarker(t, dir, 6)

	metadata, err := OpenSQLite(dir, false)
	require.NoError(t, err)
	defer func() { require.NoError(t, metadata.Close()) }()
	for _, original := range originals {
		got, err := metadata.GetSession(resource.SessionRef{Namespace: "one", Name: original.Metadata.Name})
		require.NoError(t, err)
		require.Equal(t, original, got)
		_, err = metadata.GetSession(resource.SessionRef{NativeID: original.Metadata.UID})
		require.ErrorIs(t, err, store.ErrNotFound)
		var native sql.NullString
		require.NoError(t, metadata.sql.conn.QueryRowContext(t.Context(), "SELECT session_id FROM session WHERE uid = ?", original.Metadata.UID).Scan(&native))
		require.Equal(t, sql.NullString{String: original.Status.NativeID, Valid: original.Status.NativeID != ""}, native)
	}
	got, err := metadata.GetSession(resource.SessionRef{NativeID: nativeID})
	require.NoError(t, err)
	require.Equal(t, originals[0], got)
	_, err = metadata.GetSession(resource.SessionRef{NativeID: "native/会話#"})
	require.ErrorIs(t, err, store.ErrNotFound)
	var step, parent, unused int
	var plan string
	require.NoError(t, metadata.sql.conn.QueryRowContext(t.Context(), "EXPLAIN QUERY PLAN "+sessionByNativeSQL, nativeID).
		Scan(&step, &parent, &unused, &plan))
	require.Contains(t, plan, "SEARCH session USING INDEX session_native_id (session_id=?)")
	t.Log(plan)
	_, err = metadata.sql.conn.ExecContext(t.Context(), "UPDATE session SET session_id = ? WHERE uid = ?", nativeID, originals[1].Metadata.UID)
	require.ErrorIs(t, mapSQLUniqueConflict(err), store.ErrConflict)
}

func TestSQLiteNativeSessionIDMigrationRejectsDuplicatesAtomically(t *testing.T) {
	dir, _ := nativeIDMigrationFixture(t, "duplicate", "duplicate")
	path := filepath.Join(dir, authorityFile)
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	err = MigrateSQLite(t.Context(), dir)
	require.ErrorIs(t, err, store.ErrConflict)
	require.ErrorContains(t, err, "duplicate native session identity")
	requireAuthorityMarker(t, dir, 5)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, before, after)
}
