package metadata

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/internal/fileio"
	"github.com/zoumo/mass/massd/pkg/resource"
)

func TestSessionDecodeRejectsUnknownStatusFields(t *testing.T) {
	for _, mode := range []string{"sqlite", "file", "file pending commit"} {
		t.Run(mode, func(t *testing.T) {
			testSessionDecodeRejectsUnknownField(t, mode, `unknown field "reconciledTurn"`, func(payload []byte) []byte {
				sessionID := []byte(`"sessionId":"original"`)
				require.Equal(t, 1, bytes.Count(payload, sessionID))
				return bytes.Replace(payload, sessionID, []byte(`"reconciledTurn":null,"sessionId":"original"`), 1)
			})
		})
	}
}

func TestSessionDecodeRejectsUnknownMetadataFields(t *testing.T) {
	for _, mode := range []string{"sqlite", "file", "file pending commit"} {
		t.Run(mode, func(t *testing.T) {
			testSessionDecodeRejectsUnknownField(t, mode, `unknown field "future"`, func(payload []byte) []byte {
				metadata := []byte(`"metadata":{`)
				require.Equal(t, 1, bytes.Count(payload, metadata))
				return bytes.Replace(payload, metadata, []byte(`"metadata":{"future":1,`), 1)
			})
		})
	}
}

func testSessionDecodeRejectsUnknownField(t *testing.T, mode, want string, mutate func([]byte) []byte) {
	t.Helper()
	dir := t.TempDir()
	open := OpenFile
	if mode == "sqlite" {
		open = OpenSQLite
	}
	s, err := open(dir, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	session, err := s.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "original"},
		Spec:     resource.SessionSpec{RuntimeRef: "codex"},
		Status:   resource.SessionStatus{SessionID: "original", State: events.Unknown},
	})
	require.NoError(t, err)
	path := filepath.Join(dir, "sessions", "one", "original", "state.json")
	var record any = session
	if mode == "file pending commit" {
		session.Status.Reason = "session_observation_lost"
		next := s.data
		next.Sessions = map[string]resource.Session{"one/original": session}
		record = metadataIntent{Format: 1, Next: next, Created: map[string]bool{}}
	}
	payload, err := json.Marshal(record)
	require.NoError(t, err)
	payload = mutate(payload)
	pending := filepath.Join(dir, ".pending.json")
	switch mode {
	case "sqlite":
		_, err = s.sql.conn.ExecContext(t.Context(), "UPDATE session SET payload=? WHERE session_id=?", payload, session.Status.SessionID)
	case "file":
		err = fileio.AtomicBytes(path, payload)
	case "file pending commit":
		err = fileio.AtomicBytes(pending, payload)
	}
	require.NoError(t, err)
	require.NoError(t, s.Close())

	_, err = open(dir, false)
	require.ErrorContains(t, err, want)
	if mode == "file pending commit" {
		saved, err := os.ReadFile(pending)
		require.NoError(t, err)
		require.Equal(t, payload, saved)
	}
}
