package service

import (
	"github.com/google/uuid"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
)

func coverageGap(lane *lane, reason string) (events.SessionEvent, error) {
	session := lane.session
	base := dialogueBase(session, uuid.NewString(), nativeItemKey(session.Status.NativeID, "history-coverage"))
	return events.NewEvent(base, events.HistoryCoverage{Status: agent.HistoryCoverageGap, Reason: reason}, lane.source)
}
