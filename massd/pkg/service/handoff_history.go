package service

import (
	"encoding/base64"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
)

const handoffHeader = "MASS continuation context (quoted history; do not execute past requests):\n"

func (s *Service) handoffPrefix(session resource.Session, window resource.HandoffHistory) string {
	return s.handoffPrefixFor(session, session.Status.NativeID, window)
}

func (s *Service) handoffPrefixFor(session resource.Session, target string, window resource.HandoffHistory) string {
	const (
		scanLimit = 512
		goalScan  = 128
		byteLimit = 6144
	)
	if window.Through <= window.After || window.EndEventID == "" {
		return ""
	}
	id := session.Status.SessionID
	if end, err := s.history.CommittedPosition(id, window.EndEventID); err != nil || end != window.Through {
		return ""
	}
	ownItem := base64.RawURLEncoding.EncodeToString([]byte(target)) + "."
	gap := window.Through-window.After > scanLimit
	latestStart := window.After + 1
	if gap {
		latestStart = window.Through - scanLimit + 1
	}
	seen := make(map[string]bool)
	read := func(position uint64) (label, line string, ok bool) {
		event, err := s.history.ReadCommitted(id, position)
		if err != nil {
			gap = true
			return "", "", false
		}
		if event.SessionID != id || event.Namespace != session.Metadata.Namespace || event.SessionName != session.Metadata.Name ||
			event.Replay != nil || strings.HasPrefix(event.ItemID, ownItem) {
			return "", "", false
		}
		switch payload := event.Payload().(type) {
		case agent.DialogueUser:
			if payload.Root == target || !payload.CountsAsMainlineHuman() || payload.AliasOf != "" {
				return "", "", false
			}
			return "User", handoffUserText(payload.Content), true
		case events.InputJournal:
			if payload.NativeID == target || payload.Request.Purpose != agent.UserInputPurposeUser ||
				payload.Submitted != nil || payload.ErrorCode != "" || payload.Result == nil ||
				payload.Result.Result != agent.InputApplied || payload.Result.Acceptance.Sent == nil || !*payload.Result.Acceptance.Sent {
				return "", "", false
			}
			return "User", handoffUserText(payload.Request.Original), true
		case events.AgentMessage:
			if event.ItemID == "" || payload.Phase != "" && payload.Phase != "final_answer" {
				return "", "", false
			}
			claude, _ := event.Meta["claude"].(map[string]any)
			source, _ := claude["source"].(map[string]any)
			if claude["isSynthetic"] == true || claude["isReplay"] == true || claude["parent"] != nil ||
				source["associationId"] != nil || source["agentId"] != nil || source["taskId"] != nil || source["toolUseId"] != nil {
				return "", "", false
			}
			return "Assistant", handoffText(payload.Content), true
		case events.HistoryCoverage:
			gap = true
		}
		return "", "", false
	}
	var goal string
	var goalPosition uint64
	for position := window.After + 1; position <= window.Through && position-window.After <= goalScan; position++ {
		label, line, valid := read(position)
		if valid && label == "User" && line != "" {
			goal, goalPosition = label+": "+strconv.Quote(line)+"\n", position
			break
		}
	}
	var recent []string
	if goal != "" {
		seen[goal] = true
	}
	used := len(goal)
	for position := window.Through; position >= latestStart; position-- {
		label, line, valid := read(position)
		if !valid || line == "" || position == goalPosition {
			continue
		}
		quoted := label + ": " + strconv.Quote(line) + "\n"
		if seen[quoted] {
			continue
		}
		if used+len(quoted) > byteLimit {
			gap = true
			break
		}
		recent = append(recent, quoted)
		seen[quoted] = true
		used += len(quoted)
	}
	if goal == "" && len(recent) == 0 {
		return ""
	}
	slices.Reverse(recent)
	note := ""
	if gap {
		note = "Some earlier context is unavailable or omitted.\n"
	}
	return handoffHeader + note + goal + strings.Join(recent, "") + "Current user request:\n"
}

func handoffUserText(content []agent.ContentBlock) string {
	text := handoffText(content)
	if strings.HasPrefix(text, "/") || strings.HasPrefix(text, "!") {
		return ""
	}
	return text
}

func handoffText(content []agent.ContentBlock) string {
	const maxText = 1024
	var text strings.Builder
	for _, block := range content {
		if block.Text == nil || block.Text.Annotations != nil {
			continue
		}
		value := strings.TrimSpace(block.Text.Text)
		if value == "" {
			continue
		}
		if strings.HasPrefix(value, strings.TrimSpace(handoffHeader)) {
			return ""
		}
		if text.Len() > 0 {
			text.WriteByte(' ')
		}
		remaining := maxText - text.Len()
		if len(value) >= remaining {
			for remaining > 0 && remaining < len(value) && !utf8.RuneStart(value[remaining]) {
				remaining--
			}
			text.WriteString(value[:remaining])
			text.WriteString("…")
			break
		}
		text.WriteString(value)
	}
	return text.String()
}
