package service

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/resource"
)

// Use offline identities to exercise the same cache lookup used by publication
// and subscription, independently of a runtime's retired delivery lanes.
func TestBroadcastCacheRetainsOnlyObservableOfflineEntries(t *testing.T) {
	svc := NewWithOptions(nil, nil, nil, Options{ObserverCapacity: 1})
	t.Cleanup(func() { require.NoError(t, svc.Shutdown(t.Context())) })
	lookup := func(id string) *sessionBroadcast {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		b, err := svc.sessionBroadcastLocked(resource.Session{
			Metadata: resource.Metadata{Namespace: "one", Name: id},
			Status:   resource.SessionStatus{SessionID: id, State: "offline"},
		})
		require.NoError(t, err)
		return b
	}
	watched := lookup("watched")
	sub, err := watched.broadcast.Subscribe()
	require.NoError(t, err)
	for i := range 20 {
		lookup(strconv.Itoa(i))
	}
	require.Same(t, watched, lookup("watched"))
	require.LessOrEqual(t, len(svc.broadcasts), 3)
	require.NoError(t, sub.Close())
	for i := range 5 {
		lookup("new-" + strconv.Itoa(i))
	}
	require.NotContains(t, svc.broadcasts, "watched")
}
