package fixture

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/store"
)

// AwaitHistory gets a single snapshot at the expected projected event. Callers
// still check the snapshot's content, order, filtering and paging separately.
func AwaitHistory(t *testing.T, eventID string, read func(*store.HistoryPage) error) store.HistoryPage {
	t.Helper()
	require.NotEmpty(t, eventID)
	var projected store.HistoryPage
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		var page store.HistoryPage
		if assert.NoError(collect, read(&page)) && assert.Equal(collect, &eventID, page.SyncedEventID) {
			projected = page
		}
	}, 5*time.Second, 10*time.Millisecond)
	return projected
}
