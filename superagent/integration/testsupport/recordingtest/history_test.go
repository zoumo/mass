package recordingtest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
)

func TestAwaitReplayHistory(t *testing.T) {
	t.Run("replica not ready then stale snapshot", func(t *testing.T) {
		oldID, wantID := "previous-event", "projected-event"
		calls := 0
		page, err := awaitReplayHistory(t.Context(), func(_ context.Context, page *store.HistoryPage) error {
			calls++
			switch calls {
			case 1:
				return runtime.Unavailable("history_replica_not_ready")
			case 2:
				page.SyncedEventID = &oldID
			case 3:
				page.SyncedEventID = &wantID
			default:
				t.Fatal("unexpected extra history read")
			}
			return nil
		}, func(page store.HistoryPage) bool {
			return page.SyncedEventID != nil && *page.SyncedEventID == wantID
		})
		require.NoError(t, err)
		require.Equal(t, &wantID, page.SyncedEventID)
		require.Equal(t, 3, calls)
	})

	t.Run("other unavailable error fails immediately", func(t *testing.T) {
		want := runtime.Unavailable("session_unavailable")
		calls := 0
		_, err := awaitReplayHistory(t.Context(), func(context.Context, *store.HistoryPage) error {
			calls++
			return want
		}, nil)
		require.ErrorIs(t, err, want)
		require.Equal(t, 1, calls)
	})

	t.Run("canceled while waiting for evidence", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		_, err := awaitReplayHistory(ctx, func(context.Context, *store.HistoryPage) error {
			cancel()
			return nil
		}, func(store.HistoryPage) bool { return false })
		require.ErrorIs(t, err, context.Canceled)
	})
}
