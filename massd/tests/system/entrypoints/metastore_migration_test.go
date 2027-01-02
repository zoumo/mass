package entrypoints_test

import (
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/metastore/backend"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
)

func TestMigrateMetaStoreEntrypoint(t *testing.T) {
	s := &entrypointSuite{}
	s.SetT(t)
	s.prepareDaemon("listen: 127.0.0.1:0\nprototypeAutoApprovePermissions: true\n", 45*time.Second)
	s.startDaemon("")

	ref, _, work := s.open("codex", "basic")
	s.runWork(ref, "hello", false)
	s.call("session.close", workflowParams{Session: ref}, nil)
	s.call("session.archive", workflowParams{Session: ref}, nil)
	resumeScenario, _ := fixture.NativeScenario(t, "codex", "lifecycle-resume")
	resumeScenario = fixture.ReplaceWorkspace(t, resumeScenario, work)
	resumeScenario = fixture.ExpectCodexUserAttempts(t, resumeScenario, fixture.CodexMissingInitialPage, nil)
	spec := resource.RuntimeSpec{Type: "codex", Config: runtime.Config{"launch": map[string]any{"executable": mock, "scenario": resumeScenario}}}
	s.call("runtime.update", workflowParams{Name: "agent", Spec: &spec}, nil)
	var savedRuntime resource.Runtime
	s.call("runtime.stop", workflowParams{Name: "agent"}, &savedRuntime)
	var savedSession rpcwire.SessionV7
	s.call("session.get", workflowParams{Session: ref}, &savedSession)
	require.True(t, savedSession.Spec.Archived)
	history := s.history(ref)
	require.NotEmpty(t, history.Events)

	runMassd := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(fixture.Context(t), app, args...)
		setIsolatedDaemonEnv(t, cmd)
		return cmd.CombinedOutput()
	}
	migrate := func() ([]byte, error) {
		return runMassd("migrate-metastore", "--data", s.data)
	}
	out, err := migrate()
	require.Error(t, err)
	require.Contains(t, string(out), "writer already owns directory")
	s.stopForHistory()

	// Seed a second directory row for pagination. The first row and its history
	// and recovery material were written through the daemon with a native peer.
	st, err := backend.Open(s.data, metastore.Config{}, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	last, err := st.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "z-last"},
		Spec:     resource.SessionSpec{RuntimeRef: "codex"},
		Status:   resource.SessionStatus{SessionID: uuid.NewString(), NativeID: "other", State: "offline"},
	})
	require.NoError(t, err)
	query := resource.SessionQuery{Namespace: "demo", Archive: resource.SessionArchiveAll, Limit: 1}
	first, err := st.ListSessions(query)
	require.NoError(t, err)
	storedSession, err := st.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, savedSession.Metadata, rpcwire.NewSessionV7(storedSession).Metadata)
	require.Equal(t, savedSession.Spec, rpcwire.NewSessionV7(storedSession).Spec)
	require.Equal(t, []resource.Session{storedSession}, first.Items)
	require.NotEmpty(t, first.Next)
	require.NoError(t, st.Close())

	// Restore the v2 on-disk layout for the seeded directory, retaining the
	// original resource bytes, v2-compatible cursor, and native materials.
	authority := filepath.Join(s.data, "metadata-authority.sqlite")
	currentAuthority, err := os.ReadFile(authority)
	require.NoError(t, err)
	marker := filepath.Join(s.data, ".metadata-sqlite.json")
	currentMarker, err := os.ReadFile(marker)
	require.NoError(t, err)
	db, err := sql.Open("sqlite", authority)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(), `
		DROP INDEX session_native_id;
		ALTER TABLE session DROP COLUMN session_id;
		ALTER TABLE session RENAME COLUMN uid TO session_id;
		ALTER TABLE authority ADD COLUMN cursor_key TEXT NOT NULL DEFAULT 'legacy-cursor-key';
		ALTER TABLE runtime DROP COLUMN resource_version;
		ALTER TABLE session DROP COLUMN resource_version;
		UPDATE authority SET format = 2;`)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(marker, []byte(`{"format":2}`), 0o600))
	before := readMigrationContents(t, db)

	out, err = runMassd("--config", s.config, "--data", s.data)
	require.Error(t, err)
	require.Contains(t, string(out), "unsupported SQLite authority identity format 2")

	// The current daemon and the upgrade must reject a marker ahead of its database.
	require.NoError(t, os.WriteFile(marker, []byte(`{"format":3}`), 0o600))
	out, err = runMassd("--config", s.config, "--data", s.data)
	require.Error(t, err)
	require.Contains(t, string(out), "unsupported SQLite authority identity format 3")
	out, err = migrate()
	require.Error(t, err)
	require.Contains(t, string(out), "unsupported SQLite authority format combination")
	require.NoError(t, os.WriteFile(marker, []byte(`{"format":2}`), 0o600))

	// A malformed row is rejected before the authority or marker advances.
	_, err = db.ExecContext(t.Context(), "UPDATE session SET archived = 0 WHERE archived = 1")
	require.NoError(t, err)
	out, err = migrate()
	require.Error(t, err)
	require.Contains(t, string(out), "session query columns do not match payload")
	_, err = db.ExecContext(t.Context(), "UPDATE session SET archived = 1 WHERE session_id = ?", storedSession.Status.SessionID)
	require.NoError(t, err)

	out, err = migrate()
	require.NoError(t, err, string(out))
	require.Contains(t, string(out), "SQLite MetaStore migration complete")
	b, err := os.ReadFile(marker)
	require.NoError(t, err)
	require.JSONEq(t, `{"format":3}`, string(b))
	var format int
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT format FROM authority").Scan(&format))
	require.Equal(t, 3, format)
	require.Equal(t, before, readMigrationContents(t, db))

	// Recreate the state after a committed database and an interrupted marker update.
	require.NoError(t, os.WriteFile(marker, []byte(`{"format":2}`), 0o600))
	out, err = migrate()
	require.NoError(t, err, string(out))
	b, err = os.ReadFile(marker)
	require.NoError(t, err)
	require.JSONEq(t, `{"format":3}`, string(b))
	out, err = migrate()
	require.NoError(t, err, string(out))
	require.Equal(t, before, readMigrationContents(t, db))

	out, err = runMassd("--config", s.config, "--data", s.data)
	require.Error(t, err)
	require.Contains(t, string(out), "unsupported SQLite authority identity format 3")
	require.NoError(t, db.Close())
	require.NoError(t, os.WriteFile(authority, currentAuthority, 0o600))
	require.NoError(t, os.WriteFile(marker, currentMarker, 0o600))

	legacy, err := sql.Open("sqlite", authority)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, legacy.Close()) })
	_, err = legacy.ExecContext(t.Context(), `
		DROP INDEX session_native_id;
		ALTER TABLE session DROP COLUMN session_id;
		ALTER TABLE session RENAME COLUMN uid TO session_id;
		UPDATE authority SET format = 5;`)
	require.NoError(t, err)
	require.NoError(t, legacy.Close())
	require.NoError(t, os.WriteFile(marker, []byte(`{"format":5}`), 0o600))
	out, err = runMassd("--config", s.config, "--data", s.data)
	require.Error(t, err)
	require.Contains(t, string(out), "format 5 requires offline migrate-metastore")
	out, err = migrate()
	require.NoError(t, err, string(out))
	b, err = os.ReadFile(marker)
	require.NoError(t, err)
	require.JSONEq(t, `{"format":6}`, string(b))
	upgraded, err := backend.Open(s.data, metastore.Config{}, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, upgraded.Close()) })
	byNative, err := upgraded.GetSession(resource.SessionRef{NativeID: savedSession.Status.Agent.SessionID})
	require.NoError(t, err)
	require.Equal(t, storedSession, byNative)
	require.NoError(t, upgraded.Close())

	s.startDaemon("")
	var runtimeAfter resource.Runtime
	s.call("runtime.get", workflowParams{Name: "agent"}, &runtimeAfter)
	require.Equal(t, savedRuntime, runtimeAfter)
	var sessionAfter rpcwire.SessionV7
	s.call("session.get", workflowParams{Session: ref}, &sessionAfter)
	require.Equal(t, savedSession, sessionAfter)
	var next rpcwire.SessionPageV7
	s.call("session.list", workflowParams{SessionQuery: query}, &next)
	require.Equal(t, []rpcwire.SessionV7{savedSession}, next.Items)
	require.NotEmpty(t, next.Next)
	query.After = next.Next
	next = rpcwire.SessionPageV7{}
	s.call("session.list", workflowParams{SessionQuery: query}, &next)
	require.Equal(t, []rpcwire.SessionV7{rpcwire.NewSessionV7(last)}, next.Items)
	require.Empty(t, next.Next)
	require.Equal(t, history, s.history(ref))
	c := fixture.NewRPCClient(t, s.url, "")
	var problem *runtime.OperationError
	require.ErrorAs(t, c.DeleteRuntime(fixture.Context(t), "agent"), &problem)
	require.Equal(t, "conflict", problem.Code)
	require.Equal(t, "operation_rejected", problem.Reason)

	var resumed rpcwire.SessionV7
	s.call("session.resume", workflowParams{Session: ref}, &resumed)
	require.False(t, resumed.Spec.Archived)
	require.Equal(t, savedSession.Metadata.CreatedAt, resumed.Metadata.CreatedAt)
	require.Equal(t, savedSession.Status.Agent.SessionID, resumed.Status.Agent.SessionID)
	s.runWork(ref, "continue", false)
	eventsAfterResume := s.history(ref).Events
	require.Greater(t, len(eventsAfterResume), len(history.Events))
	require.Equal(t, history.Events, eventsAfterResume[:len(history.Events)])
	s.call("session.close", workflowParams{Session: ref}, nil)
	s.call("runtime.stop", workflowParams{Name: "agent"}, nil)
}

func readMigrationContents(t *testing.T, db *sql.DB) [4]string {
	t.Helper()
	var contents [4]string
	err := db.QueryRowContext(t.Context(), `SELECT cursor_key,
		(SELECT json_group_array(hex(payload)) FROM (SELECT payload FROM runtime ORDER BY name)),
		(SELECT json_group_array(hex(payload)) FROM (SELECT payload FROM session ORDER BY key)),
		(SELECT json_group_array(json_array(name, sql)) FROM (SELECT name, sql FROM sqlite_schema WHERE type = 'index' ORDER BY name))
		FROM authority`).Scan(&contents[0], &contents[1], &contents[2], &contents[3])
	require.NoError(t, err)
	return contents
}
