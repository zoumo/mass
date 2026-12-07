package service

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
)

func newContextCaptureLane(source events.Source) *lane {
	return &lane{
		session: resource.Session{
			Metadata: resource.Metadata{UID: "uid-1", Namespace: "one", Name: "demo"},
			Spec:     resource.SessionSpec{RuntimeRef: "agent"},
			Status:   resource.SessionStatus{SessionID: "native-1"},
		},
		source: source,
	}
}

func contextCaptureEvent(t *testing.T, source events.Source, replay *events.ReplaySource) events.SessionEvent {
	t.Helper()
	used := int64(42)
	event, err := events.NewEvent(events.EventBase{
		EventID:     uuid.NewString(),
		Namespace:   "one",
		SessionName: "demo",
		SessionID:   "native-1",
		Time:        time.Now().UTC(),
		Replay:      replay,
	}, events.UsageUpdate{Context: &agent.ContextUsagePayload{
		State:      agent.ContextUsageAvailable,
		ObservedAt: time.Now().UTC(),
		UsedTokens: &used,
	}}, source)
	require.NoError(t, err)
	return event
}

func TestCaptureContextUsageRejectsReplayAndForeignSource(t *testing.T) {
	source := events.NewSource()
	l := newContextCaptureLane(source)
	svc := &Service{
		contextBindings:    map[string]contextBinding{},
		contextProjections: make(chan contextObservation, 2),
	}
	svc.bindContextLocked(&runBinding{}, l)

	svc.captureContextUsageLocked(l, contextCaptureEvent(t, source, &events.ReplaySource{LoadID: "load-1"}))
	require.Empty(t, svc.contextProjections)

	foreign := events.NewSource()
	svc.captureContextUsageLocked(l, contextCaptureEvent(t, foreign, nil))
	require.Empty(t, svc.contextProjections)

	svc.captureContextUsageLocked(l, contextCaptureEvent(t, source.WithWork("work-1"), nil))
	require.Len(t, svc.contextProjections, 1)
	observation := <-svc.contextProjections
	require.Equal(t, "native-1", observation.sessionID)
	require.Equal(t, source.WithWork(""), observation.source)
	require.Equal(t, uint64(1), observation.sequence)
}
