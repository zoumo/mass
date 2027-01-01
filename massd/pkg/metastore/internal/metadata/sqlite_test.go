package metadata

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
)

func sqliteTestSessionID(nativeID string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(nativeID)).String()
}

func TestSQLiteWriteReservesBeforeVersionRead(t *testing.T) {
	dir := t.TempDir()
	writer, err := OpenSQLite(dir, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, writer.Close()) })
	ctx := t.Context()
	other, err := sql.Open("sqlite", filepath.Join(dir, authorityFile))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, other.Close()) })
	other.SetMaxOpenConns(1)

	tx, err := writer.beginSQLWrite(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	// Readers can still observe the previous version, but another writer
	// must not slip in between the version check and the update.
	var format int
	require.NoError(t, other.QueryRowContext(ctx, "SELECT format FROM authority").Scan(&format))
	_, err = other.ExecContext(ctx, "BEGIN IMMEDIATE")
	require.ErrorContains(t, err, "SQLITE_BUSY")
	require.NoError(t, tx.Rollback())
	_, err = other.ExecContext(ctx, "BEGIN IMMEDIATE")
	require.NoError(t, err)
	_, err = other.ExecContext(ctx, "ROLLBACK")
	require.NoError(t, err)
}

func TestSQLiteCommitUnknownRequiresReopen(t *testing.T) {
	dir := t.TempDir()
	writer, err := OpenSQLite(dir, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, writer.Close()) })
	original, err := writer.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "saved"}})
	require.NoError(t, err)

	// A separate reader can hold a shared SQLite lock until commit. The writer
	// can stage an update while the lock is held, but cannot commit it.
	reader, err := OpenSQLite(dir, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	ctx := t.Context()
	tx, err := reader.sql.conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	var format int
	require.NoError(t, tx.QueryRowContext(ctx, "SELECT format FROM authority").Scan(&format))
	_, err = writer.sql.conn.ExecContext(ctx, "PRAGMA busy_timeout=0")
	require.NoError(t, err)

	changed := original
	changed.Spec.Type = "codex"
	_, err = writer.UpdateRuntime(changed)
	require.ErrorContains(t, err, "outcome_unknown: metadata authority commit:")
	requireMetadataReadsFail(t, writer, "outcome_unknown: reopen Store")
	_, err = writer.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "fresh"}})
	require.ErrorContains(t, err, "outcome_unknown: reopen Store")
	_, err = writer.UpdateRuntime(changed)
	require.ErrorContains(t, err, "outcome_unknown: reopen Store")
	require.ErrorContains(t, writer.DeleteRuntime("saved", original.Metadata.ResourceVersion), "outcome_unknown: reopen Store")
	session := resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "one"},
		Status:   resource.SessionStatus{SessionID: sqliteTestSessionID("native"), NativeID: "native", State: "offline"},
	}
	_, err = writer.CreateSession(session)
	require.ErrorContains(t, err, "outcome_unknown: reopen Store")
	_, err = writer.UpdateSession(session)
	require.ErrorContains(t, err, "outcome_unknown: reopen Store")
	require.ErrorContains(t, writer.DeleteSession(resource.SessionRef{SessionID: sqliteTestSessionID("native")}, "version"), "outcome_unknown: reopen Store")
	require.ErrorContains(t, writer.Reconcile(), "SQLite authority requires reopen")
	require.NoError(t, tx.Rollback())
	require.NoError(t, writer.Close())

	reopened, err := OpenSQLite(dir, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	got, err := reopened.GetRuntime("saved")
	require.NoError(t, err)
	require.Equal(t, original, got)
	saved, err := reopened.UpdateRuntime(changed)
	require.NoError(t, err)
	require.EqualValues(t, 2, saved.Metadata.Generation)
	require.NotEqual(t, original.Metadata.ResourceVersion, saved.Metadata.ResourceVersion)
}

func requireMetadataReadsFail(t *testing.T, s *Store, message string) {
	t.Helper()
	_, err := s.GetRuntime("saved")
	require.ErrorContains(t, err, message)
	_, err = s.ListRuntimes(resource.RuntimeQuery{})
	require.ErrorContains(t, err, message)
	_, err = s.GetSession(resource.SessionRef{Namespace: "one", Name: "a"})
	require.ErrorContains(t, err, message)
	_, err = s.ListSessions(resource.SessionQuery{})
	require.ErrorContains(t, err, message)
}

func TestSQLiteReadsDecodeOnlyRequestedResources(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenSQLite(dir, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })

	for _, name := range []string{"other", "saved"} {
		_, err := s.CreateRuntime(resource.Runtime{
			Metadata: resource.Metadata{Name: name},
			Spec:     resource.RuntimeSpec{Type: name},
			Status:   resource.RuntimeStatus{State: "stopped"},
		})
		require.NoError(t, err)
	}
	for _, name := range []string{"a", "b", "c"} {
		ref := "saved"
		if name == "b" {
			ref = "other"
		}
		_, err := s.CreateSession(resource.Session{
			Metadata: resource.Metadata{Namespace: "one", Name: name},
			Spec:     resource.SessionSpec{RuntimeRef: ref},
			Status:   resource.SessionStatus{SessionID: sqliteTestSessionID("native/" + name), NativeID: "native/" + name, State: "offline"},
		})
		require.NoError(t, err)
	}
	unreferenced, err := s.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "unreferenced"}})
	require.NoError(t, err)
	require.NoError(t, s.DeleteRuntime(unreferenced.Metadata.Name, unreferenced.Metadata.ResourceVersion))
	require.ErrorIs(t, s.DeleteRuntime(unreferenced.Metadata.Name, unreferenced.Metadata.ResourceVersion), store.ErrNotFound)

	// Damage an unrelated Runtime, a filtered-out Session, and the lookahead
	// Session. Targeted reads can skip them. Reopening checks all rows.
	_, err = s.sql.conn.ExecContext(t.Context(), `
		UPDATE runtime SET payload = 'invalid payload' WHERE name = 'other';
		UPDATE session SET payload = 'invalid payload' WHERE name IN ('b', 'c');
	`)
	require.NoError(t, err)

	r, err := s.GetRuntime("saved")
	require.NoError(t, err)
	require.Equal(t, "saved", r.Metadata.Name)
	runtimes, err := s.ListRuntimes(resource.RuntimeQuery{Type: "saved", State: "stopped"})
	require.NoError(t, err)
	require.Equal(t, []resource.Runtime{r}, runtimes)
	_, err = s.GetRuntime("missing")
	require.ErrorIs(t, err, store.ErrNotFound)
	_, err = s.GetRuntime("other")
	require.ErrorContains(t, err, "invalid character")

	saved, err := s.GetSession(resource.SessionRef{SessionID: sqliteTestSessionID("native/a")})
	require.NoError(t, err)
	byName, err := s.GetSession(resource.SessionRef{Namespace: "one", Name: "a"})
	require.NoError(t, err)
	require.Equal(t, saved, byName)
	_, err = s.GetSession(resource.SessionRef{SessionID: sqliteTestSessionID("native/missing")})
	require.ErrorIs(t, err, store.ErrNotFound)
	_, err = s.GetSession(resource.SessionRef{SessionID: sqliteTestSessionID("native/a"), Namespace: "one"})
	require.ErrorIs(t, err, runtime.ErrInvalidArgument)

	query := resource.SessionQuery{Namespace: "one", RuntimeRef: "saved", State: "offline", Limit: 1}
	page, err := s.ListSessions(query)
	require.NoError(t, err)
	require.Equal(t, []resource.Session{saved}, page.Items)
	require.NotEmpty(t, page.Next)
	query.After = page.Next
	_, err = s.ListSessions(query)
	require.ErrorContains(t, err, "invalid character")

	freshInput := resource.Runtime{Metadata: resource.Metadata{Name: "fresh"}}
	fresh, err := s.CreateRuntime(freshInput)
	require.NoError(t, err)
	_, err = s.CreateRuntime(freshInput)
	require.ErrorIs(t, err, store.ErrConflict)
	r.Status.State = "running"
	updated, err := s.UpdateRuntime(r)
	require.NoError(t, err)
	require.NotEqual(t, r.Metadata.ResourceVersion, updated.Metadata.ResourceVersion)
	require.ErrorContains(t, s.DeleteRuntime("fresh", fresh.Metadata.ResourceVersion), "invalid character", "a corrupt row cannot rule out a retained runtime reference")
	retained, err := s.GetRuntime("fresh")
	require.NoError(t, err)
	require.Equal(t, fresh, retained)

	r.Metadata.Name = "other"
	_, err = s.UpdateRuntime(r)
	require.ErrorContains(t, err, "invalid character")
	require.ErrorContains(t, s.DeleteRuntime("other", r.Metadata.ResourceVersion), "invalid character")

	freshSession := resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "fresh"},
		Status:   resource.SessionStatus{SessionID: sqliteTestSessionID("native/fresh"), NativeID: "native/fresh", State: "offline"},
	}
	_, err = s.CreateSession(freshSession)
	require.ErrorContains(t, err, "invalid character", "a corrupt row cannot rule out a native reservation")
	_, err = s.GetSession(resource.SessionRef{SessionID: freshSession.Status.SessionID})
	require.ErrorIs(t, err, store.ErrNotFound)
	saved.Spec.Archived = true
	archived, err := s.UpdateSession(saved)
	require.NoError(t, err)
	require.True(t, archived.Spec.Archived)
	require.NotEqual(t, saved.Metadata.ResourceVersion, archived.Metadata.ResourceVersion)

	saved.Metadata.Name = "b"
	_, err = s.UpdateSession(saved)
	require.ErrorContains(t, err, "invalid character")
	require.ErrorContains(t, s.DeleteSession(resource.SessionRef{SessionID: sqliteTestSessionID("native/b")}, saved.Metadata.ResourceVersion), "invalid character")
	require.NoError(t, s.Close())
	requireMetadataReadsFail(t, s, "store closed")

	_, err = OpenSQLite(dir, true)
	require.ErrorContains(t, err, "invalid character")
}

func TestSQLiteRuntimeWritesRejectInconsistentTarget(t *testing.T) {
	for _, test := range []struct {
		name, damage, diagnostic string
	}{
		{"version", "resource_version = 'damaged'", "runtime resource_version does not match payload"},
		{"type", "type = 'damaged'", "runtime query columns do not match payload"},
		{"state", "state = 'damaged'", "runtime query columns do not match payload"},
		{"key", "payload = json_set(payload, '$.metadata.name', 'other')", "invalid runtime record"},
		{"generation", "payload = json_set(payload, '$.metadata.generation', 0)", "invalid runtime record"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			s, err := OpenSQLite(dir, false)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, s.Close()) })
			saved, err := s.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "saved"}})
			require.NoError(t, err)
			_, err = s.sql.conn.ExecContext(t.Context(), "UPDATE runtime SET "+test.damage+" WHERE name = 'saved'")
			require.NoError(t, err)

			_, err = s.UpdateRuntime(saved)
			require.ErrorContains(t, err, test.diagnostic)
			require.ErrorContains(t, s.DeleteRuntime("saved", saved.Metadata.ResourceVersion), test.diagnostic)
			require.NoError(t, s.Close())
			_, err = OpenSQLite(dir, true)
			require.ErrorContains(t, err, test.diagnostic)
		})
	}
}

func TestSQLiteSessionPageUsesNameIndex(t *testing.T) {
	s, err := OpenSQLite(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })

	for _, test := range []struct {
		name     string
		filter   resource.SessionQuery
		position sessionPosition
		plan     string
	}{
		{name: "first page", plan: "SCAN session USING INDEX session_name"},
		{
			name:     "cross-namespace continuation with filters",
			filter:   resource.SessionQuery{RuntimeRef: "codex", State: "offline"},
			position: sessionPosition{Namespace: "one", Name: "a"},
			plan:     "SEARCH session USING INDEX session_runtime_name (runtime_ref=? AND (namespace,name)>(?,?))",
		},
		{
			name:     "namespace continuation",
			filter:   resource.SessionQuery{Namespace: "one"},
			position: sessionPosition{Namespace: "one", Name: "a"},
			plan:     "SEARCH session USING INDEX session_name (namespace=? AND name>?)",
		},
		{
			name:   "first unarchived page",
			filter: resource.SessionQuery{Archive: resource.SessionArchiveExclude},
			plan:   "SEARCH session USING INDEX session_archive_name (archived=?)",
		},
		{
			name:     "cross-namespace archived continuation",
			filter:   resource.SessionQuery{Archive: resource.SessionArchiveOnly, RuntimeRef: "codex", State: "offline"},
			position: sessionPosition{Namespace: "one", Name: "a"},
			plan:     "SEARCH session USING INDEX session_archive_name (archived=? AND (namespace,name)>(?,?))",
		},
		{
			name:     "namespace unarchived continuation",
			filter:   resource.SessionQuery{Archive: resource.SessionArchiveExclude, Namespace: "one"},
			position: sessionPosition{Namespace: "one", Name: "a"},
			plan:     "SEARCH session USING INDEX session_archive_name (archived=? AND namespace=? AND name>?)",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan := explainSessionPage(t, s, test.filter, test.position, 10)
			require.Contains(t, plan, test.plan)
			require.NotContains(t, plan, "TEMP B-TREE")
		})
	}
}

func explainSessionPage(t *testing.T, s *Store, filter resource.SessionQuery, after sessionPosition, limit int) string {
	t.Helper()
	query, args := sessionPageSQL(filter, after, limit)
	rows, err := s.sql.conn.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var details []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		details = append(details, detail)
	}
	require.NoError(t, rows.Err())
	return strings.Join(details, "\n")
}

func TestSQLiteRejectsNonBooleanArchiveColumn(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenSQLite(dir, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	_, err = s.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "one"},
		Status:   resource.SessionStatus{SessionID: sqliteTestSessionID("native"), NativeID: "native", State: "offline"},
	})
	require.NoError(t, err)
	_, err = s.sql.conn.ExecContext(t.Context(), "UPDATE session SET archived = 2")
	require.ErrorContains(t, err, "session_archived_bool")
}

func TestSQLiteSessionWritesRejectInconsistentTarget(t *testing.T) {
	for _, test := range []struct {
		name, damage, diagnostic string
	}{
		{"version", "resource_version = 'damaged'", "session resource_version does not match payload"},
		{"archive", "archived = 1", "session query columns do not match payload"},
		{"runtime", "runtime_ref = 'damaged'", "session query columns do not match payload"},
		{"native ID", "session_id = 'damaged'", "session query columns do not match payload"},
		{"state", "state = 'damaged'", "session query columns do not match payload"},
		{"key", "key = 'one/other'", "invalid session record"},
		{"metadata", "payload = json_set(payload, '$.metadata.generation', 0)", "invalid session record"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			s, err := OpenSQLite(dir, false)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, s.Close()) })
			saved, err := s.CreateSession(resource.Session{
				Metadata: resource.Metadata{Namespace: "one", Name: "saved"},
				Spec:     resource.SessionSpec{RuntimeRef: "codex"},
				Status:   resource.SessionStatus{SessionID: sqliteTestSessionID("native"), NativeID: "native", State: "offline"},
			})
			require.NoError(t, err)
			_, err = s.sql.conn.ExecContext(t.Context(), "UPDATE session SET "+test.damage+" WHERE name = 'saved'")
			require.NoError(t, err)

			_, err = s.UpdateSession(saved)
			require.ErrorContains(t, err, test.diagnostic)
			require.ErrorContains(t, s.DeleteSession(resource.SessionRef{Namespace: "one", Name: "saved"}, saved.Metadata.ResourceVersion), test.diagnostic)
			require.ErrorContains(t, s.DeleteSession(resource.SessionRef{SessionID: sqliteTestSessionID("native")}, saved.Metadata.ResourceVersion), test.diagnostic)
			require.NoError(t, s.Close())
			_, err = OpenSQLite(dir, true)
			require.ErrorContains(t, err, test.diagnostic)
		})
	}
}

func TestSQLiteCreateRejectsUnverifiableNativeReservation(t *testing.T) {
	s, err := OpenSQLite(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	original, err := s.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "original"},
		Status:   resource.SessionStatus{SessionID: sqliteTestSessionID("original"), NativeID: "native", State: "offline"},
	})
	require.NoError(t, err)
	_, err = s.sql.conn.ExecContext(t.Context(), "UPDATE session SET payload = json_remove(payload, '$.status.nativeId') WHERE key = 'one/original'")
	require.NoError(t, err)

	candidate := resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "candidate"},
		Status:   resource.SessionStatus{SessionID: sqliteTestSessionID("candidate"), NativeID: original.Status.NativeID, State: "offline"},
	}
	_, err = s.CreateSession(candidate)
	require.ErrorContains(t, err, "session query columns do not match payload")
	_, err = s.GetSession(resource.SessionRef{SessionID: candidate.Status.SessionID})
	require.ErrorIs(t, err, store.ErrNotFound)
}

func TestSQLiteRejectsOldAuthorityWithoutChangingIt(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "metadata-authority.sqlite")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(), `
		CREATE TABLE authority (format INTEGER NOT NULL, cursor_key TEXT NOT NULL);
		INSERT INTO authority VALUES (1, 'old-cursor-key');
		CREATE TABLE runtime (name TEXT PRIMARY KEY, type TEXT NOT NULL, state TEXT NOT NULL, payload BLOB NOT NULL);
		CREATE TABLE session (key TEXT PRIMARY KEY, session_id TEXT UNIQUE NOT NULL, namespace TEXT NOT NULL,
			name TEXT NOT NULL, runtime_ref TEXT NOT NULL, state TEXT NOT NULL, sort_key TEXT NOT NULL, payload BLOB NOT NULL);
		CREATE UNIQUE INDEX session_name ON session(namespace, name);
	`)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	original, err := os.ReadFile(path)
	require.NoError(t, err)

	marker := filepath.Join(dir, ".metadata-sqlite.json")
	for _, metadata := range []struct{ marker, message string }{
		{`{"format":1}`, "unsupported SQLite authority identity format 1"},
		{`{"format":2}`, "unsupported SQLite authority identity format 2"},
	} {
		require.NoError(t, os.WriteFile(marker, []byte(metadata.marker), 0o600))
		for _, readOnly := range []bool{true, false} {
			_, err := OpenSQLite(dir, readOnly)
			require.ErrorContains(t, err, metadata.message)
			require.ErrorContains(t, err, "use a new data directory")
			dbBytes, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, original, dbBytes)
			markerBytes, err := os.ReadFile(marker)
			require.NoError(t, err)
			require.Equal(t, metadata.marker, string(markerBytes))
		}
	}
}

func TestSessionDirectoryRejectsOldCursor(t *testing.T) {
	for name, open := range map[string]func(string, bool) (*Store, error){"sqlite": OpenSQLite, "file": OpenFile} {
		t.Run(name, func(t *testing.T) {
			s, err := open(t.TempDir(), false)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, s.Close()) })
			legacy := []byte(`{"kind":"sessions","query":{},"position":"one\u0000a\u0000uid"}`)
			mac := hmac.New(sha256.New, []byte(s.cursorKey))
			mac.Write(legacy)
			after := base64.RawURLEncoding.EncodeToString(append(mac.Sum(nil), legacy...))
			_, err = s.ListSessions(resource.SessionQuery{After: after})
			require.ErrorIs(t, err, runtime.ErrInvalidArgument)
			require.ErrorContains(t, err, "cursor does not match resource query")
		})
	}
}
