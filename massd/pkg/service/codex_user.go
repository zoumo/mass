package service

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/google/uuid"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
)

const codexHandoffMarker = "MASS handoff attempt: "

func codexHandoffDigest(content []agent.ContentBlock) string {
	blocks := make([]agent.ContentBlock, 0, len(content))
	for _, block := range content {
		if block.Text != nil {
			blocks = append(blocks, events.Text(block.Text.Text))
		}
	}
	return dialogueContentDigest(blocks)
}

func codexHandoffAttempts(text string) []uuid.UUID {
	var attempts []uuid.UUID
	for {
		_, tagged, found := strings.Cut(text, handoffHeader+codexHandoffMarker)
		if !found {
			return attempts
		}
		attempt, _, separated := strings.Cut(tagged, "\n")
		if parsed, err := uuid.Parse(attempt); separated && err == nil && parsed.String() == attempt {
			attempts = append(attempts, parsed)
		}
		text = tagged
	}
}

func (history *dialogueHistory) codexHandoffInput(attempt string) (events.InputJournal, bool) {
	id := history.attempts[attempt]
	entry, found := history.inputs[id]
	return entry, found && attempt != "" && entry.Request.AttemptID == attempt && entry.CodexHandoffDigest != ""
}

func projectCodexUser(session resource.Session, history *dialogueHistory, base *events.EventBase, row *agent.DialogueUser) *agent.DialogueUser {
	for index, block := range row.Content {
		if block.Text == nil {
			continue
		}
		for _, attempt := range codexHandoffAttempts(block.Text.Text) {
			entry, wrapped := history.codexHandoffInput(attempt.String())
			if !wrapped {
				continue
			}
			if index != 0 || !strings.HasPrefix(block.Text.Text, handoffHeader+codexHandoffMarker+attempt.String()+"\n") ||
				row.Source != agent.DialogueUserSourceNative || row.Kind != agent.DialogueUserKindUnverified ||
				row.Conflict || row.Ambiguous || row.Root != entry.NativeID || row.Root != session.Status.NativeID ||
				row.NativeDomain != session.Recovery.RuntimeUID || row.Link != "" && row.Link != attempt.String() ||
				row.Origin == "live" && entry.Generation != session.Metadata.Generation ||
				entry.Result != nil && entry.Result.Acceptance.Sent != nil && !*entry.Result.Acceptance.Sent ||
				entry.CodexHandoffDigest != codexHandoffDigest(row.Content) {
				return nil
			}
			if prev, found := history.rows[row.Key]; found && !sameContent(prev.Content, entry.Request.Original) {
				return nil
			}
			clean := *row
			clean.Content = entry.Request.Original
			base.EventID = uuid.NewSHA1(attempt, []byte("massd/codex-handoff-user")).String()
			return &clean
		}
	}
	if _, known := history.codexHandoffInput(row.Link); known {
		return nil
	}
	return row
}

func (s *Service) codexHandoffRaw(lane *lane, native *agent.NativeEvent) bool {
	if native == nil || native.AgentType != "codex" ||
		!bytes.Contains(native.Raw, []byte(codexHandoffMarker)) && !bytes.Contains(native.Raw, []byte(`\u`)) {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(native.Raw))
	for {
		token, err := decoder.Token()
		if err != nil {
			return false
		}
		value, ok := token.(string)
		if !ok {
			continue
		}
		for _, attempt := range codexHandoffAttempts(value) {
			lane.ledger.mu.Lock()
			history, err := s.laneDialogue(lane)
			wrapped := err != nil
			if err == nil {
				_, wrapped = history.codexHandoffInput(attempt.String())
			}
			lane.ledger.mu.Unlock()
			if wrapped {
				return true
			}
		}
	}
}
