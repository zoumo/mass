package recordingtest

import (
	"context"
	"errors"
	"time"

	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
)

// awaitReplayHistory waits for a readable SQL snapshot and, when ready is set,
// for that snapshot to contain the evidence the caller needs.
func awaitReplayHistory(
	ctx context.Context,
	read func(context.Context, *store.HistoryPage) error,
	ready func(store.HistoryPage) bool,
) (store.HistoryPage, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for ctx.Err() == nil {
		var page store.HistoryPage
		err := read(ctx, &page)
		if err == nil {
			if ready == nil || ready(page) {
				return page, nil
			}
		} else {
			var op *runtime.OperationError
			if !errors.As(err, &op) || op.Code != "unavailable" || op.Reason != "history_replica_not_ready" {
				return store.HistoryPage{}, err
			}
		}

		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	return store.HistoryPage{}, ctx.Err()
}
