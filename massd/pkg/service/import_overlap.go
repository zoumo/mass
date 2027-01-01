package service

import (
	"encoding/json"
	"errors"
	"strconv"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
)

type importOverlap struct {
	agent events.AgentOrigin
	facts map[importFactKey]bool
}

func (s *Service) readImportOverlap(session resource.Session, provider string) (importOverlap, error) {
	var overlap importOverlap
	through := session.Recovery.ImportedThrough
	if through == 0 || session.Recovery.Route != 0 {
		return overlap, nil
	}
	overlap.agent = events.AgentOrigin{RuntimeName: session.Spec.RuntimeRef, SessionID: session.Status.NativeID}
	overlap.facts = make(map[importFactKey]bool)
	for position := uint64(1); position <= through; position++ {
		event, err := s.history.ReadCommitted(session.Status.SessionID, position)
		if err != nil {
			return importOverlap{}, err
		}
		meta, _ := event.Meta["nativeImport"].(map[string]any)
		record, _ := meta["recordId"].(string)
		parent, _ := meta["parentId"].(string)
		ordinal, ok := importOrdinal(meta["ordinal"])
		if record == "" || !ok || event.Agent == nil || *event.Agent != overlap.agent {
			return importOverlap{}, errors.New("committed import fact identity missing")
		}
		kind := event.Type()
		if kind == events.DialogueUserType {
			kind, ordinal = string(agent.EventUserMessage), 0
		}
		if provider == "claude" {
			parent = ""
		}
		overlap.facts[importFactKey{parent, record, kind, ordinal}] = true
	}
	return overlap, nil
}

func (overlap importOverlap) contains(event events.SessionEvent, provider string) bool {
	if len(overlap.facts) == 0 || event.Agent == nil || *event.Agent != overlap.agent || !event.Persistent() {
		return false
	}
	kind, meta := event.Type(), event.Meta
	if user := event.NativeUser(); user != nil {
		meta = user.Meta
	}
	var key importFactKey
	key.kind = kind
	native, _ := meta[provider].(map[string]any)
	switch provider {
	case "codex":
		if thread, _ := native["sourceThreadId"].(string); thread != "" && thread != overlap.agent.SessionID {
			return false
		}
		key.parent, _ = native["turnId"].(string)
		key.record, _ = native["itemId"].(string)
		if key.parent == "" {
			return false
		}
	case "claude":
		key.record, _ = native["uuid"].(string)
		if kind != string(agent.EventUserMessage) {
			var ok bool
			key.ordinal, ok = importOrdinal(native["ordinal"])
			if !ok {
				return false
			}
		}
	}
	return overlap.facts[key]
}

func importOrdinal(value any) (int, bool) {
	switch ordinal := value.(type) {
	case int:
		return ordinal, ordinal >= 0
	case json.Number:
		n, err := strconv.Atoi(string(ordinal))
		return n, err == nil && n >= 0
	case float64:
		return int(ordinal), ordinal >= 0 && ordinal == float64(int(ordinal))
	}
	return 0, false
}
