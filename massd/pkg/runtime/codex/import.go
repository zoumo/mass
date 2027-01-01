package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/zoumo/agent-sdk-go/agent"
	agentcodex "github.com/zoumo/agent-sdk-go/agent/codex"
	"github.com/zoumo/agent-sdk-go/client/codex"
	native "github.com/zoumo/agent-sdk-go/client/codex/types"

	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/agentrelay"
)

type importCore struct {
	*agentrelay.Core
	provider *agentcodex.Core
	local    bool
}

func (core *importCore) ReadImportHistory(ctx context.Context, id string, spec runtime.SessionSpec) (runtime.ImportHistory, error) {
	var result runtime.ImportHistory
	cwd := spec.Cwd
	if core.local {
		var err error
		cwd, err = agentrelay.ResolveLocalCwd(cwd)
		if err != nil {
			return result, err
		}
		result.LocalCwd = cwd
	}
	client, err := core.provider.NativeClient()
	if err != nil {
		return result, runtime.Unavailable("import_native_read_unavailable")
	}
	baseline, err := client.ReadThread(ctx, native.ThreadReadParams{ThreadID: id, IncludeTurns: native.Some(false)})
	if err != nil {
		return result, codexImportError(err)
	}
	thread := baseline.Thread
	home := client.ServerInfo().CodexHome
	if !verifiedImportThread(thread, id, cwd, home) {
		return result, runtime.ImportSourceChanged()
	}
	first, err := readImportItems(ctx, client, thread)
	if err != nil {
		return result, err
	}
	second, err := readImportItems(ctx, client, thread)
	if err != nil {
		return result, err
	}
	final, err := client.ReadThread(ctx, native.ThreadReadParams{ThreadID: id, IncludeTurns: native.Some(false)})
	if err != nil {
		return result, codexImportError(err)
	}
	if !reflect.DeepEqual(thread, final.Thread) || !reflect.DeepEqual(first, second) || home != client.ServerInfo().CodexHome {
		return result, runtime.ImportSourceChanged()
	}
	if core.local {
		current, err := agentrelay.ResolveLocalCwd(spec.Cwd)
		if err != nil || current != cwd {
			return result, runtime.ImportSourceChanged()
		}
	}
	for _, entry := range first {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		facts, err := codexImportFacts(entry, thread.HistoryMode.ValueOr(""))
		if err != nil {
			return result, err
		}
		result.Facts = append(result.Facts, facts...)
	}
	return result, nil
}

func codexImportError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if rpc, ok := errors.AsType[*codex.RPCError](err); ok && rpc.Code == -32600 && rpc.Message == "thread not found" {
		return runtime.ImportMissing()
	}
	return errors.Join(runtime.Unavailable("import_native_read_failed"), err)
}

func verifiedImportThread(thread native.Thread, id, cwd, home string) bool {
	if thread.ID != id || thread.SessionID == "" || thread.Cwd != cwd || thread.Ephemeral ||
		thread.CreatedAt <= 0 || thread.ModelProvider == "" || !filepath.IsAbs(home) ||
		thread.Source.Value == nil || *thread.Source.Value == native.SessionSourceValueUnknown ||
		thread.ParentThreadID.ValueOr("") != "" || thread.AttachedToThreadID.ValueOr("") != "" ||
		(thread.Status.Idle == nil && thread.Status.NotLoaded == nil) {
		return false
	}
	if path, ok := thread.Path.Get(); ok {
		rel, err := filepath.Rel(home, path)
		return err == nil && filepath.IsAbs(path) && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	return true
}

func readImportItems(ctx context.Context, client *codex.Client, thread native.Thread) ([]native.ThreadItemEntry, error) {
	var items []native.ThreadItemEntry
	var size int
	add := func(entries []native.ThreadItemEntry) error {
		data, err := json.Marshal(entries)
		if err != nil {
			return err
		}
		size += len(data)
		if len(items)+len(entries) > runtime.ImportRecordLimit || size > runtime.ImportByteLimit {
			return runtime.Exhausted("import_native_history_limit")
		}
		items = append(items, entries...)
		return nil
	}
	switch thread.HistoryMode.ValueOr("") {
	case native.ThreadHistoryModePaginated:
		params := native.ThreadItemsListParams{ThreadID: thread.ID, Limit: native.Some(uint32(100)), SortDirection: native.Some(native.SortDirectionAsc)}
		seen := make(map[string]bool)
		for range runtime.ImportRecordLimit {
			page, err := client.ListThreadItems(ctx, params)
			if err != nil {
				return nil, codexImportError(err)
			}
			if page.Data == nil || !page.NextCursor.IsSet() {
				return nil, runtime.ImportSourceChanged()
			}
			if err := add(page.Data); err != nil {
				return nil, err
			}
			cursor, more := page.NextCursor.Get()
			if !more {
				return items, nil
			}
			if cursor == "" || seen[cursor] || len(page.Data) == 0 {
				return nil, runtime.ImportSourceChanged()
			}
			seen[cursor] = true
			params.Cursor = native.Some(native.ThreadItemsListCursor{Value: &cursor})
		}
		return nil, runtime.Exhausted("import_native_history_pages")
	case "", native.ThreadHistoryModeLegacy:
		response, err := client.ReadThread(ctx, native.ThreadReadParams{ThreadID: thread.ID, IncludeTurns: native.Some(true)})
		if err != nil {
			return nil, codexImportError(err)
		}
		full := response.Thread
		turns := full.Turns
		full.Turns, thread.Turns = nil, nil
		if turns == nil || !reflect.DeepEqual(thread, full) {
			return nil, runtime.ImportSourceChanged()
		}
		if len(turns) > runtime.ImportRecordLimit {
			return nil, runtime.Exhausted("import_native_history_limit")
		}
		for _, turn := range turns {
			if turn.ID == "" || turn.Items == nil || turn.ItemsView.ValueOr(native.TurnItemsViewFull) != native.TurnItemsViewFull {
				return nil, runtime.ImportSourceChanged()
			}
			entries := make([]native.ThreadItemEntry, 0, len(turn.Items))
			for _, item := range turn.Items {
				entries = append(entries, native.ThreadItemEntry{Item: item, TurnID: turn.ID})
			}
			if err := add(entries); err != nil {
				return nil, err
			}
		}
		return items, nil
	default:
		return nil, runtime.ImportContentUnsupported()
	}
}

func codexImportFacts(entry native.ThreadItemEntry, mode native.ThreadHistoryMode) ([]runtime.ImportFact, error) {
	if entry.TurnID == "" || entry.OutputDeferred.ValueOr(false) {
		return nil, runtime.ImportSourceChanged()
	}
	fact := runtime.ImportFact{ParentID: entry.TurnID}
	if ms, ok := entry.CompletedAtMs.Get(); ok {
		fact.Time = time.UnixMilli(ms).UTC()
	} else if ms, ok := entry.StartedAtMs.Get(); ok {
		fact.Time = time.UnixMilli(ms).UTC()
	}
	item := entry.Item
	switch {
	case item.UserMessage != nil:
		message := item.UserMessage
		content := make([]agent.ContentBlock, 0, len(message.Content))
		for _, input := range message.Content {
			if input.Text == nil {
				return nil, runtime.ImportContentUnsupported()
			}
			content = append(content, importText(input.Text.Text))
		}
		if len(content) == 0 {
			return nil, runtime.ImportSourceChanged()
		}
		fact.RecordID = message.ID
		fact.Meta = map[string]any{"codex": map[string]any{
			"turnId": entry.TurnID, "itemId": message.ID, "historyMode": string(mode), "clientId": message.ClientID.ValueOr(""),
		}}
		fact.Payload = agent.UserMessage{MessageID: message.ID, Content: content}
	case item.AgentMessage != nil:
		message := item.AgentMessage
		fact.RecordID = message.ID
		fact.AssistantSource = runtime.ImportAssistantMainline
		fact.Payload = agent.AgentMessage{MessageID: message.ID, Content: []agent.ContentBlock{importText(message.Text)}, Phase: string(message.Phase.ValueOr(""))}
	case item.Reasoning != nil:
		reasoning := item.Reasoning
		fact.RecordID = reasoning.ID
		parts := reasoning.Content.ValueOr(reasoning.Summary.ValueOr(nil))
		fact.Payload = agent.AgentThinking{MessageID: reasoning.ID, Content: []agent.ContentBlock{importText(strings.Join(parts, "\n"))}}
	case item.CommandExecution != nil:
		tool := item.CommandExecution
		call := agent.ToolCallPayload{
			ToolCallID: tool.ID, Kind: agent.ToolKindExecute, ToolName: "commandExecution", Provider: agent.ToolProviderAgent,
			RawInput: tool.Command, Status: string(tool.Status),
		}
		if code, ok := tool.ExitCode.Get(); ok {
			call.ExitCode = &code
		}
		if duration, ok := tool.DurationMs.Get(); ok {
			call.DurationMs = new(float64(duration))
		}
		return codexImportTool(fact, call, tool.AggregatedOutput, tool.UnknownFields["truncated"]), nil
	case item.MCPToolCall != nil:
		tool := item.MCPToolCall
		call := agent.ToolCallPayload{
			ToolCallID: tool.ID, Kind: agent.ToolKindOther, ToolName: tool.Tool, Provider: agent.ToolProvider("mcp:" + tool.Server),
			RawInput: tool.Arguments, Status: string(tool.Status),
		}
		if failure, ok := tool.Error.Get(); ok {
			return codexImportTool(fact, call, native.Some(failure), tool.UnknownFields["truncated"]), nil
		}
		return codexImportTool(fact, call, tool.Result, tool.UnknownFields["truncated"]), nil
	case item.DynamicToolCall != nil:
		tool := item.DynamicToolCall
		call := agent.ToolCallPayload{
			ToolCallID: tool.ID, Kind: agent.ToolKindOther, ToolName: tool.Tool, Provider: agent.ToolProviderDynamic,
			RawInput: tool.Arguments, Status: string(tool.Status),
		}
		return codexImportTool(fact, call, tool.ContentItems, tool.UnknownFields["truncated"]), nil
	case item.ContextCompaction != nil:
		return nil, nil
	default:
		return nil, runtime.ImportContentUnsupported()
	}
	return []runtime.ImportFact{fact}, nil
}

func codexImportTool[Output any](fact runtime.ImportFact, call agent.ToolCallPayload, output native.Optional[Output], truncated json.RawMessage) []runtime.ImportFact {
	call.Output = &agent.ToolOutput{Availability: "unavailable", Completeness: "unknown"}
	if bytes.Equal(bytes.TrimSpace(truncated), []byte("true")) {
		call.Output.Completeness = "truncated"
	}
	fact.RecordID = call.ToolCallID
	if !output.IsSet() {
		fact.Payload = call
		return []runtime.ImportFact{fact}
	}
	var rawOutput any
	if value, ok := output.Get(); ok {
		rawOutput = value
	}
	call.Output.Availability = "provided"
	fact.Payload = call
	result := fact
	result.Payload = agent.ToolResultPayload{
		ToolCallID: call.ToolCallID, Kind: call.Kind, ToolName: call.ToolName, Provider: call.Provider,
		Status: call.Status, RawOutput: &rawOutput, ExitCode: call.ExitCode, DurationMs: call.DurationMs, Output: call.Output,
	}
	return []runtime.ImportFact{fact, result}
}

func importText(text string) agent.ContentBlock {
	return agent.ContentBlock{Text: &agent.ContentBlockText{Text: text}}
}
