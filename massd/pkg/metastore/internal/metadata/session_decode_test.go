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
	"github.com/zoumo/mass/massd/pkg/runtime"
)

const originalSessionID = "00000000-0000-4000-8000-000000000001"

func TestSessionDecodeRejectsUnknownStatusFields(t *testing.T) {
	for _, mode := range []string{"sqlite", "file", "file pending commit"} {
		t.Run(mode, func(t *testing.T) {
			testSessionDecodeRejectsUnknownField(t, mode, `unknown field "reconciledTurn"`, func(payload []byte) []byte {
				sessionID := []byte(`"sessionId":"` + originalSessionID + `"`)
				require.Equal(t, 1, bytes.Count(payload, sessionID))
				return bytes.Replace(payload, sessionID, []byte(`"reconciledTurn":null,"sessionId":"`+originalSessionID+`"`), 1)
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

func TestSessionDecodeRejectsInvalidLastWorkState(t *testing.T) {
	for _, mode := range []string{"sqlite", "file", "file pending commit"} {
		for _, invalid := range []string{"idle", "offline", "opening", "closing", "unknown", "bogus"} {
			t.Run(mode+"/"+invalid, func(t *testing.T) {
				err := runSessionDecodeMutation(t, mode, func(payload []byte) []byte {
					sessionID := []byte(`"sessionId":"` + originalSessionID + `"`)
					require.Equal(t, 1, bytes.Count(payload, sessionID))
					replacement := []byte(`"lastWorkState":"` + invalid + `","sessionId":"` + originalSessionID + `"`)
					return bytes.Replace(payload, sessionID, replacement, 1)
				})
				require.ErrorContains(t, err, "invalid stored Session lastWorkState")
				require.ErrorIs(t, err, runtime.ErrInvalidArgument)
			})
		}
	}
}

func TestSessionDecodeAcceptsValidAndLegacyLastWorkState(t *testing.T) {
	for _, mode := range []string{"sqlite", "file", "file pending commit"} {
		for _, tc := range []struct {
			name string
			want events.SessionState
		}{
			{name: "legacy omitted", want: ""},
			{name: "running", want: events.Running},
			{name: "requires_action", want: events.RequiresAction},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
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
					Status:   resource.SessionStatus{SessionID: originalSessionID, NativeID: "original", State: events.Unknown},
				})
				require.NoError(t, err)
				if mode == "file pending commit" {
					session.Status.Reason = "session_observation_lost"
				}
				var record any = session
				if mode == "file pending commit" {
					next := s.data
					next.Sessions = map[string]resource.Session{"one/original": session}
					record = metadataIntent{Format: 1, Next: next, Created: map[string]bool{}}
				}
				payload, err := json.Marshal(record)
				require.NoError(t, err)
				if tc.want != "" {
					sessionID := []byte(`"sessionId":"` + originalSessionID + `"`)
					require.Equal(t, 1, bytes.Count(payload, sessionID))
					replacement := []byte(`"lastWorkState":"` + string(tc.want) + `","sessionId":"` + originalSessionID + `"`)
					payload = bytes.Replace(payload, sessionID, replacement, 1)
				} else {
					require.NotContains(t, string(payload), "lastWorkState")
				}
				path := filepath.Join(dir, "sessions", "one", "original", "state.json")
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

				reopened, err := open(dir, false)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, reopened.Close()) })
				if mode == "file pending commit" {
					_, err = os.Lstat(pending)
					require.True(t, os.IsNotExist(err))
				}
				got, err := reopened.GetSession(resource.SessionRef{SessionID: session.Status.SessionID})
				require.NoError(t, err)
				require.Equal(t, tc.want, got.Status.LastWorkState)
			})
		}
	}
}

func testSessionDecodeRejectsUnknownField(t *testing.T, mode, want string, mutate func([]byte) []byte) {
	t.Helper()
	err := runSessionDecodeMutation(t, mode, mutate)
	require.ErrorContains(t, err, want)
}

func runSessionDecodeMutation(t *testing.T, mode string, mutate func([]byte) []byte) error {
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
		Status:   resource.SessionStatus{SessionID: originalSessionID, NativeID: "original", State: events.Unknown},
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
	if mode == "file pending commit" {
		saved, readErr := os.ReadFile(pending)
		require.NoError(t, readErr)
		require.Equal(t, payload, saved)
	}
	return err
}
