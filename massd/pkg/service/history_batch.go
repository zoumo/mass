package service

import (
	"encoding/json"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
)

const (
	historyBatchFacts  = 8
	historyBatchEvents = 96
	historyBatchBytes  = 256 << 10
)

// collectHistory looks only at already queued content from the same work. The
// consumer publishes none of this prefix until its facts are written to WAL.
// A lookahead item that ends the prefix remains next in delivery order.
func (s *Service) collectHistory(l *lane, first delivery, imported importOverlap, provider string) ([]events.SessionEvent, []delivery, *delivery) {
	event := first.item.Event
	fact := event.WithoutNative()
	facts := []events.SessionEvent{fact}
	source := event.Source()
	if len(l.queue.items) == 0 || !batchContent(first, source) {
		return facts, nil, nil
	}
	raw, err := json.Marshal(fact)
	if err != nil || len(raw) >= historyBatchBytes {
		return facts, nil, nil
	}
	bytes := len(raw)
	var followers []delivery
	for len(facts) < historyBatchFacts && len(followers)+1 < historyBatchEvents {
		s.mu.Lock()
		if l.closing || !l.source.SameRun(source) || (l.load != nil && !l.load.complete.Load()) || len(l.queue.items) == 0 {
			s.mu.Unlock()
			break
		}
		next := <-l.queue.items
		l.historyLookahead++
		s.mu.Unlock()
		if !batchContent(next, source) || imported.contains(next.item.Event, provider) {
			return facts, followers, &next
		}
		e := next.item.Event
		if e.Persistent() {
			if e.Native != nil && e.Validate() != nil {
				return facts, followers, &next
			}
			fact := e.WithoutNative()
			raw, err := json.Marshal(fact)
			if err != nil || len(raw) > historyBatchBytes-bytes {
				return facts, followers, &next
			}
			bytes += len(raw)
			facts = append(facts, fact)
		} else if err := e.Validate(); err != nil {
			return facts, followers, &next
		}
		followers = append(followers, next)
	}
	return facts, followers, nil
}

func batchContent(entry delivery, source events.Source) bool {
	e := entry.item.Event
	if entry.barrier != nil || entry.submitted != nil || entry.item.Control != nil || e.Replay != nil {
		return false
	}
	if _, recovered := recoveredClaudeMessage(e); recovered {
		return false
	}
	if e.Type() == string(agent.EventSessionNativeEvent) {
		return e.Source().SameRun(source)
	}
	if e.Source() != source {
		return false
	}
	switch e.Payload().(type) {
	case events.AgentMessage, events.AgentThinking, events.ToolCall, events.ToolResult,
		events.MessageChunk, events.ThinkingChunk, events.ToolChunk:
		return true
	default:
		return false
	}
}
