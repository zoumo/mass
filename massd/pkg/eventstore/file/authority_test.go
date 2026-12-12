package file

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/store"
)

func TestStartupRebuildChecksAuthority(t *testing.T) {
	for _, tc := range []struct {
		name, changeSQL string
		moveBinding     bool
		wantErr         error
	}{
		{"missing binding", "DROP INDEX event_type", true, errWALCorrupt},
		{"checkpoint ahead", "DROP INDEX event_type", false, errProjectionAhead},
		{"event ahead without checkpoint table", "DROP TABLE sync_progress", false, errProjectionAhead},
		{"checkpoint ahead without event table", "DROP TABLE event", false, errProjectionAhead},
		{"intact authority", "DROP INDEX event_type", false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, binding, facts, healthy := projectedAuthorityFixture(t, 1)
			database := filepath.Join(dir, "history.sqlite")
			db, err := projectionDB(database, "rw", 1)
			require.NoError(t, err)
			var count int
			_, err = db.ExecContext(t.Context(), tc.changeSQL)
			require.NoError(t, err)
			if tc.moveBinding {
				require.NoError(t, db.QueryRowContext(t.Context(),
					"SELECT count(*) FROM event WHERE session_id=?", facts[0].SessionID).Scan(&count))
				require.Equal(t, 1, count)
			}
			require.NoError(t, db.Close())

			first := filepath.Join(binding, firstWALSegment)
			displaced := filepath.Join(dir, "displaced")
			original := authorityFileBytes(t, first)
			damagedBinding := binding
			switch {
			case tc.moveBinding:
				require.NoError(t, os.Rename(binding, displaced))
				damagedBinding = displaced
			case tc.wantErr != nil:
				require.NoError(t, os.Truncate(first, 0))
			}

			before := authorityFileBytes(t, database)
			damagedFirst := filepath.Join(damagedBinding, firstWALSegment)
			identityPath := filepath.Join(damagedBinding, walIdentityFile)
			firstBefore := authorityFileBytes(t, damagedFirst)
			identityBefore := authorityFileBytes(t, identityPath)
			st, err := Open(dir, false)
			if st != nil {
				t.Cleanup(func() { _ = st.Close() })
			}
			if tc.wantErr != nil {
				requireAuthorityRejection(t, st, err, facts[0].SessionID, tc.wantErr)
				require.Equal(t, before, authorityFileBytes(t, database))
				require.Equal(t, firstBefore, authorityFileBytes(t, damagedFirst))
				require.Equal(t, identityBefore, authorityFileBytes(t, identityPath))
				if tc.moveBinding {
					require.NoDirExists(t, binding)
					require.NoError(t, os.Rename(displaced, binding))
				} else {
					require.NoError(t, os.WriteFile(first, original, 0o600))
				}
				st, err = Open(dir, false)
				if st != nil {
					t.Cleanup(func() { _ = st.Close() })
				}
			}
			require.NoError(t, err)
			awaitProjected(t, st, facts[0].SessionID, facts[0].EventID)
			awaitProjected(t, st, healthy.SessionID, healthy.EventID)
			requireAuthorityHistory(t, st, facts, healthy)
		})
	}
}

func TestReadOnlyChecksAuthorityPrefix(t *testing.T) {
	for _, tc := range []struct {
		name    string
		wantErr error
	}{
		{"empty", errProjectionAhead},
		{"short nonempty", errProjectionAhead},
		{"segment gap", errWALCorrupt},
		{"different terminal ID", errWALCorrupt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, binding, facts, healthy := projectedAuthorityFixture(t, 3)
			first := filepath.Join(binding, firstWALSegment)
			third := filepath.Join(binding, "00000000000000000003")
			original := authorityFileBytes(t, first)
			data := []byte{}
			switch tc.name {
			case "short nonempty":
				data = append(walFrame(t, facts[0]), walFrame(t, facts[1])...)
			case "segment gap":
				data = walFrame(t, facts[0])
				require.NoError(t, os.WriteFile(third, walFrame(t, facts[2]), 0o600))
			case "different terminal ID":
				replacement := facts[2]
				replacement.EventID = historyFact(t, replacement.SessionID, 4, historyMessage()).EventID
				data = append(walFrame(t, facts[0]), walFrame(t, facts[1])...)
				data = append(data, walFrame(t, replacement)...)
			}
			require.NoError(t, os.WriteFile(first, data, 0o600))

			database := filepath.Join(dir, "history.sqlite")
			identityPath := filepath.Join(binding, walIdentityFile)
			before := authorityFileBytes(t, database)
			identityBefore := authorityFileBytes(t, identityPath)
			reader, err := Open(dir, true)
			if reader != nil {
				t.Cleanup(func() { _ = reader.Close() })
			}
			requireAuthorityRejection(t, reader, err, facts[0].SessionID, tc.wantErr)
			require.ErrorIs(t, err, store.ErrReplicaNotReady)
			require.Equal(t, before, authorityFileBytes(t, database))
			require.Equal(t, identityBefore, authorityFileBytes(t, identityPath))
			require.Equal(t, data, authorityFileBytes(t, first))
			if tc.name == "segment gap" {
				require.Equal(t, walFrame(t, facts[2]), authorityFileBytes(t, third))
				second := filepath.Join(binding, "00000000000000000002")
				require.NoError(t, os.WriteFile(second, walFrame(t, facts[1]), 0o600))
			} else {
				require.NoError(t, os.WriteFile(first, original, 0o600))
			}

			reader, err = Open(dir, true)
			require.NoError(t, err)
			t.Cleanup(func() { _ = reader.Close() })
			requireAuthorityHistory(t, reader, facts, healthy)
		})
	}
}

func TestReadOnlyAuthorityAllowsUnprojectedLiveTail(t *testing.T) {
	dir := t.TempDir()
	st := storeWithManualFlush(t, dir)
	const id = "live"
	first := historyFact(t, id, 1, historyMessage())
	second := historyFact(t, id, 2, historyMessage())
	appendFacts(t, st, id, first)
	awaitProjected(t, st, id, first.EventID)
	binding, err := walBinding(dir, identity{Namespace: first.Namespace, Name: first.SessionName, SessionID: id}, false)
	require.NoError(t, err)
	segment := filepath.Join(binding, firstWALSegment)
	prefix := authorityFileBytes(t, segment)
	added, err := st.AppendLive(id, []events.SessionEvent{second})
	require.NoError(t, err)
	require.Contains(t, added, second.EventID)
	tail := authorityFileBytes(t, segment)
	require.True(t, bytes.HasPrefix(tail, prefix))
	require.Greater(t, len(tail), len(prefix))

	projection := filepath.Join(dir, "history.sqlite")
	bindingFile := filepath.Join(binding, walIdentityFile)
	before := authorityFileBytes(t, projection)
	identityBefore := authorityFileBytes(t, bindingFile)
	reader, err := Open(dir, true)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reader.Close() })
	requireHistoryIDs(t, readHistoryPage(t, reader, id, store.HistoryQuery{}), first)
	require.Equal(t, tail, authorityFileBytes(t, segment))
	require.Equal(t, before, authorityFileBytes(t, projection))
	require.Equal(t, identityBefore, authorityFileBytes(t, bindingFile))

	require.NoError(t, st.flushHistoryRound())
	awaitProjected(t, reader, id, second.EventID)
	requireHistoryIDs(t, readHistoryPage(t, reader, id, store.HistoryQuery{}), first, second)
}

func projectedAuthorityFixture(t *testing.T, n int) (string, string, []events.SessionEvent, events.SessionEvent) {
	t.Helper()
	dir := t.TempDir()
	st, err := Open(dir, false)
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	facts := make([]events.SessionEvent, n)
	for i := range facts {
		facts[i] = historyFact(t, "affected", i+1, historyMessage())
	}
	healthy := historyFact(t, "healthy", 1, historyMessage())
	appendFacts(t, st, facts[0].SessionID, facts...)
	appendFacts(t, st, healthy.SessionID, healthy)
	awaitProjected(t, st, facts[0].SessionID, facts[n-1].EventID)
	require.NoError(t, st.Close())
	r := identity{SessionID: facts[0].SessionID, Namespace: facts[0].Namespace, Name: facts[0].SessionName}
	binding, err := walBinding(dir, r, false)
	require.NoError(t, err)
	return dir, binding, facts, healthy
}

func authorityFileBytes(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}

func requireAuthorityHistory(t *testing.T, st *Store, facts []events.SessionEvent, healthy events.SessionEvent) {
	t.Helper()
	for _, expected := range [][]events.SessionEvent{facts, {healthy}} {
		page := readHistoryPage(t, st, expected[0].SessionID, store.HistoryQuery{})
		requireHistoryIDs(t, page, expected...)
		for i, event := range expected {
			require.Equal(t, walFrame(t, event), walFrame(t, page.Events[i]))
		}
	}
}

func requireAuthorityRejection(t *testing.T, st *Store, err error, id string, wantErr error) {
	t.Helper()
	if st != nil {
		page := readHistoryPage(t, st, id, store.HistoryQuery{})
		t.Logf("open unexpectedly succeeded, history count=%d", len(page.Events))
	}
	require.False(t, st != nil, "open must reject unsupported history")
	require.ErrorIs(t, err, wantErr)
	require.ErrorContains(t, err, id)
}
