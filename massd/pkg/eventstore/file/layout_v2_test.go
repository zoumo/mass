package file_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/eventstore/file"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/metastore/backend"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/store"
)

func TestSessionWALNamesAndIndependentReopen(t *testing.T) {
	dir := t.TempDir()
	namespace := strings.Repeat("n", 63)
	name := strings.Repeat("x", 253)
	standard := "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11"
	opaque := "upstream/会話\\session"
	st, err := file.Open(dir, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })

	meta, err := backend.Open(dir, metastore.Config{}, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, meta.Close()) })

	eventIDs := make(map[string]string)
	for _, item := range []struct{ id, native string }{
		{standard, "upstream-session"},
		{uuid.NewString(), opaque},
	} {
		id := item.id
		candidate := resource.Session{
			Metadata: resource.Metadata{Namespace: namespace, Name: name},
			Spec:     resource.SessionSpec{RuntimeRef: "codex"},
			Status:   resource.SessionStatus{SessionID: id, NativeID: item.native, State: "offline"},
		}
		if id == standard {
			candidate.Status.State = "opening"
			candidate.Recovery.ImportPending = true
		}
		session, err := meta.CreateSession(candidate)
		require.NoError(t, err)
		eventID := uuid.NewString()
		fact, err := events.NewEvent(events.EventBase{
			EventID: eventID, Namespace: namespace, SessionName: name, SessionID: id, ItemID: "one", Time: time.Now().UTC(),
		}, events.AgentMessage{MessageID: "one", Content: []events.ContentBlock{events.Text(id)}}, events.NewSource())
		require.NoError(t, err)
		_, err = st.Append(id, []events.SessionEvent{fact})
		require.NoError(t, err)
		eventIDs[id] = eventID
		binding := filepath.Join(dir, "sessions", namespace, name, "eventlogs", id)
		require.FileExists(t, filepath.Join(binding, "00000000000000000001"))
		require.NoDirExists(t, filepath.Join(binding, "events.jsonl.wal"))
		var identity struct {
			SessionID string `json:"sessionId"`
		}
		require.NoError(t, json.Unmarshal(readBytes(t, filepath.Join(binding, "identity.json")), &identity))
		require.Equal(t, id, identity.SessionID)
		if id == standard {
			require.NoError(t, meta.DeleteSession(resource.SessionRef{SessionID: id}, session.Metadata.ResourceVersion))
		}
	}
	require.NoError(t, st.Close())

	reopened, err := file.Open(dir, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	for id, eventID := range eventIDs {
		awaitPage(t, reopened, id, eventID)
		page, err := reopened.ListHistory(id, store.HistoryQuery{})
		require.NoError(t, err)
		require.Len(t, page.Events, 1)
		require.Equal(t, eventID, page.Events[0].EventID)
	}
}

func TestOpenRejectsLegacyWALWithoutPublishingKeys(t *testing.T) {
	for _, layout := range []string{"jsonl", "nested"} {
		t.Run(layout, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "sessions", "default", "demo", "eventlogs", "bmF0aXZl", "events.jsonl")
			if layout == "nested" {
				path = filepath.Join(filepath.Dir(path), "events.jsonl.wal", "00000000000000000001")
			}
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			content := []byte("legacy history")
			require.NoError(t, os.WriteFile(path, content, 0o600))
			opened, err := file.Open(root, false)
			require.Error(t, err)
			require.Nil(t, opened)
			require.NoFileExists(t, filepath.Join(root, ".cursor-keys.json"))
			require.Equal(t, content, readBytes(t, path))
		})
	}
}
