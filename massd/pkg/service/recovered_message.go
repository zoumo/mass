package service

import "github.com/zoumo/mass/massd/pkg/events"

func recoveredClaudeMessage(event events.SessionEvent) (events.AgentMessage, bool) {
	message, ok := event.Payload().(events.AgentMessage)
	claude, _ := event.Meta["claude"].(map[string]any)
	return message, ok && event.Replay == nil && event.ItemID != "" && claude["origin"] == "recovery"
}

func (s *Service) committedAssistantMessages(id string) (map[string]events.AgentMessage, error) {
	_, end, err := s.history.CommittedBounds(id, "")
	if err != nil {
		return nil, err
	}
	messages := make(map[string]events.AgentMessage)
	for position := uint64(1); position <= end; position++ {
		event, err := s.history.ReadCommitted(id, position)
		if err != nil {
			return nil, err
		}
		if message, ok := event.Payload().(events.AgentMessage); ok && event.ItemID != "" {
			messages[event.ItemID] = message
		}
	}
	return messages, nil
}
