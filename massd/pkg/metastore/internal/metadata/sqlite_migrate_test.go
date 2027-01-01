package metadata

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "embed"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/internal/fileio"
	"github.com/zoumo/mass/massd/pkg/resource"
)

//go:embed migrations/002_authority.sql
var oldAuthorityDDL string

func newV2Authority(t *testing.T, sessionID, nativeID string) string {
	t.Helper()
	dir := t.TempDir()
	created := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	r := resource.Runtime{Metadata: resource.Metadata{
		Name: "saved", UID: "runtime-uid", ResourceVersion: "runtime-version", Generation: 3, CreatedAt: created,
	}}
	session := resource.Session{
		Metadata: resource.Metadata{
			Namespace: "demo", Name: "saved", UID: sessionID, ResourceVersion: "session-version", Generation: 2, CreatedAt: created,
		},
		Spec:   resource.SessionSpec{RuntimeRef: "saved", Archived: true},
		Status: resource.SessionStatus{SessionID: sessionID, NativeID: nativeID, State: "offline"},
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, authorityFile))
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	_, err = db.ExecContext(t.Context(), oldAuthorityDDL)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), "INSERT INTO authority VALUES(2, 'known-cursor-key')")
	require.NoError(t, err)
	payload, err := json.Marshal(r)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), "INSERT INTO runtime VALUES('saved', '', '', ?)", payload)
	require.NoError(t, err)
	payload, err = json.Marshal(session)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), "INSERT INTO session VALUES('demo/saved', ?, 'demo', 'saved', 'saved', 'offline', 1, ?)", sessionID, payload)
	require.NoError(t, err)
	require.NoError(t, fileio.AtomicFile(filepath.Join(dir, authorityMarker), authorityIdentity{Format: 2}))
	return dir
}

func TestSQLiteMigrationRollsBackOnInvalidRowsOrStatementFailure(t *testing.T) {
	for _, test := range []struct{ name, setup, diagnostic string }{
		{"validation fails", "UPDATE session SET archived = 0", "session query columns do not match payload"},
		{
			"write fails after adding and backfilling columns",
			"CREATE TRIGGER block_migration BEFORE UPDATE ON authority BEGIN SELECT RAISE(ABORT, 'injected migration failure'); END",
			"injected migration failure",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := newV2Authority(t, originalSessionID, "native")
			path := filepath.Join(dir, authorityFile)
			db, err := sql.Open("sqlite", path)
			require.NoError(t, err)
			_, err = db.ExecContext(t.Context(), test.setup)
			require.NoError(t, err)
			require.NoError(t, db.Close())
			before, err := os.ReadFile(path)
			require.NoError(t, err)

			require.ErrorContains(t, MigrateSQLite(t.Context(), dir), test.diagnostic)
			requireAuthorityMarker(t, dir, 2)
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, before, after, "the v2 authority must survive a rolled-back attempt")
		})
	}
}

func TestSQLiteLegacySessionIdentityPreventsMigrationWithoutWrites(t *testing.T) {
	dir := newV2Authority(t, "native", "")
	path := filepath.Join(dir, authorityFile)
	before, err := os.ReadFile(path)
	require.NoError(t, err)

	require.ErrorContains(t, MigrateSQLite(t.Context(), dir), "invalid session record")
	requireAuthorityMarker(t, dir, 2)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestSQLiteMigrationResumesAfterDatabaseCommit(t *testing.T) {
	dir := newV2Authority(t, originalSessionID, "native")
	db := &database{}
	require.NoError(t, db.connect(t.Context(), filepath.Join(dir, authorityFile), false))
	require.NoError(t, migrateSQL(t.Context(), db.conn, 2))
	require.NoError(t, db.close())
	requireAuthorityMarker(t, dir, 2)

	for _, readOnly := range []bool{false, true} {
		_, err := OpenSQLite(dir, readOnly)
		require.ErrorContains(t, err, "unsupported SQLite authority identity format 2")
	}
	require.NoError(t, MigrateSQLite(t.Context(), dir))
	requireAuthorityMarker(t, dir, 3)
	require.NoError(t, MigrateSQLite(t.Context(), dir))
	_, err := OpenSQLite(dir, false)
	require.ErrorContains(t, err, "unsupported SQLite authority identity format 3")
	require.NoFileExists(t, filepath.Join(dir, ".cursor-keys.json"))

	db = &database{}
	require.NoError(t, db.connect(t.Context(), filepath.Join(dir, authorityFile), true))
	defer db.close()
	tx, err := db.conn.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	defer tx.Rollback()
	format, key, err := readLegacySQLAuthority(t.Context(), tx)
	require.NoError(t, err)
	require.Equal(t, 3, format)
	require.Equal(t, "known-cursor-key", key)
	data, err := readSQLSnapshot(t.Context(), tx, legacyAuthorityFormat)
	require.NoError(t, err)
	require.Equal(t, "runtime-version", data.Runtimes["saved"].Metadata.ResourceVersion)
	session := data.Sessions["demo/saved"]
	require.Equal(t, "session-version", session.Metadata.ResourceVersion)
	require.True(t, session.Spec.Archived)
}

func TestSQLiteMigrationRejectsInvalidFormatCombinations(t *testing.T) {
	for _, test := range []struct {
		marker, db int
		message    string
	}{
		{1, 2, "unsupported SQLite authority identity format 1"},
		{2, 1, "unsupported SQLite authority format combination: marker is 2, database is 1"},
		{3, 2, "unsupported SQLite authority format combination: marker is 3, database is 2"},
		{3, 4, "unsupported SQLite authority format combination: marker is 3, database is 4"},
	} {
		t.Run(test.message, func(t *testing.T) {
			dir := newV2Authority(t, originalSessionID, "native")
			marker := filepath.Join(dir, authorityMarker)
			require.NoError(t, fileio.AtomicFile(marker, authorityIdentity{Format: test.marker}))
			path := filepath.Join(dir, authorityFile)
			db, err := sql.Open("sqlite", path)
			require.NoError(t, err)
			_, err = db.ExecContext(t.Context(), "UPDATE authority SET format = ?", test.db)
			require.NoError(t, err)
			require.NoError(t, db.Close())
			before, err := os.ReadFile(path)
			require.NoError(t, err)

			require.ErrorContains(t, MigrateSQLite(t.Context(), dir), test.message)
			requireAuthorityMarker(t, dir, test.marker)
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

func TestSQLiteChecksBothVersionColumnsBeforeOpeningOrCompletingMigration(t *testing.T) {
	for _, table := range []string{"runtime", "session"} {
		t.Run(table, func(t *testing.T) {
			dir := newV2Authority(t, originalSessionID, "native")
			require.NoError(t, MigrateSQLite(t.Context(), dir))
			db, err := sql.Open("sqlite", filepath.Join(dir, authorityFile))
			require.NoError(t, err)
			_, err = db.ExecContext(t.Context(), "UPDATE "+table+" SET resource_version = NULL")
			require.ErrorContains(t, err, "NOT NULL constraint failed")
			_, err = db.ExecContext(t.Context(), "UPDATE "+table+" SET resource_version = 'different-version'")
			require.NoError(t, err)
			require.NoError(t, db.Close())

			message := table + " resource_version does not match payload"
			require.NoError(t, fileio.AtomicFile(filepath.Join(dir, authorityMarker), authorityIdentity{Format: 2}))
			require.ErrorContains(t, MigrateSQLite(t.Context(), dir), message)
			requireAuthorityMarker(t, dir, 2)
		})
	}
}

func requireAuthorityMarker(t *testing.T, dir string, want int) {
	t.Helper()
	var marker authorityIdentity
	require.NoError(t, fileio.ReadJSON(filepath.Join(dir, authorityMarker), &marker))
	require.Equal(t, want, marker.Format)
}
