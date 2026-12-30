package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
)

func dialogueContentDigest(content []agent.ContentBlock) string {
	raw, err := json.Marshal(content)
	if err != nil {
		return ""
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

func projectClaudeUser(session resource.Session, history *dialogueHistory, event *agent.Event, row *agent.DialogueUser) (*agent.DialogueUser, error) {
	meta, _ := event.Meta["claude"].(map[string]any)
	isEcho := row.Origin == "live" && meta["type"] == "user" && meta["isReplay"] == true
	recovered := row.Origin == "recovery" && event.Replay == nil
	if !isEcho && !recovered {
		return redactUnboundClaudeContext(row), nil
	}

	attempt, _ := meta["uuid"].(string)
	entry := history.inputs[history.attempts[attempt]]
	prior := history.rows[row.Key]
	message, _ := event.Payload.(agent.UserMessage)
	liveProof := isEcho && message.MessageID == attempt && (row.Link == "" || row.Link == attempt) &&
		entry.Generation == session.Metadata.Generation
	retainedProof := recovered && prior.InputID == entry.Request.InputID && prior.Link == attempt && prior.Evidence == "native"
	notSent := entry.Result != nil && entry.Result.Acceptance.Sent != nil && !*entry.Result.Acceptance.Sent
	safeRoot := row.Root == entry.NativeID && entry.NativeID == session.Status.NativeID &&
		row.NativeDomain == session.Recovery.RuntimeUID && row.NativeItemID == attempt &&
		entry.Request.AttemptID == attempt && !notSent &&
		row.Source == agent.DialogueUserSourceNative && !row.Conflict && !row.Ambiguous &&
		(row.Kind == agent.DialogueUserKindHuman || row.Kind == agent.DialogueUserKindUnverified)
	if safeRoot && (liveProof || retainedProof) && entry.WireDigest != "" && entry.WireDigest == dialogueContentDigest(row.Content) {
		known := agent.UserCorrelationMap{}
		known.Record(agent.UserCorrelationEntry{
			Key: row.Key, LinkedNativeKey: row.Key, Root: row.Root, Domain: row.NativeDomain,
			InputID: entry.Request.InputID, AttemptID: attempt, Purpose: entry.Request.Purpose,
			Original: entry.Request.Original, Source: agent.DialogueUserSourceLocal,
		})
		return agent.ProjectUser(agent.UserObservation{Event: event, NativeDomain: row.NativeDomain}, known)
	}
	if isEcho {
		return nil, nil
	}
	return redactUnboundClaudeContext(row), nil
}

func redactUnboundClaudeContext(row *agent.DialogueUser) *agent.DialogueUser {
	for _, block := range row.Content {
		if block.Text != nil && strings.HasPrefix(block.Text.Text, handoffHeader) {
			return nil
		}
	}
	return row
}

func claudeNativeHandoffContext(event events.SessionEvent) bool {
	if event.Native == nil || event.Native.AgentType != "claude" {
		return false
	}
	var frame struct {
		Type    string
		Message struct{ Content json.RawMessage }
	}
	if json.Unmarshal(event.Native.Raw, &frame) != nil || frame.Type != "user" {
		return false
	}
	var text string
	if json.Unmarshal(frame.Message.Content, &text) == nil {
		return strings.HasPrefix(text, handoffHeader)
	}
	var blocks []struct{ Type, Text string }
	if json.Unmarshal(frame.Message.Content, &blocks) == nil {
		for _, block := range blocks {
			if block.Type == "text" && strings.HasPrefix(block.Text, handoffHeader) {
				return true
			}
		}
	}
	return false
}
