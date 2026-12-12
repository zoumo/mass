package file

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/store"
)

// Exit with real SQLite event rows and progress still inside an uncommitted
// transaction. The child has already returned from the foreground WAL append.
func TestEventProjectionProcessExit(t *testing.T) {
	if dir := os.Getenv("MASS_EVENTSTORE_CRASH_DIR"); dir != "" {
		ready := make(chan struct{})
		st, err := openStore(dir, false, defaultProjectionLimits(), func(*sql.Tx) error {
			<-ready
			os.Exit(77)
			return nil
		})
		require.NoError(t, err)
		raw, err := os.ReadFile(filepath.Join(dir, "peer-events.json"))
		require.NoError(t, err)
		var facts []events.SessionEvent
		require.NoError(t, json.Unmarshal(raw, &facts))
		_, err = st.Append("native", facts)
		require.NoError(t, err)
		close(ready)
		select {}
	}
	dir := t.TempDir()
	st, err := Open(dir, false)
	require.NoError(t, err)
	one := historyFact(t, "native", 1, historyMessage())
	two := historyFact(t, "native", 2, historyMessage())
	_, err = st.Append("native", []events.SessionEvent{one, two})
	require.NoError(t, err)
	awaitProjected(t, st, "native", two.EventID)
	page, err := st.ListHistory("native", store.HistoryQuery{Limit: 1})
	require.NoError(t, err)
	require.NoError(t, st.Close())

	facts := []events.SessionEvent{historyFact(t, "native", 3, historyMessage()), historyFact(t, "native", 4, historyMessage())}
	raw, err := json.Marshal(facts)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "peer-events.json"), raw, 0o600))
	bin, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "-test.run=^TestEventProjectionProcessExit$")
	cmd.Env = append(os.Environ(), "MASS_EVENTSTORE_CRASH_DIR="+dir)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit, string(out))
	require.Equal(t, 77, exit.ExitCode(), string(out))

	reopened, err := Open(dir, false)
	require.NoError(t, err)
	defer reopened.Close()
	awaitProjected(t, reopened, "native", facts[1].EventID)
	next, err := reopened.ListHistory("native", store.HistoryQuery{After: page.Next})
	require.NoError(t, err)
	requireHistoryIDs(t, next, two, facts[0], facts[1])
	_, err = reopened.Append("native", facts)
	require.NoError(t, err)
	_, end, err := reopened.CommittedBounds("native", "")
	require.NoError(t, err)
	require.EqualValues(t, 4, end)
}
