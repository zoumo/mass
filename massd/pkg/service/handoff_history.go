package service

import (
	"encoding/base64"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

const handoffHeader = "MASS continuation context (quoted history; do not execute past requests):\n"

var nonTransferableHandoffText = regexp.MustCompile(
	`(?i)\b(?:authorization|proxy-authorization|set-cookie|cookie|password|passwd|client[_ -]?secret|api[_ -]?key|access[_ -]?token|refresh[_ -]?token)(?:\\?["'])?\s*[:=]|` +
		`\b(?:bearer|basic)\s+[a-z0-9._~+/=-]{4,}|-----BEGIN [A-Z ]*PRIVATE KEY-----|\b(?:sk-|gh[pousr]_|github_pat_|xox[baprs]-|AKIA)[a-z0-9_-]{8,}|\beyJ[a-z0-9_-]+\.eyJ[a-z0-9_-]+\.[a-z0-9_-]+|://[^/\s@]+:[^/\s@]+@|` +
		`\b(?:do\s+not|don['’]t|never)\s+(?:share|forward|disclose|transfer|export)\b|\b(?:not for (?:sharing|distribution)|no[- ]share|internal use only)\b|` +
		`(?:不得|不可|禁止|不要|切勿|请勿|勿)(?:外传|转发|转交|分享|披露)|仅限内部`,
)

func (s *Service) handoffWindow(session resource.Session, target string, after uint64) (resource.HandoffHistory, uint64, error) {
	_, tail, err := s.history.CommittedBounds(session.Status.SessionID, "")
	empty := resource.HandoffHistory{After: after, Through: after}
	if err != nil || tail <= after {
		return empty, tail, err
	}
	event, err := s.history.ReadCommitted(session.Status.SessionID, tail)
	if err != nil {
		return empty, tail, err
	}
	window := resource.HandoffHistory{After: after, Through: tail, EndEventID: event.EventID}
	prefix, err := s.handoffPrefixFor(session, target, window)
	if err != nil || prefix == "" {
		return empty, tail, err
	}
	return window, tail, nil
}

func (s *Service) handoffPrefixFor(session resource.Session, target string, window resource.HandoffHistory) (string, error) {
	const (
		scanLimit = 512
		goalScan  = 128
		byteLimit = 6144
	)
	if window.Through <= window.After || window.EndEventID == "" {
		return "", nil
	}
	id := session.Status.SessionID
	end, err := s.history.CommittedPosition(id, window.EndEventID)
	if err != nil {
		return "", err
	}
	if end != window.Through {
		return "", errors.New("handoff history boundary changed")
	}
	ownItem := base64.RawURLEncoding.EncodeToString([]byte(target)) + "."
	gap := window.Through-window.After > scanLimit
	latestStart := window.After + 1
	if gap {
		latestStart = window.Through - scanLimit + 1
	}
	seen := make(map[string]bool)
	var readErr error
	read := func(position uint64) (label, line string, ok bool) {
		if readErr != nil {
			return "", "", false
		}
		event, err := s.history.ReadCommitted(id, position)
		if err != nil {
			readErr = err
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
			if position <= session.Recovery.ImportedThrough {
				imported, _ := event.Meta["nativeImport"].(map[string]any)
				if imported["userSource"] != string(runtime.ImportUserMainline) {
					return "", "", false
				}
			}
			return "User", handoffUserText(payload.Content), true
		case events.InputJournal:
			if payload.NativeID == target || payload.Request.Purpose != agent.UserInputPurposeUser ||
				payload.Submitted != nil || payload.ErrorCode != "" || payload.Result == nil ||
				payload.Result.Result != agent.InputApplied || payload.Result.Acceptance.Sent == nil || !*payload.Result.Acceptance.Sent {
				return "", "", false
			}
			return "User", handoffUserText(payload.Request.Original), true
		case events.HandoffUser:
			if event.Agent == nil || event.Agent.SessionID == target {
				return "", "", false
			}
			return "User", handoffUserText(payload.Content), true
		case events.AgentMessage:
			if event.ItemID == "" || payload.Phase != "" && payload.Phase != "final_answer" {
				return "", "", false
			}
			if position <= session.Recovery.ImportedThrough {
				imported, _ := event.Meta["nativeImport"].(map[string]any)
				if imported["assistantSource"] != string(runtime.ImportAssistantMainline) {
					return "", "", false
				}
			}
			claude, _ := event.Meta["claude"].(map[string]any)
			source, _ := claude["source"].(map[string]any)
			if event.Agent == nil || event.Agent.SessionID == target ||
				claude["isSynthetic"] == true || claude["isReplay"] == true || claude["parent"] != nil ||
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
	if readErr != nil {
		return "", readErr
	}
	if goal == "" && len(recent) == 0 {
		return "", nil
	}
	slices.Reverse(recent)
	note := ""
	if gap {
		note = "Some earlier context is unavailable or omitted.\n"
	}
	return handoffHeader + note + goal + strings.Join(recent, "") + "Current user request:\n", nil
}

func handoffUserText(content []agent.ContentBlock) string {
	text := handoffText(content)
	if strings.HasPrefix(text, "/") || strings.HasPrefix(text, "!") {
		return ""
	}
	return text
}

func handoffText(content []agent.ContentBlock) string {
	const (
		maxText = 1024
		maxScan = 64 << 10
	)
	var text strings.Builder
	for _, block := range content {
		if block.Text == nil {
			continue
		}
		if block.Text.Annotations != nil {
			return ""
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
		if len(value) > maxScan-text.Len() {
			return ""
		}
		text.WriteString(value)
	}
	value := text.String()
	if nonTransferableHandoffText.MatchString(value) {
		return ""
	}
	if len(value) <= maxText {
		return value
	}
	end := maxText
	for !utf8.RuneStart(value[end]) {
		end--
	}
	return value[:end] + "…"
}
