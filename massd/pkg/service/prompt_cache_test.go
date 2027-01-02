package service

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func TestPromptCacheIdentityAndLifetime(t *testing.T) {
	var cache promptCache
	now := time.Now()
	session := resource.Session{
		Metadata: resource.Metadata{UID: "stable", Generation: 1},
		Spec:     resource.SessionSpec{RuntimeRef: "runtime"},
		Status:   resource.SessionStatus{NativeID: "native"},
		Recovery: resource.SessionRecovery{RuntimeUID: "runtime-owner", Route: 1},
	}
	input := runtime.Input{InputID: "same", Content: []events.ContentBlock{events.Text("original")}}
	key, start, _, err := cache.begin(session, input, now)
	require.NoError(t, err)
	require.True(t, start)
	_, start, receipt, err := cache.begin(session, input, now.Add(2*promptCacheTTL))
	require.False(t, start, "an in-flight request never expires")
	require.ErrorContains(t, err, "input_unverified")
	require.Nil(t, receipt.Acceptance.Sent)

	changed := input
	changed.Content = []events.ContentBlock{events.Text("different")}
	_, start, receipt, err = cache.begin(session, changed, now)
	require.False(t, start)
	require.ErrorContains(t, err, "input_identity_conflict")
	require.Equal(t, new(false), receipt.Acceptance.Sent)

	complete := runtime.InputReceipt{InputID: input.InputID, Result: agent.InputApplied, Acceptance: runtime.Acceptance{Sent: new(true)}}
	finished := now.Add(2 * promptCacheTTL)
	cache.finish(key, complete, nil, finished)
	session.Metadata.Generation++
	_, start, receipt, err = cache.begin(session, input, finished)
	require.False(t, start)
	require.NoError(t, err)
	require.Equal(t, complete, receipt, "ordinary configuration changes do not change the target")
	*receipt.Acceptance.Sent = false
	_, _, receipt, err = cache.begin(session, input, finished)
	require.NoError(t, err)
	require.Equal(t, complete, receipt, "returned evidence cannot mutate the cached receipt")
	session.Recovery.Route++
	_, start, _, err = cache.begin(session, input, finished)
	require.False(t, start)
	require.ErrorContains(t, err, "input_identity_conflict")
	_, start, _, err = cache.begin(session, changed, finished.Add(promptCacheTTL))
	require.True(t, start)
	require.NoError(t, err, "beyond the TTL this ID may represent new input")
}

func TestPromptCacheCapacityProtectsOwners(t *testing.T) {
	var cache promptCache
	now := time.Now()
	session := resource.Session{Metadata: resource.Metadata{UID: "stable"}}
	oldest := runtime.Input{InputID: "first"}
	key, start, _, err := cache.begin(session, oldest, now)
	require.True(t, start)
	require.NoError(t, err)
	for index := 1; index < promptCacheCapacity; index++ {
		_, admitted, _, admitErr := cache.begin(session, runtime.Input{InputID: strconv.Itoa(index)}, now)
		require.True(t, admitted)
		require.NoError(t, admitErr)
	}
	next := runtime.Input{InputID: "not admitted"}
	_, start, receipt, err := cache.begin(session, next, now.Add(promptCacheTTL))
	require.False(t, start)
	require.ErrorContains(t, err, "prompt_deduplication_capacity")
	require.Equal(t, new(false), receipt.Acceptance.Sent)
	cache.finish(key, receipt, nil, now)
	_, start, _, err = cache.begin(session, next, now)
	require.True(t, start)
	require.NoError(t, err)
	require.Len(t, cache.entries, promptCacheCapacity)
	_, start, _, err = cache.begin(session, oldest, now)
	require.False(t, start)
	require.ErrorContains(t, err, "prompt_deduplication_capacity", "the only completed entry was evicted")
}
