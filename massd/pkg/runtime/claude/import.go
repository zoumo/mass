package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/zoumo/agent-sdk-go/agent"
	native "github.com/zoumo/agent-sdk-go/client/claude"

	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/agentrelay"
)

func (core *effortCatalogCore) ReadImportHistory(ctx context.Context, id string, spec runtime.SessionSpec) (runtime.ImportHistory, error) {
	var result runtime.ImportHistory
	cwd, err := agentrelay.ResolveLocalCwd(spec.Cwd)
	if err != nil {
		return result, err
	}
	if core.importLaunchDir != "" {
		launch, err := agentrelay.ResolveLocalCwd(core.importLaunchDir)
		if err != nil || launch != cwd || launch != core.modelProbe.WorkDir {
			return result, runtime.ImportSourceChanged()
		}
	}
	configDir := core.importConfigDir
	if configDir == "" {
		if core.importHome == "" {
			return result, runtime.ImportSourceChanged()
		}
		configDir = filepath.Join(core.importHome, ".claude")
	}
	if !filepath.IsAbs(configDir) {
		configDir = filepath.Join(cwd, configDir)
	}
	scope := native.SessionQueryScope{ConfigDir: filepath.Clean(configDir), ProjectDir: cwd}
	metadata, err := native.GetSessionInfo(ctx, id, native.SessionInfoOptions{Scope: scope})
	if err != nil {
		return result, claudeImportError(err)
	}
	info := metadata.Info
	if info == nil || info.SessionID != id || metadata.Coverage.Status != "complete" ||
		metadata.Coverage.ConfigDir != scope.ConfigDir || metadata.Coverage.ProjectDir != cwd ||
		info.Cwd != nil && !sameImportDirectory(*info.Cwd, cwd) {
		return result, runtime.ImportSourceChanged()
	}
	before, err := os.Lstat(info.Path)
	if err != nil || !before.Mode().IsRegular() || before.Size() != info.FileSize || !before.ModTime().Equal(info.LastModified) {
		return result, runtime.ImportSourceChanged()
	}
	options := native.SessionMessagesOptions{
		Scope: scope, MaxMessages: runtime.ImportRecordLimit + 1,
		Limit: runtime.ImportRecordLimit + 1, MaxBytes: runtime.ImportByteLimit,
	}
	first, err := native.GetSessionMessages(ctx, id, options)
	if err != nil {
		return result, claudeImportError(err)
	}
	if len(first.Messages) > runtime.ImportRecordLimit {
		return result, runtime.Exhausted("import_native_history_limit")
	}
	coverage := first.Coverage
	if coverage.Status != "complete" || coverage.SessionID != id || coverage.ConfigDir != scope.ConfigDir ||
		coverage.ProjectDir != cwd || coverage.Path != info.Path {
		return result, runtime.ImportSourceChanged()
	}
	second, err := native.GetSessionMessages(ctx, id, options)
	if err != nil {
		return result, claudeImportError(err)
	}
	after, err := os.Lstat(info.Path)
	if err != nil || !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) ||
		!sameImportDirectory(spec.Cwd, cwd) || second.Coverage != coverage ||
		!slices.EqualFunc(first.Messages, second.Messages, func(left, right native.SessionMessage) bool { return bytes.Equal(left.Raw, right.Raw) }) {
		return result, runtime.ImportSourceChanged()
	}
	result.LocalCwd = cwd
	tools := make(map[string]importTool)
	for _, message := range first.Messages {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if message.SessionID != id || message.UUID == "" {
			return result, runtime.ImportSourceChanged()
		}
		facts, err := claudeImportFacts(message, cwd, tools)
		if err != nil {
			return result, err
		}
		if len(result.Facts)+len(facts) > 3*runtime.ImportRecordLimit {
			return result, runtime.Exhausted("import_fact_limit")
		}
		result.Facts = append(result.Facts, facts...)
	}
	return result, nil
}

func sameImportDirectory(path, cwd string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	resolved, err := agentrelay.ResolveLocalCwd(path)
	return err == nil && resolved == cwd
}

func claudeImportError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if query, ok := errors.AsType[*native.SessionQueryError](err); ok {
		switch query.Kind {
		case "missing":
			return runtime.ImportMissing()
		case "resource-limit":
			return runtime.Exhausted("import_native_history_limit")
		case "invalid-input":
			return runtime.InvalidArgument("invalid Claude import identity")
		case "changed", "corrupt", "ambiguous", "unsupported":
			return runtime.ImportSourceChanged()
		}
	}
	return errors.Join(runtime.Unavailable("import_native_read_failed"), err)
}

type importBlock struct {
	Type      string          `json:"type"`
	Text      *string         `json:"text"`
	Thinking  *string         `json:"thinking"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

type importTool struct {
	call      agent.ToolCallPayload
	completed bool
}

func claudeImportFacts(message native.SessionMessage, cwd string, tools map[string]importTool) ([]runtime.ImportFact, error) {
	var envelope struct {
		Cwd         *string `json:"cwd"`
		AgentID     string  `json:"agentId"`
		AgentSnake  string  `json:"agent_id"`
		ParentTool  string  `json:"parent_tool_use_id"`
		SourceTool  string  `json:"sourceToolAssistantUUID"`
		TeamName    string  `json:"teamName"`
		Sidechain   bool    `json:"isSidechain"`
		Synthetic   bool    `json:"isSynthetic"`
		Meta        bool    `json:"isMeta"`
		Compact     bool    `json:"isCompactSummary"`
		Replay      bool    `json:"isReplay"`
		Aborted     bool    `json:"aborted"`
		UserMessage string  `json:"user_message_uuid"`
		Origin      struct {
			Kind string `json:"kind"`
		} `json:"origin"`
	}
	if json.Unmarshal(message.Raw, &envelope) != nil ||
		envelope.Cwd != nil && !sameImportDirectory(*envelope.Cwd, cwd) ||
		envelope.AgentID != "" && envelope.AgentSnake != "" && envelope.AgentID != envelope.AgentSnake ||
		envelope.Aborted {
		return nil, runtime.ImportSourceChanged()
	}
	var content struct {
		Role   string          `json:"role"`
		Blocks json.RawMessage `json:"content"`
	}
	if json.Unmarshal(message.Message, &content) != nil || content.Role != message.Type ||
		(content.Role != "user" && content.Role != "assistant") {
		return nil, runtime.ImportSourceChanged()
	}
	var blocks []importBlock
	var text *string
	if json.Unmarshal(content.Blocks, &text) == nil && text != nil {
		blocks = []importBlock{{Type: "text", Text: text}}
	} else if json.Unmarshal(content.Blocks, &blocks) != nil || blocks == nil {
		return nil, runtime.ImportSourceChanged()
	}
	base := runtime.ImportFact{RecordID: message.UUID}
	subtask := envelope.Sidechain || envelope.AgentID != "" || envelope.AgentSnake != "" ||
		envelope.ParentTool != "" || envelope.SourceTool != "" || envelope.TeamName != ""
	if content.Role == "assistant" {
		switch {
		case envelope.Synthetic || envelope.Meta || envelope.Compact:
			base.AssistantSource = runtime.ImportAssistantSynthetic
		case subtask:
			base.AssistantSource = runtime.ImportAssistantSubtask
		case envelope.Cwd == nil || envelope.Replay || envelope.Origin.Kind != "":
			base.AssistantSource = runtime.ImportAssistantUnverified
		default:
			base.AssistantSource = runtime.ImportAssistantMainline
		}
	}
	if message.ParentUUID != nil {
		base.ParentID = *message.ParentUUID
	}
	if message.Timestamp != nil {
		at, err := time.Parse(time.RFC3339Nano, *message.Timestamp)
		if err != nil || at.IsZero() {
			return nil, runtime.ImportSourceChanged()
		}
		base.Time = at
	}
	var facts []runtime.ImportFact
	var user []agent.ContentBlock
	userPosition := -1
	hasToolResult := false
	for index, block := range blocks {
		fact := base
		fact.Ordinal = index
		switch block.Type {
		case "text":
			if block.Text == nil {
				return nil, runtime.ImportSourceChanged()
			}
			value := agent.ContentBlock{Text: &agent.ContentBlockText{Text: *block.Text}}
			if content.Role == "user" {
				if userPosition == -1 {
					userPosition = len(facts)
					facts = append(facts, fact)
				}
				user = append(user, value)
				continue
			}
			fact.Payload = agent.AgentMessage{MessageID: message.UUID, Content: []agent.ContentBlock{value}}
		case "thinking", "redacted_thinking":
			if content.Role != "assistant" {
				return nil, runtime.ImportSourceChanged()
			}
			if block.Type == "redacted_thinking" || block.Thinking == nil {
				continue
			}
			fact.Payload = agent.AgentThinking{MessageID: message.UUID, Content: []agent.ContentBlock{{Text: &agent.ContentBlockText{Text: *block.Thinking}}}}
		case "tool_use":
			if _, seen := tools[block.ID]; content.Role != "assistant" || block.ID == "" || block.Name == "" || block.Input == nil || seen {
				return nil, runtime.ImportSourceChanged()
			}
			kind, provider := agent.ToolKindOther, agent.ToolProviderAgent
			if block.Name == "Bash" {
				kind = agent.ToolKindExecute
			}
			if name, ok := strings.CutPrefix(block.Name, "mcp__"); ok {
				if server, _, ok := strings.Cut(name, "__"); ok && server != "" {
					provider = agent.ToolProvider("mcp:" + server)
				}
			}
			call := agent.ToolCallPayload{ToolCallID: block.ID, Kind: kind, ToolName: block.Name, Provider: provider, RawInput: block.Input}
			tools[block.ID] = importTool{call: call}
			fact.Payload = call
		case "tool_result":
			tool, ok := tools[block.ToolUseID]
			if content.Role != "user" || !ok || tool.completed {
				return nil, runtime.ImportSourceChanged()
			}
			hasToolResult = true
			tool.completed = true
			tools[block.ToolUseID] = tool
			call := tool.call
			status := "completed"
			if block.IsError {
				status = "failed"
			}
			result := agent.ToolResultPayload{ToolCallID: call.ToolCallID, Kind: call.Kind, ToolName: call.ToolName, Provider: call.Provider, Status: status}
			if block.Content != nil {
				result.RawOutput = new(any(block.Content))
			}
			fact.Payload = result
		default:
			return nil, runtime.ImportContentUnsupported()
		}
		facts = append(facts, fact)
	}
	if userPosition != -1 {
		fact := &facts[userPosition]
		fact.Payload = agent.UserMessage{MessageID: message.UUID, Content: user}
		switch {
		case envelope.Replay:
			fact.UserSource = runtime.ImportUserReplay
		case envelope.Compact:
			fact.UserSource = runtime.ImportUserSummary
		case envelope.Synthetic || envelope.Meta || hasToolResult:
			fact.UserSource = runtime.ImportUserInternal
		case subtask:
			fact.UserSource = runtime.ImportUserSubtask
		case envelope.Origin.Kind == "human":
			fact.UserSource = runtime.ImportUserMainline
		}
		origin := envelope.Origin.Kind
		if origin == "human" && fact.UserSource != runtime.ImportUserMainline {
			origin = ""
		}
		meta := map[string]any{
			"uuid": message.UUID, "originKind": origin, "isToolResult": hasToolResult,
			"isSynthetic": envelope.Synthetic, "userMessageUuid": envelope.UserMessage, "parentToolUseId": envelope.ParentTool,
		}
		if envelope.AgentID == "" {
			envelope.AgentID = envelope.AgentSnake
		}
		meta["agentId"] = envelope.AgentID
		for _, block := range user {
			text := strings.TrimSpace(block.Text.Text)
			meta["isInterrupt"] = meta["isInterrupt"] == true || agent.IsClaudeInterruptPlaceholder(text)
			meta["isCommandReplay"] = meta["isCommandReplay"] == true || strings.HasPrefix(text, "<local-command-") || strings.HasPrefix(text, "<command-name>")
		}
		fact.Meta = map[string]any{"claude": meta}
	}
	return facts, nil
}
