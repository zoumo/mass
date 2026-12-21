package file

import (
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/store"
)

func revisionFacts(t *testing.T, session string) (events.SessionEvent, events.SessionEvent, events.SessionEvent) {
	t.Helper()
	first := historyFact(t, session, 1, historyMessage())
	second := historyFact(t, session, 2, historyMessage())
	revision := historyFact(t, session, 3, historyMessage())
	revision.ItemID = first.ItemID
	revision.Time = first.Time.Add(-time.Hour)
	return first, second, revision
}

func TestEventStoreRevisionReplay(t *testing.T) {
	const session = "revision-replay"
	dir := t.TempDir()
	st, err := Open(dir, false)
	require.NoError(t, err)
	defer st.Close()

	first, second, revision := revisionFacts(t, session)

	added, err := st.AppendLive(session, []events.SessionEvent{first, second})
	require.NoError(t, err)
	require.Len(t, added, 2)
	require.NoError(t, st.FlushHistory(session))
	_, end, err := st.CommittedBounds(session, "")
	require.NoError(t, err)
	require.Equal(t, uint64(2), end, "flush lost committed WAL prefix")
	awaitProjected(t, st, session, second.EventID)
	tx, err := st.readProjection()
	require.NoError(t, err)
	_, position, err := historyProgress(tx, session)
	require.NoError(t, tx.Rollback())
	require.NoError(t, err)
	require.LessOrEqual(t, position, end, "projection checkpoint ahead of durable WAL")
	require.Equal(t, end, position)

	appendFacts(t, st, session, revision)
	awaitProjected(t, st, session, revision.EventID)
	page := readHistoryPage(t, st, session, store.HistoryQuery{})
	seen := make(map[string]bool)
	for _, e := range page.Events {
		require.False(t, seen[e.EventID], "duplicate snapshot delivery %s", e.EventID)
		seen[e.EventID] = true
	}
	require.Len(t, page.Events, 2)
	require.Equal(t, revision.EventID, page.Events[0].EventID, "same-key revision rolled back")
	requireHistoryIDs(t, page, revision, second)
	require.Equal(t, &revision.EventID, page.SyncedEventID)
	require.NoError(t, st.Close())

	reopened, err := Open(dir, false)
	require.NoError(t, err)
	defer reopened.Close()
	checkRevisionReplay(t, reopened, session, first, second, revision)
}

func checkRevisionReplay(t *testing.T, st *Store, session string, first, second, revision events.SessionEvent) {
	t.Helper()
	awaitProjected(t, st, session, revision.EventID)
	check := func() {
		t.Helper()
		page := readHistoryPage(t, st, session, store.HistoryQuery{})
		requireHistoryIDs(t, page, revision, second)
		require.Equal(t, &revision.EventID, page.SyncedEventID)
		_, end, err := st.CommittedBounds(session, "")
		require.NoError(t, err)
		require.Equal(t, uint64(3), end)
		for i, want := range []events.SessionEvent{first, second, revision} {
			got, err := st.ReadCommitted(session, uint64(i+1))
			require.NoError(t, err)
			require.Equal(t, want.EventID, got.EventID)
		}
	}
	check()
	added, err := st.AppendLive(session, []events.SessionEvent{first})
	require.NotErrorIs(t, err, errDuplicateWALID, "replayed ID reached WAL insertion")
	require.NoError(t, err)
	require.Empty(t, added, "old event ID appended again")
	require.NoError(t, st.FlushHistory(session))
	check()
}

func TestRevisionCrashWithLaggingProjection(t *testing.T) {
	const session = "revision-crash"
	const crashDir = "MASS_REVISION_CRASH_DIR"
	first, second, revision := revisionFacts(t, session)

	if dir := os.Getenv(crashDir); dir != "" {
		st, err := Open(dir, false)
		require.NoError(t, err)
		appendFacts(t, st, session, first)
		awaitProjected(t, st, session, first.EventID)
		// Keep the write transaction open until process exit.
		t.Cleanup(holdProjectionWriter(t, dir))
		appendFacts(t, st, session, second, revision)
		_, end, err := st.CommittedBounds(session, "")
		require.NoError(t, err)
		require.Equal(t, uint64(3), end)
		got, err := st.ReadCommitted(session, end)
		require.NoError(t, err)
		require.Equal(t, revision.EventID, got.EventID)
		page := readHistoryPage(t, st, session, store.HistoryQuery{})
		requireHistoryIDs(t, page, first)
		require.Equal(t, &first.EventID, page.SyncedEventID)
		os.Exit(77)
	}

	dir := t.TempDir()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRevisionCrashWithLaggingProjection$")
	cmd.Env = append(os.Environ(), crashDir+"="+dir)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit, string(out))
	require.Equal(t, 77, exit.ExitCode(), string(out))
	reopened, err := Open(dir, false)
	require.NoError(t, err)
	defer reopened.Close()
	checkRevisionReplay(t, reopened, session, first, second, revision)
}
