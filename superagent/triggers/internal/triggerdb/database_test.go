package triggerdb

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

const queueSchema = `CREATE TABLE pending (payload TEXT NOT NULL)`

func TestDatabaseVersionGateAndUncheckpointedQueue(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version int
	}{
		{"rejects previous schema without touching state", 1},
		{"reopens current schema and recovers pending row", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldPath := filepath.Join(t.TempDir(), "active.sqlite")
			identity := Identity{ApplicationID: 0x44575354, Version: tc.version, Source: "dws", AccountID: "a"}
			writer, closeWriter, err := Open(t.Context(), oldPath, identity, queueSchema)
			require.NoError(t, err)
			t.Cleanup(closeWriter)
			_, err = writer.ExecContext(t.Context(), `INSERT INTO pending VALUES ('queued message')`)
			require.NoError(t, err)

			// Model an unclean exit by copying the main database and its WAL
			// before the writer can checkpoint on close.
			path, initial := copyDatabaseAndWAL(t, oldPath)
			identity.Version = 2
			if tc.version != identity.Version {
				const guidance = "unsupported Trigger database schema version 1 (expected 2). Preserve the database and its WAL, and confirm a compatible Trigger version or upgrade path before restarting"
				require.EqualError(t, CheckDestination(t.Context(), path, identity), guidance)
				_, _, err := Open(t.Context(), path, identity, queueSchema)
				require.EqualError(t, err, guidance)
				assertUnchangedDatabase(t, path, initial)
				return
			}
			require.NoError(t, CheckDestination(t.Context(), path, identity))
			assertUnchangedDatabase(t, path, initial)
			db, closeDB, err := Open(t.Context(), path, identity, queueSchema)
			require.NoError(t, err)
			t.Cleanup(closeDB)
			var payload string
			require.NoError(t, db.QueryRowContext(t.Context(), `SELECT payload FROM pending`).Scan(&payload))
			require.Equal(t, "queued message", payload)
		})
	}
}

func TestUpgradePreviousSchemaPreservesUncheckpointedQueue(t *testing.T) {
	identity := Identity{ApplicationID: 0x47485452, Version: 4, Source: "github", AccountID: "a"}
	path := filepath.Join(t.TempDir(), "active.sqlite")
	writer, closeWriter, err := Open(t.Context(), path, identity, queueSchema)
	require.NoError(t, err)
	t.Cleanup(closeWriter)
	_, err = writer.ExecContext(t.Context(), `INSERT INTO pending VALUES ('queued')`)
	require.NoError(t, err)
	dest, initial := copyDatabaseAndWAL(t, path)

	identity.Version++
	identity.Upgrades = map[int]string{4: "ALTER TABLE pending ADD COLUMN reason TEXT DEFAULT '';"}
	require.NoError(t, CheckDestination(t.Context(), dest, identity))
	assertUnchangedDatabase(t, dest, initial)
	db, closeDB, err := Open(t.Context(), dest, identity, "")
	require.NoError(t, err)
	t.Cleanup(closeDB)
	var payload, reason string
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT payload, reason FROM pending").Scan(&payload, &reason))
	require.Equal(t, "queued", payload)
	require.Empty(t, reason)
	// The new version is visible to the immutable probe even with the writer open.
	identity.Upgrades = nil
	require.NoError(t, CheckDestination(t.Context(), dest, identity))
}

func TestRejectsDatabaseWithIdentityOnlyInWAL(t *testing.T) {
	oldPath := filepath.Join(t.TempDir(), "active.sqlite")
	db, err := sql.Open("sqlite", oldPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(), `PRAGMA journal_mode = WAL; PRAGMA application_id = 1146573652;
		PRAGMA user_version = 1; CREATE TABLE pending (payload TEXT NOT NULL); INSERT INTO pending VALUES ('old message');`)
	require.NoError(t, err)
	path, initial := copyDatabaseAndWAL(t, oldPath)
	identity := Identity{ApplicationID: 0x44575354, Version: 2, Source: "dws", AccountID: "a"}
	const guidance = "cannot identify Trigger database with an uncheckpointed schema. Preserve the database and its WAL, and confirm the original Trigger version and database state before restarting"
	require.EqualError(t, CheckDestination(t.Context(), path, identity), guidance)
	_, _, err = Open(t.Context(), path, identity, queueSchema)
	require.EqualError(t, err, guidance)
	assertUnchangedDatabase(t, path, initial)
}

func copyDatabaseAndWAL(t *testing.T, from string) (string, map[string][]byte) {
	t.Helper()
	dest := filepath.Join(t.TempDir(), "after-crash.sqlite")
	initial := make(map[string][]byte, 2)
	for _, suffix := range []string{"", "-wal"} {
		raw, err := os.ReadFile(from + suffix)
		require.NoError(t, err)
		require.NotEmpty(t, raw)
		require.NoError(t, os.WriteFile(dest+suffix, raw, 0o600))
		initial[suffix] = raw
	}
	return dest, initial
}

func assertUnchangedDatabase(t *testing.T, path string, initial map[string][]byte) {
	t.Helper()
	for suffix, expected := range initial {
		raw, err := os.ReadFile(path + suffix)
		require.NoError(t, err)
		require.Equal(t, expected, raw)
	}
	require.NoFileExists(t, path+"-shm")
}
