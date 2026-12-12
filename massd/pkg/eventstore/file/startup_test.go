package file

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/store"
)

func TestStartupMissingAuthorityPreservesProjection(t *testing.T) {
	for _, mode := range []struct {
		name          string
		readOnly      bool
		removeSegment bool
	}{
		{name: "writer"},
		{name: "reader", readOnly: true},
		{name: "reader missing first segment", readOnly: true, removeSegment: true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			dir := t.TempDir()
			st, err := Open(dir, false)
			require.NoError(t, err)
			t.Cleanup(func() { _ = st.Close() })

			lost := historyFact(t, "lost", 1, historyMessage())
			other := historyFact(t, "other", 1, historyMessage())
			other.SessionName = lost.SessionName
			appendFacts(t, st, lost.SessionID, lost)
			appendFacts(t, st, other.SessionID, other)
			require.NoError(t, st.Close())

			binding, err := walBinding(dir, identity{
				Namespace: lost.Namespace, Name: lost.SessionName, SessionID: lost.SessionID,
			}, false)
			require.NoError(t, err)
			database := filepath.Join(dir, "history.sqlite")
			before, err := os.ReadFile(database)
			require.NoError(t, err)
			missing := binding
			if mode.removeSegment {
				missing = filepath.Join(binding, firstWALSegment)
			}
			displaced := filepath.Join(dir, "displaced")
			require.NoError(t, os.Rename(missing, displaced))

			reopened, err := Open(dir, mode.readOnly)
			if reopened != nil {
				t.Cleanup(func() { _ = reopened.Close() })
				progress, progressErr := reopened.GetSyncProgress(lost.SessionID)
				require.NoError(t, progressErr)
				t.Logf("orphan progress visible: %v", progress != nil)
			}
			require.ErrorIs(t, err, errWALCorrupt)
			require.Nil(t, reopened)
			require.ErrorContains(t, err, lost.SessionID)
			if mode.readOnly {
				require.ErrorIs(t, err, store.ErrReplicaNotReady)
			}
			after, err := os.ReadFile(database)
			require.NoError(t, err)
			require.Equal(t, before, after)
			_, err = os.Lstat(missing)
			require.ErrorIs(t, err, os.ErrNotExist)

			require.NoError(t, os.Rename(displaced, missing))
			recovered, err := Open(dir, mode.readOnly)
			require.NoError(t, err)
			t.Cleanup(func() { _ = recovered.Close() })
			for _, fact := range []struct {
				id      string
				eventID string
			}{
				{lost.SessionID, lost.EventID},
				{other.SessionID, other.EventID},
			} {
				page := readHistoryPage(t, recovered, fact.id, store.HistoryQuery{})
				require.Len(t, page.Events, 1)
				require.Equal(t, fact.eventID, page.Events[0].EventID)
				require.Equal(t, &fact.eventID, page.SyncedEventID)
			}
		})
	}
}

func TestStartupRetriesInterruptedIdentityWrite(t *testing.T) {
	for _, state := range []string{"empty", "partial", "complete"} {
		t.Run(state, func(t *testing.T) {
			dir := t.TempDir()
			initialized, err := Open(dir, false)
			require.NoError(t, err)
			require.NoError(t, initialized.Close())
			fact := historyFact(t, "initial", 1, historyMessage())
			r := identity{Namespace: fact.Namespace, Name: fact.SessionName, SessionID: fact.SessionID}
			binding, err := walBinding(dir, r, true)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(binding, firstWALSegment), nil, 0o600))
			data, err := json.Marshal(r)
			require.NoError(t, err)
			switch state {
			case "empty":
				data = nil
			case "partial":
				data = data[:len(data)-1]
			}
			f, err := os.CreateTemp(binding, ".write-*")
			require.NoError(t, err)
			_, err = f.Write(data)
			require.NoError(t, err)
			require.NoError(t, f.Close())

			st, err := Open(dir, false)
			require.NoError(t, err)
			t.Cleanup(func() { _ = st.Close() })
			require.FileExists(t, f.Name())
			require.NoFileExists(t, filepath.Join(binding, walIdentityFile))
			reader, err := Open(dir, true)
			require.NoError(t, err)
			t.Cleanup(func() { _ = reader.Close() })
			requireHistoryIDs(t, readHistoryPage(t, reader, fact.SessionID, store.HistoryQuery{}))
			appendFacts(t, st, fact.SessionID, fact)
			require.NoFileExists(t, f.Name())
			awaitProjected(t, reader, fact.SessionID, fact.EventID)
			requireHistoryIDs(t, readHistoryPage(t, reader, fact.SessionID, store.HistoryQuery{}), fact)
			require.NoError(t, st.Close())
			reopened, err := Open(dir, false)
			require.NoError(t, err)
			t.Cleanup(func() { _ = reopened.Close() })
			requireHistoryIDs(t, readHistoryPage(t, reopened, fact.SessionID, store.HistoryQuery{}), fact)
		})
	}
}

func TestStartupUnboundWALPreservesUnknownEntries(t *testing.T) {
	for _, damage := range []string{"unknown file", "history", "unknown temp content", "temp symlink", "temp directory", "missing first segment"} {
		t.Run(damage, func(t *testing.T) {
			dir := t.TempDir()
			initialized, err := Open(dir, false)
			require.NoError(t, err)
			require.NoError(t, initialized.Close())
			r := identity{Namespace: "default", Name: "demo", SessionID: "native"}
			binding, err := walBinding(dir, r, true)
			require.NoError(t, err)
			segment := filepath.Join(binding, firstWALSegment)
			temp := filepath.Join(binding, ".write-123")
			var data []byte
			if damage == "history" {
				data = walFrame(t, walFact(t, r, "unbound history"))
			}
			if damage != "missing first segment" {
				require.NoError(t, os.WriteFile(segment, data, 0o600))
			}
			switch damage {
			case "unknown file":
				require.NoError(t, os.WriteFile(filepath.Join(binding, "unknown"), nil, 0o600))
			case "unknown temp content":
				tempData := []byte("other data")
				require.NoError(t, os.WriteFile(temp, tempData, 0o600))
			case "temp symlink":
				require.NoError(t, os.Symlink(segment, temp))
			case "temp directory":
				require.NoError(t, os.Mkdir(temp, 0o700))
			default:
				require.NoError(t, os.WriteFile(temp, nil, 0o600))
			}

			st, err := Open(dir, false)
			if st != nil {
				t.Cleanup(func() { _ = st.Close() })
			}
			require.Error(t, err)
			require.Nil(t, st)
			require.NoFileExists(t, filepath.Join(binding, walIdentityFile))
			if damage != "missing first segment" {
				got, err := os.ReadFile(segment)
				require.NoError(t, err)
				require.Len(t, got, len(data))
				if len(data) > 0 {
					require.Equal(t, data, got)
				}
			}
			switch damage {
			case "unknown file":
				require.FileExists(t, filepath.Join(binding, "unknown"))
			case "unknown temp content":
				got, err := os.ReadFile(temp)
				require.NoError(t, err)
				require.Equal(t, []byte("other data"), got)
			case "temp symlink":
				target, err := os.Readlink(temp)
				require.NoError(t, err)
				require.Equal(t, segment, target)
			case "temp directory":
				require.DirExists(t, temp)
			default:
				require.FileExists(t, temp)
			}
		})
	}
}
