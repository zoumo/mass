package recordingtest

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	strictpeer "github.com/zoumo/mass/superagent/integration/testsupport/testpeer/replay"
)

type claudeBehaviorCapture struct {
	requestCWD, responseCWD, initCWD string
	claimID                          string
	userUUIDs                        []string
}

func (c *claudeBehaviorCapture) observe(t *testing.T, direction string, raw json.RawMessage, project string) {
	t.Helper()
	var frame claudeCaptureFrame
	require.NoError(t, json.Unmarshal(append(append([]byte(`{"wire":`), raw...), '}'), &frame))
	wire := frame.Wire
	switch {
	case direction == "c2s" && wire.Type == "control_request" && wire.Request.Subtype == "claim_session":
		require.Empty(t, c.claimID)
		require.NotEmpty(t, wire.RequestID)
		require.True(t, sameNativePath(wire.Request.CWD, project))
		c.claimID, c.requestCWD = wire.RequestID, wire.Request.CWD
	case direction == "s2c" && wire.Type == "control_response" && c.claimID != "" && wire.Response.RequestID == c.claimID:
		require.Equal(t, "success", wire.Response.Subtype)
		require.True(t, sameNativePath(wire.Response.Result.CWD, project))
		c.responseCWD = wire.Response.Result.CWD
	case direction == "s2c" && wire.Type == "system" && wire.Subtype == "init":
		require.True(t, sameNativePath(wire.CWD, project))
		c.initCWD = wire.CWD
	case direction == "c2s" && wire.Type == "user":
		var id string
		require.NoError(t, json.Unmarshal(wire.UUID, &id))
		require.True(t, strictpeer.ValidClaudeUserUUID(id))
		require.NotContains(t, c.userUUIDs, id)
		c.userUUIDs = append(c.userUUIDs, id)
	}
}

func installBehaviorClaudeHistory(t *testing.T, file, config, capturedProject, project, id string) {
	t.Helper()
	require.Equal(t, filepath.Base(id), id)
	require.NotContains(t, []string{"", ".", ".."}, id)
	input, err := os.ReadFile(file)
	require.NoError(t, err)
	key := regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(project, "-")
	target := filepath.Join(config, "projects", key, id+".jsonl")
	require.NoError(t, makePrivateDir(filepath.Dir(target)))
	lines := bytes.Split(input, []byte{'\n'})
	for i, line := range lines {
		if len(line) == 0 {
			continue
		}
		var record map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(line, &record))
		if cwd := record["cwd"]; len(cwd) != 0 {
			var original string
			require.NoError(t, json.Unmarshal(cwd, &original))
			require.True(t, sameNativePath(capturedProject, original), "saved transcript record %d has a different cwd", i)
			record["cwd"], err = json.Marshal(project)
			require.NoError(t, err)
			lines[i], err = json.Marshal(record)
			require.NoError(t, err)
		}
	}
	require.NoError(t, os.WriteFile(target, bytes.Join(lines, []byte{'\n'}), 0o600))
}

func verifyBehaviorNative(t *testing.T, material, startupPath string, index behaviorExport, phase string) {
	t.Helper()
	plan := index.Plan
	if plan.Case == cancelCommandKey {
		verifyNativeCommandCancellation(t, material, index)
	}
	if plan.Provider == "codex" && plan.Case == allowCommandKey {
		verifyNativeCommandApproval(t, material, index)
	}
	var startup map[string]string
	readJSON(t, startupPath, &startup)
	count := 0
	readEvidence := false
	claudeInitialized := false
	claudeResults := 0
	claudeInterrupted := false
	claudeInitRequests := 0
	var claudeSnapshot any
	var claudeMCPRequestID string
	var claudeMCPConfig map[string]any
	claudeMCPApplied := false
	var starts, resumes []map[string]any
	threadRequests := make(map[string]string)
	threadReplies := make(map[string]map[string]any)
	savedItemRequests := make(map[string]bool)
	var mcpStarted, mcpCompleted, mcpReplied bool
	var mcpTurn string
	var config nativeConfigTrace
	effort := claudeEffortTrace{requests: make(map[string]string)}
	readNativeProtocol(t, material, func(direction string, raw json.RawMessage) {
		if plan.OtherModel != "" || plan.OtherEffort != "" {
			var frame map[string]any
			require.NoError(t, json.Unmarshal(raw, &frame))
			if plan.observesClaudeEffort() {
				effort.observe(direction, frame)
			} else {
				config.observe(direction, frame, plan)
			}
		}
		if direction == "s2c" && plan.Provider == "claude" {
			var event struct {
				Type      string `json:"type"`
				Subtype   string `json:"subtype"`
				SessionID string `json:"session_id"`
				Model     string `json:"model"`
				Cwd       string `json:"cwd"`
				Response  struct {
					RequestID string `json:"request_id"`
					Subtype   string `json:"subtype"`
					Result    struct {
						MCPServersApplied bool `json:"mcp_servers_applied"`
					} `json:"response"`
				} `json:"response"`
			}
			require.NoError(t, json.Unmarshal(raw, &event))
			if claudeMCPRequestID != "" && event.Type == "control_response" && event.Response.RequestID == claudeMCPRequestID {
				claudeMCPApplied = event.Response.Subtype == "success" && event.Response.Result.MCPServersApplied
			}
			if event.Type == "result" {
				claudeResults++
			}
			if event.Type == "system" && event.Subtype == "init" {
				require.Equal(t, index.Facts.SessionID, event.SessionID)
				require.True(t, sameNativePath(plan.Project, event.Cwd))
				if plan.OtherModel == "" {
					require.Equal(t, plan.Model, event.Model)
				}
				claudeInitialized = true
			}
			return
		}
		var wire struct {
			ID        any            `json:"id"`
			Type      string         `json:"type"`
			Method    string         `json:"method"`
			Params    map[string]any `json:"params"`
			RequestID string         `json:"request_id"`
			Request   map[string]any `json:"request"`
			Result    map[string]any `json:"result"`
		}
		require.NoError(t, json.Unmarshal(raw, &wire))
		if direction == "s2c" && plan.Provider == "codex" {
			if request := threadRequests[nativeRequestID(wire.ID)]; request != "" {
				require.Equal(t, index.Facts.SessionID, object(wire.Result, "thread")["id"], "native %s identity", request)
				threadReplies[request] = wire.Result
			}
			if savedItemRequests[nativeRequestID(wire.ID)] {
				items, _ := wire.Result["data"].([]any)
				readEvidence = readEvidence || len(items) > 0
			}
			if plan.MCP != nil {
				item := object(wire.Params, "item")
				if item["type"] == "mcpToolCall" && item["id"] == index.Facts.ToolCallID {
					require.Equal(t, index.Facts.SessionID, wire.Params["threadId"])
					require.Equal(t, plan.MCP.Name, item["server"])
					require.Equal(t, behaviorToolName, item["tool"])
					require.Equal(t, behaviorToolArgument, object(item, "arguments")["value"])
					switch wire.Method {
					case "item/started":
						mcpTurn, _ = wire.Params["turnId"].(string)
						require.NotEmpty(t, mcpTurn)
						mcpStarted = true
					case "item/completed":
						require.True(t, mcpStarted)
						require.Equal(t, mcpTurn, wire.Params["turnId"])
						require.Equal(t, "completed", item["status"])
						result, err := json.Marshal(item["result"])
						require.NoError(t, err)
						require.Contains(t, string(result), plan.Marker)
						mcpCompleted = true
					}
				}
				if mcpCompleted && wire.Method == "item/completed" && wire.Params["threadId"] == index.Facts.SessionID &&
					wire.Params["turnId"] == mcpTurn && item["type"] == "agentMessage" {
					reply, _ := item["text"].(string)
					mcpReplied = mcpReplied || strings.Contains(reply, plan.Marker)
				}
			}
		}
		if direction != "c2s" {
			return
		}
		if plan.Provider == "claude" && wire.Request["subtype"] == "initialize" {
			claudeInitRequests++
			claudeSnapshot = wire.Request["systemPromptSnapshot"]
			if plan.MCP != nil {
				claudeMCPConfig = object(object(wire.Request, "mcpServers"), plan.MCP.Name)
				if claudeMCPConfig != nil {
					claudeMCPRequestID = wire.RequestID
				}
			}
		}
		switch wire.Method {
		case "thread/start":
			starts = append(starts, wire.Params)
			threadRequests[nativeRequestID(wire.ID)] = wire.Method
		case "thread/resume":
			resumes = append(resumes, wire.Params)
			threadRequests[nativeRequestID(wire.ID)] = wire.Method
		case "thread/read":
			if wire.Params["includeTurns"] == true {
				require.Equal(t, index.Facts.SessionID, wire.Params["threadId"])
				readEvidence = true
			}
		case "thread/turns/list":
			require.Equal(t, index.Facts.SessionID, wire.Params["threadId"])
			readEvidence = true
		case "thread/items/list":
			require.Equal(t, index.Facts.SessionID, wire.Params["threadId"])
			savedItemRequests[nativeRequestID(wire.ID)] = true
		case "turn/start", "turn/steer":
			count++
			require.Equal(t, index.Facts.SessionID, wire.Params["threadId"])
		}
		if wire.Type == "user" {
			if plan.Provider == "claude" && plan.Case == "conversation.append-during-execution" && count == 1 {
				require.Zero(t, claudeResults, "the second native input must arrive before the active turn result")
			}
			count++
		}
		if plan.Provider == "claude" && wire.Request["subtype"] == "interrupt" {
			require.Equal(t, 1, count, "Claude must interrupt the first input")
			require.Zero(t, claudeResults, "Claude must interrupt before the first result")
			claudeInterrupted = true
		}
	})
	want := index.Facts.Inputs
	switch phase {
	case "load":
		want = 0
	case "resume", "restore":
		want = 1
	case "open":
		if plan.Provider == "claude" && (plan.Case == "session.resume-with-context" || plan.Case == "config.replace-system-instruction-at-resume") {
			want = 1
		}
	}
	require.Equal(t, want, count, "native business inputs in %s", phase)
	if plan.observesClaudeEffort() {
		effort.assertChange(t, plan, index.Facts.SessionID)
	} else {
		config.assertChange(t, plan)
	}
	if plan.Provider == "claude" {
		if plan.Case == "session.interrupt-after-progress" {
			require.True(t, claudeInterrupted, "native Claude interrupt")
		}
		if want != 0 {
			require.True(t, claudeInitialized, "native Claude session identity in %s", phase)
		}
		if phase == "open" {
			require.Equal(t, plan.Model, startup["--model"])
		} else {
			require.Equal(t, index.Facts.SessionID, startup["--resume"])
		}
		if plan.Effort != "" && phase == "open" {
			require.Equal(t, plan.Effort, startup["--effort"])
		}
		if plan.Case == "config.append-system-instruction-at-open" || plan.Case == "config.replace-system-instruction-at-resume" {
			expected := firstInstructionReply
			if phase == "resume" {
				expected = resumeInstructionReply
			}
			require.Equal(t, behaviorInstruction(expected), startup["--append-system-prompt"])
		}
		if plan.Case == "config.replace-system-instruction-at-resume" {
			require.Equal(t, 1, claudeInitRequests)
			if phase == "resume" {
				require.Equal(t, "off", startup["--system-prompt-snapshot"])
				require.Equal(t, false, claudeSnapshot)
			} else {
				require.NotContains(t, startup, "--system-prompt-snapshot")
				require.Nil(t, claudeSnapshot)
			}
		}
		if plan.MCP != nil {
			if claudeMCPConfig == nil {
				// Historical captures recorded MCP declarations in the launcher evidence.
				require.Equal(t, string(plan.MCP.Type), startup["mcp.type"])
				require.Equal(t, plan.MCP.URL, startup["mcp.url"])
				require.Equal(t, plan.MCP.Command, startup["mcp.command"])
			} else {
				require.True(t, claudeMCPApplied, "Claude initialize must acknowledge external MCP")
				require.Equal(t, string(plan.MCP.Type), claudeMCPConfig["type"])
				url, _ := claudeMCPConfig["url"].(string)
				command, _ := claudeMCPConfig["command"].(string)
				require.Equal(t, plan.MCP.URL, url)
				require.Equal(t, plan.MCP.Command, command)
			}
		}
		return
	}
	if phase == "open" {
		require.Len(t, starts, 1)
		require.Equal(t, plan.Model, starts[0]["model"])
		require.Equal(t, plan.Model, threadReplies["thread/start"]["model"], "native model readback at open")
		if plan.Effort != "" {
			require.Equal(t, plan.Effort, object(starts[0], "config")["model_reasoning_effort"])
			require.Equal(t, plan.Effort, threadReplies["thread/start"]["reasoningEffort"])
		}
	}
	if phase == "load" || plan.Case == "session.resume-with-context" || plan.Case == "config.replace-system-instruction-at-resume" {
		if plan.Case != "history.read-main-messages" || phase == "load" {
			require.Len(t, resumes, 1)
			require.Equal(t, index.Facts.SessionID, resumes[0]["threadId"])
			require.NotEmpty(t, threadReplies["thread/resume"], "native resume reply")
		}
	}
	if phase == "load" {
		require.True(t, readEvidence || resumes[0]["excludeTurns"] != true, "native read must request saved turns")
	}
	if plan.Case == "config.append-system-instruction-at-open" || plan.Case == "config.replace-system-instruction-at-resume" {
		require.Equal(t, behaviorInstruction(firstInstructionReply), starts[0]["developerInstructions"])
		require.Empty(t, starts[0]["baseInstructions"])
		if plan.Case == "config.replace-system-instruction-at-resume" {
			require.Equal(t, behaviorInstruction(resumeInstructionReply), resumes[0]["developerInstructions"])
			require.Empty(t, resumes[0]["baseInstructions"])
		}
	}
	if plan.MCP != nil {
		require.NotEmpty(t, index.Facts.ToolCallID)
		require.True(t, mcpStarted && mcpCompleted && mcpReplied, "native MCP call, result, and assistant reply must match the MASS tool ID and one native turn")
		data, err := json.Marshal(starts[0])
		require.NoError(t, err)
		require.Contains(t, string(data), behaviorMCPName)
		require.Contains(t, string(data), plan.MCP.Command+plan.MCP.URL)
	}
}

func verifyNativeCommandApproval(t *testing.T, material string, index behaviorExport) {
	t.Helper()
	itemID := index.Facts.ToolCallID
	require.NotEmpty(t, itemID)
	var requestID, turnID string
	var answered, resolved, result, response, completed bool
	readNativeProtocol(t, material, func(direction string, raw json.RawMessage) {
		var frame map[string]any
		require.NoError(t, json.Unmarshal(raw, &frame))
		kind := frame["method"]
		params := object(frame, "params")
		item := object(params, "item")
		switch {
		case direction == "s2c" && kind == "item/commandExecution/requestApproval":
			require.Empty(t, requestID)
			require.Equal(t, index.Facts.SessionID, params["threadId"])
			require.Equal(t, itemID, params["itemId"])
			cwd, _ := params["cwd"].(string)
			require.True(t, sameNativePath(index.Plan.Project, cwd))
			require.Contains(t, []any{allowCommand, "/bin/zsh -lc '" + allowCommand + "'", "/bin/bash -lc '" + allowCommand + "'"}, params["command"])
			requestID = nativeRequestID(frame["id"])
			require.NotEmpty(t, requestID)
			turnID, _ = params["turnId"].(string)
			require.NotEmpty(t, turnID)
		case direction == "c2s" && kind == nil && requestID != "" && nativeRequestID(frame["id"]) == requestID:
			require.Equal(t, "accept", object(frame, "result")["decision"])
			answered = true
		case direction == "s2c" && kind == "serverRequest/resolved":
			require.True(t, answered)
			require.Equal(t, requestID, nativeRequestID(params["requestId"]))
			require.Equal(t, index.Facts.SessionID, params["threadId"])
			resolved = true
		case direction == "s2c" && kind == "item/completed" && item["type"] == "commandExecution":
			require.True(t, resolved)
			require.Equal(t, index.Facts.SessionID, params["threadId"])
			require.Equal(t, turnID, params["turnId"])
			require.Equal(t, itemID, item["id"])
			require.Equal(t, "completed", item["status"])
			exitCode, ok := item["exitCode"].(float64)
			require.True(t, ok)
			require.Zero(t, exitCode)
			output, _ := item["aggregatedOutput"].(string)
			require.Equal(t, allowCommandMarker, strings.TrimSpace(output))
			result = true
		case direction == "s2c" && kind == "item/completed" && item["type"] == "agentMessage" && item["text"] == allowCommandReply:
			require.True(t, result)
			require.Equal(t, index.Facts.SessionID, params["threadId"])
			require.Equal(t, turnID, params["turnId"])
			response = true
		case direction == "s2c" && kind == "turn/completed":
			require.True(t, response)
			require.Equal(t, index.Facts.SessionID, params["threadId"])
			turn := object(params, "turn")
			require.Equal(t, turnID, turn["id"])
			require.Equal(t, "completed", turn["status"])
			completed = true
		}
	})
	require.True(t, completed, "approved command and final response must complete in the same native turn")
}

func verifyNativeCommandCancellation(t *testing.T, material string, index behaviorExport) {
	t.Helper()
	sessionID := index.Facts.SessionID
	itemID := index.Facts.ToolCallID
	require.NotEmpty(t, itemID)
	var requestID string
	var turns []string
	var inputs, commandStarts int
	var answered, resolved, commandDeclined, interrupted, followup, completed bool
	readNativeProtocol(t, material, func(direction string, raw json.RawMessage) {
		var frame struct {
			ID     json.RawMessage
			Method string
			Result struct{ Decision string }
			Params struct {
				ThreadID, TurnID, ItemID, Command, Kind, Cwd string
				RequestID                                    json.RawMessage
				AvailableDecisions                           []json.RawMessage
				Item                                         struct {
					ID, Type, Status, Text string
					ExitCode               *int
					AggregatedOutput       *string
				}
				Turn struct{ ID, Status string }
			}
		}
		require.NoError(t, json.Unmarshal(raw, &frame))
		p := frame.Params
		switch {
		case direction == "c2s" && frame.Method == "turn/start":
			require.Equal(t, sessionID, p.ThreadID)
			require.Equal(t, len(turns), inputs)
			require.Equal(t, inputs == 1, interrupted)
			inputs++
			require.LessOrEqual(t, inputs, 2)
		case direction == "s2c" && frame.Method == "turn/started":
			require.Equal(t, sessionID, p.ThreadID)
			require.Len(t, turns, inputs-1)
			require.NotEmpty(t, p.Turn.ID)
			require.NotContains(t, turns, p.Turn.ID)
			turns = append(turns, p.Turn.ID)
		case direction == "s2c" && frame.Method == "item/started" && p.Item.Type == "commandExecution":
			require.Len(t, turns, 1)
			require.Equal(t, turns[0], p.TurnID)
			require.Equal(t, itemID, p.Item.ID)
			commandStarts++
			require.Equal(t, 1, commandStarts)
		case direction == "s2c" && frame.Method == "item/commandExecution/requestApproval":
			require.Empty(t, requestID)
			require.Len(t, turns, 1)
			require.Equal(t, 1, commandStarts)
			require.Equal(t, sessionID, p.ThreadID)
			require.Equal(t, turns[0], p.TurnID)
			require.Equal(t, itemID, p.ItemID)
			require.Equal(t, "command", p.Kind)
			require.True(t, sameNativePath(p.Cwd, index.Plan.Project))
			require.Contains(t, []string{cancelCommand, "/bin/zsh -lc '" + cancelCommand + "'", "/bin/bash -lc '" + cancelCommand + "'"}, p.Command)
			require.True(t, slices.ContainsFunc(p.AvailableDecisions, func(choice json.RawMessage) bool { return string(choice) == `"cancel"` }))
			requestID = string(frame.ID)
			require.NotEmpty(t, requestID)
		case direction == "c2s" && frame.Method == "" && requestID != "" && string(frame.ID) == requestID:
			require.False(t, answered)
			require.Equal(t, "cancel", frame.Result.Decision)
			answered = true
		case direction == "s2c" && frame.Method == "serverRequest/resolved":
			require.True(t, answered)
			require.False(t, resolved)
			require.Equal(t, requestID, string(p.RequestID))
			require.Equal(t, sessionID, p.ThreadID)
			resolved = true
		case direction == "s2c" && frame.Method == "item/completed" && p.Item.Type == "commandExecution":
			require.True(t, resolved)
			require.False(t, commandDeclined)
			require.Len(t, turns, 1)
			require.Equal(t, sessionID, p.ThreadID)
			require.Equal(t, turns[0], p.TurnID)
			require.Equal(t, itemID, p.Item.ID)
			require.Equal(t, "declined", p.Item.Status)
			require.Nil(t, p.Item.ExitCode)
			require.Nil(t, p.Item.AggregatedOutput)
			commandDeclined = true
		case direction == "s2c" && frame.Method == "item/completed" && p.Item.Type == "agentMessage" && p.Item.Text == cancelCommandFollowup:
			require.Len(t, turns, 2)
			require.Equal(t, sessionID, p.ThreadID)
			require.Equal(t, turns[1], p.TurnID)
			followup = true
		case direction == "s2c" && frame.Method == "turn/completed":
			require.NotEmpty(t, turns)
			require.Equal(t, sessionID, p.ThreadID)
			require.Equal(t, turns[len(turns)-1], p.Turn.ID)
			if len(turns) == 1 {
				require.True(t, commandDeclined)
				require.Equal(t, "interrupted", p.Turn.Status)
				interrupted = true
			} else {
				require.True(t, followup)
				require.Equal(t, "completed", p.Turn.Status)
				completed = true
			}
		}
	})
	require.True(t, completed, "cancel and the subsequent turn must complete in one native session")
}

// Native requests, replies, and the position of the active turn all matter
// for configuration changes. An accepted setter alone does not prove that a
// later turn used its value.
type nativeConfigTrace struct {
	inputs          int
	inputsAtRequest int
	request         string
	accepted        bool
	observed        bool
}

func (c *nativeConfigTrace) observe(direction string, wire map[string]any, plan behaviorPlan) {
	method, _ := wire["method"].(string)
	kind, _ := wire["type"].(string)
	params := object(wire, "params")
	if direction == "c2s" {
		if method == "turn/start" || method == "turn/steer" || kind == "user" {
			c.inputs++
		}
		request := object(wire, "request")
		if method == "thread/settings/update" && (plan.OtherModel != "" && params["model"] == plan.OtherModel ||
			plan.OtherEffort != "" && params["effort"] == plan.OtherEffort) {
			c.request, c.inputsAtRequest = nativeRequestID(wire["id"]), c.inputs
		}
		if request["subtype"] == "set_model" && plan.OtherModel != "" && request["model"] == plan.OtherModel {
			c.request, c.inputsAtRequest = nativeRequestID(wire["request_id"]), c.inputs
		}
		return
	}
	if c.request != "" && nativeRequestID(wire["id"]) == c.request && wire["result"] != nil && wire["error"] == nil {
		c.accepted = true
	}
	response := object(wire, "response")
	if c.request != "" && nativeRequestID(response["request_id"]) == c.request && response["subtype"] == "success" {
		c.accepted = c.inputs == c.inputsAtRequest
	}
	settings := object(params, "threadSettings")
	if plan.OtherModel != "" {
		modelInitialized := kind == "system" && wire["subtype"] == "init" && wire["model"] == plan.OtherModel
		if settings["model"] == plan.OtherModel || modelInitialized || kind == "assistant" && object(wire, "message")["model"] == plan.OtherModel {
			c.observed = c.accepted && c.inputs > c.inputsAtRequest || c.accepted && settings["model"] == plan.OtherModel
		}
	}
	if plan.OtherEffort != "" && settings["effort"] == plan.OtherEffort && c.accepted {
		c.observed = true
	}
}

func object(value map[string]any, name string) map[string]any {
	result, _ := value[name].(map[string]any)
	return result
}

func (c *nativeConfigTrace) assertChange(t *testing.T, plan behaviorPlan) {
	t.Helper()
	if plan.OtherModel == "" && plan.OtherEffort == "" {
		return
	}
	require.NotEmpty(t, c.request, "native configuration request")
	require.True(t, c.accepted, "native configuration reply")
	wantBefore := 1
	if plan.Case == "config.switch-model-before-input" {
		wantBefore = 0
	}
	require.Equal(t, wantBefore, c.inputsAtRequest, "native configuration dispatch boundary")
	require.Greater(t, c.inputs, wantBefore, "no input followed native configuration")
	require.True(t, c.observed, "the recording lacks the native configuration observation for the new value")
}

func nativeRequestID(value any) string {
	switch id := value.(type) {
	case string:
		return id
	case float64:
		return strconv.FormatFloat(id, 'f', -1, 64)
	default:
		return ""
	}
}
