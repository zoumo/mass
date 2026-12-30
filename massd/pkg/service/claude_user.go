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
	if row.Root != session.Status.NativeID || row.NativeDomain != session.Recovery.RuntimeUID {
		return nil, nil
	}

	attempt, _ := meta["uuid"].(string)
	inputID, knownAttempt := history.attempts[attempt]
	clientID, _ := meta["clientId"].(string)
	nativeLink, _ := meta["userMessageUuid"].(string)
	message, _ := event.Payload.(agent.UserMessage)
	prior := history.rows[row.Key]
	_, knownNativeID := history.attempts[row.NativeItemID]
	claimed := knownAttempt || knownNativeID || prior.InputID != ""
	conflictingLink := false
	hasLink := false
	for _, link := range []string{row.Link, clientID, nativeLink} {
		if link != "" {
			hasLink = true
			_, knownLink := history.attempts[link]
			claimed = claimed || knownLink
			conflictingLink = conflictingLink || link != attempt
		}
	}
	if isEcho {
		_, knownMessage := history.attempts[message.MessageID]
		claimed = claimed || knownMessage
	}
	if row.Conflict || row.Ambiguous {
		return nil, nil
	}
	if claimed {
		if inputID == "" || attempt == "" || row.NativeItemID != attempt || conflictingLink ||
			row.Source != agent.DialogueUserSourceNative ||
			row.Kind != agent.DialogueUserKindHuman && row.Kind != agent.DialogueUserKindUnverified {
			return nil, nil
		}
		entry := history.inputs[inputID]
		if row.Root != entry.NativeID || entry.Request.InputID != inputID || entry.Request.AttemptID != attempt ||
			entry.Result != nil && entry.Result.Acceptance.Sent != nil && !*entry.Result.Acceptance.Sent ||
			entry.WireDigest == "" || entry.WireDigest != dialogueContentDigest(row.Content) {
			return nil, nil
		}
		sameOwner := prior.InputID == inputID && prior.Link == attempt && prior.Evidence == "native" &&
			prior.Source == agent.DialogueUserSourceNative && !prior.Conflict && !prior.Ambiguous
		liveProof := isEcho && message.MessageID == attempt && entry.Generation == session.Metadata.Generation
		retainedProof := recovered && sameOwner
		if prior.InputID != "" && !sameOwner || !liveProof && !retainedProof {
			return nil, nil
		}
		return bindClaudeUser(event, row, entry)
	}
	if isEcho && (hasLink || attempt == "" || row.NativeItemID != attempt || message.MessageID != attempt ||
		row.Source != agent.DialogueUserSourceNative || row.Evidence != "native" || !row.CountsAsMainlineHuman()) {
		return nil, nil
	}
	return redactUnboundClaudeContext(row), nil
}

func bindClaudeUser(event *agent.Event, row *agent.DialogueUser, entry events.InputJournal) (*agent.DialogueUser, error) {
	request := entry.Request
	known := agent.UserCorrelationMap{}
	known.Record(agent.UserCorrelationEntry{
		Key: row.Key, LinkedNativeKey: row.Key, Root: row.Root, Domain: row.NativeDomain,
		InputID: request.InputID, AttemptID: request.AttemptID, Purpose: request.Purpose,
		Original: request.Original, Source: agent.DialogueUserSourceLocal,
	})
	bound, err := agent.ProjectUser(agent.UserObservation{Event: event, NativeDomain: row.NativeDomain}, known)
	if err != nil || bound == nil {
		return nil, err
	}
	if bound.Key != row.Key || bound.Root != row.Root || bound.NativeDomain != row.NativeDomain ||
		bound.NativeItemID != row.NativeItemID || bound.Source != row.Source || bound.Evidence != "native" ||
		bound.InputID != request.InputID || bound.Link != request.AttemptID || bound.Conflict || bound.Ambiguous ||
		!sameContent(bound.Content, request.Original) {
		return nil, nil
	}
	return bound, nil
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
