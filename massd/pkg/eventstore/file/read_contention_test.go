package file

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/store"
)

func TestHistoryReadDuringProjectionCommit(t *testing.T) {
	s, err := Open(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	const session = "busy-history"
	first := historyFact(t, session, 1, historyMessage())
	last := historyFact(t, session, 2, historyMessage())
	appendFacts(t, s, session, first, last)
	awaitProjected(t, s, session, last.EventID)
	page := readHistoryPage(t, s, session, store.HistoryQuery{Limit: 1})
	require.NotEmpty(t, page.Next)

	// In DELETE journal mode the projection commit briefly holds an exclusive
	// database lock. Hold the equivalent lock while a continuation reads.
	conn, err := s.sql.writer.Conn(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	_, err = conn.ExecContext(t.Context(), "BEGIN EXCLUSIVE")
	require.NoError(t, err)
	release := sync.OnceFunc(func() {
		_, err := conn.ExecContext(context.Background(), "ROLLBACK")
		require.NoError(t, err)
	})
	t.Cleanup(release)

	type result struct {
		page store.HistoryPage
		err  error
	}
	read := make(chan result, 1)
	go func() {
		next, err := s.ListHistory(session, store.HistoryQuery{Limit: 1, After: page.Next})
		read <- result{next, err}
	}()
	require.Eventually(t, func() bool { return s.sql.reader.Stats().InUse == 1 }, time.Second, time.Millisecond)
	select {
	case got := <-read:
		t.Fatalf("history returned before the projection commit released its lock: %v", got.err)
	case <-time.After(60 * time.Millisecond):
	}
	release()
	select {
	case got := <-read:
		require.NoError(t, got.err)
		requireHistoryIDs(t, got.page, last)
		require.Equal(t, &last.EventID, got.page.SyncedEventID)
		require.Empty(t, got.page.Next)
	case <-time.After(time.Second):
		t.Fatal("history did not return after the projection commit")
	}
}
