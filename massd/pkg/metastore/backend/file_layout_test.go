package backend_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/metastore/backend"
	"github.com/zoumo/mass/massd/pkg/resource"
)

func openLayout(t *testing.T) (backend.Store, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := backend.Open(dir, metastore.Config{Backend: "file"}, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	return st, dir
}

func session(namespace, name, id string) resource.Session {
	return resource.Session{
		Metadata: resource.Metadata{Namespace: namespace, Name: name},
		Spec:     resource.SessionSpec{RuntimeRef: "codex"},
		Status:   resource.SessionStatus{SessionID: uuid.NewString(), NativeID: id, State: events.Unknown},
	}
}

func TestJSONLIndexRebuildAndStatusUpdates(t *testing.T) {
	st, dir := openLayout(t)
	placeholder := session("z", "demo", "native-z")
	placeholder.Status.State = "opening"
	placeholder.Recovery.ImportPending = true
	first, err := st.CreateSession(placeholder)
	require.NoError(t, err)
	second, err := st.CreateSession(session("a", "demo", "native-a"))
	require.NoError(t, err)
	index := filepath.Join(dir, "session_index.jsonl")
	before, err := os.Stat(index)
	require.NoError(t, err)
	original, err := os.ReadFile(index)
	require.NoError(t, err)
	first.Status.Reason = "importing"
	first, err = st.UpdateSession(first)
	require.NoError(t, err)
	after, err := os.Stat(index)
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after), "status updates must not replace the index")
	require.Equal(t, before.ModTime(), after.ModTime(), "status updates must not rewrite the index")
	b, err := os.ReadFile(index)
	require.NoError(t, err)
	require.Equal(t, original, b)
	lines := bytes.Split(bytes.TrimSuffix(b, []byte("\n")), []byte("\n"))
	require.Len(t, lines, 2)
	var row map[string]any
	require.NoError(t, json.Unmarshal(lines[1], &row))
	require.Equal(t, map[string]any{"namespace": "z", "name": "demo", "sessionId": first.Status.SessionID, "runtimeRef": "codex"}, row)
	require.NoError(t, st.DeleteSession(resource.SessionRef{SessionID: first.Status.SessionID}, first.Metadata.ResourceVersion))
	b, err = os.ReadFile(index)
	require.NoError(t, err)
	require.Equal(t, 1, bytes.Count(b, []byte("\n")))
	require.NotContains(t, string(b), first.Status.SessionID)
	require.NoError(t, st.Close())
	for _, missing := range []bool{true, false} {
		if missing {
			require.NoError(t, os.Remove(index))
		} else {
			require.NoError(t, os.WriteFile(index, []byte("corrupt index"), 0o600))
		}
		reader, err := backend.Open(dir, metastore.Config{Backend: "file"}, true)
		require.NoError(t, err, "derived index is never authoritative")
		require.NoError(t, reader.Close())
		if missing {
			_, err := os.Stat(index)
			require.True(t, os.IsNotExist(err), "read-only Open must not rebuild")
		} else {
			b, err = os.ReadFile(index)
			require.NoError(t, err)
			require.Equal(t, "corrupt index", string(b))
		}
		writer, err := backend.Open(dir, metastore.Config{Backend: "file"}, false)
		require.NoError(t, err)
		require.NoError(t, writer.Close())
		b, err = os.ReadFile(index)
		require.NoError(t, err)
		require.Equal(t, 1, bytes.Count(b, []byte("\n")))
		require.NoError(t, json.Unmarshal(bytes.TrimSpace(b), &row))
		require.Equal(t, second.Status.SessionID, row["sessionId"])
	}
}

func TestInterruptedMultiFileCommitRequiresRecovery(t *testing.T) {
	st, dir := openLayout(t)
	_, err := st.CreateSession(session("default", "existing", "native-existing"))
	require.NoError(t, err)
	path := filepath.Join(dir, "sessions", "default", "demo")
	require.NoError(t, os.MkdirAll(filepath.Join(path, "state.json"), 0o700))
	_, err = st.CreateSession(session("default", "demo", "native"))
	require.ErrorContains(t, err, "outcome_unknown")
	_, err = st.ListSessions(resource.SessionQuery{})
	require.ErrorContains(t, err, "outcome_unknown")
	_, err = backend.Open(dir, metastore.Config{Backend: "file"}, true)
	require.ErrorContains(t, err, "writable reopen required")
	require.NoError(t, st.Close())
	require.FileExists(t, filepath.Join(dir, ".pending.json"))
	require.NoError(t, os.Remove(filepath.Join(path, "state.json")))
	require.NoError(t, os.Remove(filepath.Join(dir, "sessions", "default", "existing", "state.json")))
	reopened, err := backend.Open(dir, metastore.Config{Backend: "file"}, false)
	require.NoError(t, err)
	defer reopened.Close()
	r, err := reopened.GetSession(resource.SessionRef{Namespace: "default", Name: "demo"})
	require.NoError(t, err)
	require.Equal(t, "native", r.Status.NativeID)
	existing, err := reopened.GetSession(resource.SessionRef{Namespace: "default", Name: "existing"})
	require.NoError(t, err)
	require.Equal(t, "native-existing", existing.Status.NativeID)
	_, err = os.Stat(filepath.Join(dir, ".pending.json"))
	require.True(t, os.IsNotExist(err))
}

func TestSessionUpdateDoesNotAccessUnchangedStateFile(t *testing.T) {
	st, dir := openLayout(t)
	updated, err := st.CreateSession(session("default", "updated", "native-updated"))
	require.NoError(t, err)
	unchanged, err := st.CreateSession(session("default", "unchanged", "native-unchanged"))
	require.NoError(t, err)

	statePath := filepath.Join(dir, "sessions", "default", "unchanged", "state.json")
	backupPath := filepath.Join(dir, "unchanged-state.backup")
	require.NoError(t, os.Rename(statePath, backupPath))
	require.NoError(t, os.Mkdir(statePath, 0o700))

	updated.Status.State = events.SessionState("offline")
	_, err = st.UpdateSession(updated)
	require.NoError(t, err)
	require.DirExists(t, statePath)
	require.NoError(t, os.Remove(statePath))
	require.NoError(t, os.Rename(backupPath, statePath))
	require.NoError(t, st.Close())

	reader, err := backend.Open(dir, metastore.Config{Backend: "file"}, true)
	require.NoError(t, err)
	defer reader.Close()
	current, err := reader.GetSession(resource.SessionRef{Namespace: "default", Name: "updated"})
	require.NoError(t, err)
	require.Equal(t, updated.Status.State, current.Status.State)
	current, err = reader.GetSession(resource.SessionRef{Namespace: "default", Name: "unchanged"})
	require.NoError(t, err)
	require.Equal(t, unchanged, current)
}

func TestRejectUnsafePathsAndDirectoryIdentityMismatch(t *testing.T) {
	st, dir := openLayout(t)
	for _, bad := range []string{"..", ".", "a/b", "a\\b", "\x00", ""} {
		_, err := st.CreateSession(session(bad, "demo", "native"))
		require.Error(t, err)
		_, err = st.CreateSession(session("default", bad, "native"))
		require.Error(t, err)
	}
	_, err := st.CreateSession(session("default", "demo", "native"))
	require.NoError(t, err)
	require.NoError(t, st.Close())
	ns := filepath.Join(dir, "sessions", "default")
	require.NoError(t, os.Rename(filepath.Join(ns, "demo"), filepath.Join(ns, "renamed")))
	_, err = backend.Open(dir, metastore.Config{Backend: "file"}, true)
	require.ErrorContains(t, err, "directory identity mismatch")
	require.NoError(t, os.Rename(filepath.Join(ns, "renamed"), filepath.Join(ns, "demo")))
	outside := t.TempDir()
	require.NoError(t, os.Symlink(outside, filepath.Join(dir, "sessions", "linked")))
	_, err = backend.Open(dir, metastore.Config{Backend: "file"}, false)
	require.ErrorContains(t, err, "unexpected storage entry")
	entries, err := os.ReadDir(outside)
	require.NoError(t, err)
	require.Empty(t, entries)
}
