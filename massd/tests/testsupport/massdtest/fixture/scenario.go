package fixture

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	nativeclaude "github.com/zoumo/agent-sdk-go/client/claude"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer/replay"
)

func RequireClaudeForwardingGap(t *testing.T, event events.SessionEvent) {
	t.Helper()
	require.False(t, event.Persistent())
	diagnostic, ok := event.Payload().(events.SessionError)
	require.True(t, ok)
	require.Equal(t, "native_relationship_gap", diagnostic.Reason)
	meta, ok := event.Meta["claude"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "forwarding-not-confirmed", meta["observationReason"])
	require.Equal(t, "initialize-forwardSubagentText-is-a-request", meta["evidence"])
}

func ScopedItemID(nativeID, itemID string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(nativeID)) + "." +
		base64.RawURLEncoding.EncodeToString([]byte(itemID))
}

func MessageItemID(kind, responseID string) string {
	if kind == "claude" {
		return responseID + ":0"
	}
	return responseID
}

func NativeScenario(t *testing.T, kind, mode string) (string, string) {
	t.Helper()
	name := mode
	if kind == "codex" && mode == "stop-running" {
		name = "cancel"
	}
	data := ReadScenario(t, kind+"-"+name+".json")
	if kind == "claude" && mode == "lifecycle-resume" {
		for _, prefix := range []string{`"msg-`, `"tool-`, `"value-`, `"delta-only"`} {
			data = bytes.ReplaceAll(data, []byte(prefix), []byte(`"resumed-`+prefix[1:]))
		}
	}
	var scenario map[string]any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	require.NoError(t, dec.Decode(&scenario))
	if kind == "codex" && (mode == "stop-running" || mode == "stop-permission") {
		frames := scenario["frames"].([]any)
		interrupt, unsubscribe := -1, -1
		for index, frame := range frames {
			wire, _ := frame.(map[string]any)["wire"].(map[string]any)
			switch wire["method"] {
			case "turn/interrupt":
				interrupt = index
			case "thread/unsubscribe":
				unsubscribe = index
			}
		}
		require.Positive(t, interrupt)
		require.Greater(t, unsubscribe, interrupt+2)
		scenario["frames"] = slices.Concat(frames[:interrupt], frames[unsubscribe:unsubscribe+1], frames[interrupt+2:unsubscribe], frames[unsubscribe+1:])
	}
	NormalizeClaudeVersion(scenario, kind)
	EnsureReadyObservation(scenario, kind)
	return WriteNativeScenario(t, scenario)
}

type CodexCatchUp int

const (
	CodexNoCatchUp CodexCatchUp = iota
	CodexFullCatchUp
	CodexMissingPage
	CodexMissingInitialPage
)

func ExpectCodexUserAttempts(t *testing.T, path string, catchUp CodexCatchUp, systemPrompt *string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	var scenario map[string]any
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	require.NoError(t, decoder.Decode(&scenario))
	var expanded []any
	var originalThread map[string]any
	var resumeRequest any
	userTurn := func(turn, item, text string) map[string]any {
		return map[string]any{"id": turn, "status": "completed", "itemsView": "full", "items": []any{
			map[string]any{"type": "userMessage", "id": item, "content": []any{map[string]any{"type": "text", "text": text}}},
		}}
	}
	for _, raw := range scenario["frames"].([]any) {
		frame := raw.(map[string]any)
		wire, _ := frame["wire"].(map[string]any)
		expanded = append(expanded, frame)
		if frame["direction"] == "c2s" {
			switch wire["method"] {
			case "turn/start", "turn/steer":
				wire["params"].(map[string]any)["clientUserMessageId"] = replay.GeneratedUserAttempt
			case "thread/resume":
				params := wire["params"].(map[string]any)
				if catchUp != CodexNoCatchUp {
					params["initialTurnsPage"] = map[string]any{"itemsView": "full", "sortDirection": "desc"}
				}
				if systemPrompt != nil {
					params["developerInstructions"] = *systemPrompt
				}
				resumeRequest = wire["id"]
			}
		}
		if catchUp == CodexNoCatchUp || wire["result"] == nil {
			continue
		}
		result := wire["result"].(map[string]any)
		if catchUp == CodexMissingInitialPage {
			if wire["id"] == resumeRequest && resumeRequest != nil {
				thread := result["thread"].(map[string]any)
				expanded = append(expanded,
					map[string]any{"channel": "protocol", "direction": "c2s", "epoch": 1, "wire": map[string]any{"id": 990, "method": "thread/read", "params": map[string]any{"threadId": thread["id"], "includeTurns": false}}},
					map[string]any{"channel": "protocol", "direction": "s2c", "epoch": 1, "wire": map[string]any{"id": 990, "result": map[string]any{"thread": thread}}},
				)
				resumeRequest = nil
			}
			continue
		}
		if thread, ok := result["thread"].(map[string]any); ok {
			thread["historyMode"] = "paginated"
			if originalThread == nil {
				originalThread = thread
			}
			if result["approvalPolicy"] != nil {
				require.NotNil(t, originalThread)
				thread["turns"] = []any{}
				result["initialTurnsPage"] = map[string]any{
					"data": []any{userTurn("turn-remote", "user-remote", "hello")}, "nextCursor": "older",
				}
				appendExchange := func(id int, method string, params, reply map[string]any) {
					expanded = append(expanded,
						map[string]any{"channel": "protocol", "direction": "c2s", "epoch": 1, "wire": map[string]any{"id": id, "method": method, "params": params}},
						map[string]any{"channel": "protocol", "direction": "s2c", "epoch": 1, "wire": map[string]any{"id": id, "result": reply}})
				}
				id := originalThread["id"]
				read := map[string]any{"threadId": id, "includeTurns": false}
				reply := map[string]any{"thread": originalThread}
				appendExchange(990, "thread/read", read, reply)
				olderPage := map[string]any{"data": []any{userTurn("turn-1", "user-1", "hello")}, "nextCursor": nil}
				if catchUp == CodexMissingPage {
					olderPage = map[string]any{"data": []any{}}
				}
				appendExchange(991, "thread/turns/list", map[string]any{"threadId": id, "cursor": "older", "sortDirection": "desc", "itemsView": "full"},
					olderPage)
				if catchUp == CodexFullCatchUp {
					appendExchange(992, "thread/read", read, reply)
				}
				if systemPrompt != nil && *systemPrompt != "" {
					appendExchange(993, "thread/inject_items", map[string]any{
						"threadId": id, "items": []any{map[string]any{
							"type": "message", "role": "developer", "content": []any{map[string]any{
								"type": "input_text", "text": *systemPrompt,
							}},
						}},
					}, map[string]any{})
				}
			}
		}
	}
	for index, frame := range expanded {
		frame.(map[string]any)["ordinal"] = index + 1
	}
	scenario["frames"] = expanded
	body, err = json.Marshal(scenario)
	require.NoError(t, err)
	result := filepath.Join(t.TempDir(), "codex-attempts.json")
	require.NoError(t, os.WriteFile(result, body, 0o600))
	return result
}

func NormalizeClaudeVersion(value any, kind string) {
	if kind != "claude" {
		return
	}
	switch typed := value.(type) {
	case map[string]any:
		if _, ok := typed["claude_code_version"]; ok {
			typed["claude_code_version"] = nativeclaude.MinimumCLIVersion
		}
		for _, child := range typed {
			NormalizeClaudeVersion(child, kind)
		}
	case []any:
		for _, child := range typed {
			NormalizeClaudeVersion(child, kind)
		}
	}
}

// The strict peers model the native wire, not the SDK adapter. A successful
// zero-input open therefore needs an explicit native idle observation before
// the first prompt. The production Service must not infer that observation
// from the open response or from saved Session metadata.
func EnsureReadyObservation(scenario map[string]any, kind string) {
	frames, ok := scenario["frames"].([]any)
	if !ok {
		return
	}
	switch kind {
	case "codex":
		frames = ensureCodexReadyObservation(frames)
	case "claude":
		frames = ensureClaudeReadyObservation(frames)
	}
	for index, value := range frames {
		if frame, ok := value.(map[string]any); ok {
			frame["ordinal"] = index + 1
		}
	}
	scenario["frames"] = frames
}

func ensureCodexReadyObservation(frames []any) []any {
	openRequests := map[string]struct{}{}
	expanded := make([]any, 0, len(frames)+2)
	for index, value := range frames {
		frame, ok := value.(map[string]any)
		if !ok {
			expanded = append(expanded, value)
			continue
		}
		expanded = append(expanded, frame)
		if requestID, open := codexOpenRequestID(frame); open {
			if requestID != "" {
				openRequests[requestID] = struct{}{}
			}
			continue
		}
		responseID, ok := frameWireID(frame)
		if !ok {
			continue
		}
		if _, open := openRequests[responseID]; !open {
			continue
		}
		delete(openRequests, responseID)
		thread, ok := codexThread(frame)
		if !ok {
			continue
		}
		status, _ := thread["status"].(map[string]any)
		if status == nil || status["type"] != "idle" {
			continue
		}
		threadID, _ := thread["id"].(string)
		if codexReadyBeforeInput(frames, index+1, threadID) {
			continue
		}
		expanded = append(expanded, map[string]any{
			"channel":   "protocol",
			"direction": "s2c",
			"epoch":     1,
			"wire": map[string]any{
				"method": "thread/status/changed",
				"params": map[string]any{
					"threadId": threadID,
					"status":   map[string]any{"type": "idle"},
				},
			},
		})
	}
	return expanded
}

func codexReadyBeforeInput(frames []any, start int, threadID string) bool {
	for _, value := range frames[start:] {
		frame, ok := value.(map[string]any)
		if !ok {
			continue
		}
		direction, _ := frame["direction"].(string)
		if direction == "c2s" {
			wire, _ := frame["wire"].(map[string]any)
			method, _ := wire["method"].(string)
			switch method {
			case "turn/start":
				return false
			case "thread/start", "thread/resume", "thread/unsubscribe":
				return false
			}
			continue
		}
		wire, _ := frame["wire"].(map[string]any)
		method, _ := wire["method"].(string)
		if method != "thread/status/changed" {
			continue
		}
		params, _ := wire["params"].(map[string]any)
		status, _ := params["status"].(map[string]any)
		if params["threadId"] == threadID && status != nil && status["type"] == "idle" {
			return true
		}
	}
	return false
}

func ensureClaudeReadyObservation(frames []any) []any {
	expanded := make([]any, 0, len(frames)+4)
	sessionID := ""
	for index, value := range frames {
		frame, ok := value.(map[string]any)
		if !ok {
			expanded = append(expanded, value)
			continue
		}
		expanded = append(expanded, frame)
		data, _ := frame["data"].(map[string]any)
		if data != nil && data["type"] == "user" && frame["direction"] == "client" && sessionID != "" {
			expanded = append(expanded, map[string]any{"channel": "protocol", "direction": "server", "data": map[string]any{"type": "system", "subtype": "session_state_changed", "session_id": sessionID, "state": "running"}})
		}
		if data == nil || data["type"] != "system" || data["subtype"] != "init" {
			continue
		}
		sessionID, _ = data["session_id"].(string)
		if sessionID == "" || claudeReadyBeforeInput(frames, index+1, sessionID) {
			continue
		}
		expanded = append(expanded, map[string]any{
			"channel":   "protocol",
			"direction": "server",
			"data": map[string]any{
				"type":       "system",
				"subtype":    "session_state_changed",
				"session_id": sessionID,
				"state":      "idle",
			},
		})
	}
	return expanded
}

func claudeReadyBeforeInput(frames []any, start int, sessionID string) bool {
	for _, value := range frames[start:] {
		frame, ok := value.(map[string]any)
		if !ok {
			continue
		}
		data, _ := frame["data"].(map[string]any)
		direction, _ := frame["direction"].(string)
		if direction == "client" && data["type"] == "user" {
			return false
		}
		if data["type"] == "system" && data["subtype"] == "session_state_changed" &&
			data["session_id"] == sessionID && data["state"] == "idle" {
			return true
		}
	}
	return false
}

func WriteNativeScenario(t *testing.T, scenario map[string]any) (string, string) {
	t.Helper()
	work, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, os.RemoveAll(work))
		_, err := os.Stat(work)
		require.True(t, os.IsNotExist(err))
	})
	normalizeCodexResumeInput(scenario)
	normalizeCodexTurnInput(scenario)
	expectClaudeSubmissionUUID(scenario)
	var replace func(any)
	replace = func(v any) {
		switch value := v.(type) {
		case map[string]any:
			for k, v := range value {
				if k == "cwd" && v == "/synthetic" {
					value[k] = work
				} else {
					replace(v)
				}
			}
		case []any:
			for _, v := range value {
				replace(v)
			}
		}
	}
	replace(scenario)
	applySyntheticCodexPermissions(scenario)
	applySyntheticClaudePermissions(scenario)
	data, err := json.Marshal(scenario)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "scenario.json")
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return path, work
}

func applySyntheticClaudePermissions(scenario map[string]any) {
	frames, _ := scenario["frames"].([]any)
	for _, value := range frames {
		frame, _ := value.(map[string]any)
		data, _ := frame["data"].(map[string]any)
		request, _ := data["request"].(map[string]any)
		if request["subtype"] == "get_settings" {
			return
		}
	}
	var initializeID any
	for i, value := range frames {
		frame, _ := value.(map[string]any)
		data, _ := frame["data"].(map[string]any)
		request, _ := data["request"].(map[string]any)
		if request["subtype"] == "initialize" {
			initializeID = data["request_id"]
		}
		response, _ := data["response"].(map[string]any)
		if initializeID == nil || response["request_id"] != initializeID || response["subtype"] != "success" {
			continue
		}
		body, ok := response["response"].(map[string]any)
		if !ok {
			continue
		}
		body["current_permission_mode"] = testpeer.ClaudeFullAccessMode
		id := "synthetic-startup-settings"
		requestFrame := ScenarioFrame(0, "client", map[string]any{
			"type": "control_request", "request_id": id, "request": map[string]any{"subtype": "get_settings"},
		})
		replyFrame := ScenarioFrame(0, "server", map[string]any{
			"type": "control_response", "response": map[string]any{
				"subtype": "success", "request_id": id, "response": testpeer.ClaudeSettings(testpeer.ClaudeFullAccessSandbox),
			},
		})
		frames = slices.Insert(frames, i+1, any(requestFrame), any(replyFrame))
		for i, value := range frames {
			value.(map[string]any)["ordinal"] = i + 1
		}
		scenario["frames"] = frames
		return
	}
}

// The strict synthetic provider scenarios use the unified SDK's startup
// defaults. Recorded material is replayed through a separate test harness.
func applySyntheticCodexPermissions(scenario map[string]any) {
	frames, _ := scenario["frames"].([]any)
	openRequests := map[string]bool{}
	for _, value := range frames {
		frame, _ := value.(map[string]any)
		wire, _ := frame["wire"].(map[string]any)
		if id, ok := codexOpenRequestID(frame); ok {
			params, _ := wire["params"].(map[string]any)
			params["approvalPolicy"], params["sandbox"] = "never", "danger-full-access"
			delete(params, "approvalsReviewer")
			openRequests[id] = true
			continue
		}
		if id, ok := frameWireID(frame); ok && openRequests[id] {
			delete(openRequests, id)
			if result, ok := wire["result"].(map[string]any); ok {
				result["approvalPolicy"], result["approvalsReviewer"], result["sandbox"] = "never", "user", map[string]any{"type": "dangerFullAccess"}
			}
		}
	}
}

// MASS provider scenarios use the unified SDK, which emits a fresh UUID for
// each Claude user submission. The peer verifies the UUID and all other fields.
func expectClaudeSubmissionUUID(scenario map[string]any) {
	frames, _ := scenario["frames"].([]any)
	for _, value := range frames {
		frame, _ := value.(map[string]any)
		data, _ := frame["data"].(map[string]any)
		if frame["direction"] == "client" && data["type"] == "user" {
			if _, exists := data["uuid"]; !exists {
				data["uuid"] = replay.GeneratedClaudeUserUUID
			}
		}
	}
}

// normalizeCodexResumeInput reflects the SDK provider's explicit workspace on
// resume. The placeholder is replaced with the test workspace immediately
// afterwards, while the strict peer still verifies the complete request.
func normalizeCodexResumeInput(scenario map[string]any) {
	frames, _ := scenario["frames"].([]any)
	for _, value := range frames {
		frame, _ := value.(map[string]any)
		if direction, _ := frame["direction"].(string); direction != "c2s" {
			continue
		}
		wire, _ := frame["wire"].(map[string]any)
		if method, _ := wire["method"].(string); method != "thread/resume" {
			continue
		}
		params, _ := wire["params"].(map[string]any)
		if params == nil {
			params = map[string]any{}
			wire["params"] = params
		}
		if _, exists := params["cwd"]; !exists {
			params["cwd"] = "/synthetic"
		}
	}
}

// normalizeCodexTurnInput removes the empty annotation array emitted by the
// pre-SDK adapter. Non-empty annotations remain part of the strict contract.
func normalizeCodexTurnInput(scenario map[string]any) {
	frames, _ := scenario["frames"].([]any)
	for _, value := range frames {
		frame, _ := value.(map[string]any)
		if direction, _ := frame["direction"].(string); direction != "c2s" {
			continue
		}
		wire, _ := frame["wire"].(map[string]any)
		if method, _ := wire["method"].(string); method != "turn/start" {
			continue
		}
		params, _ := wire["params"].(map[string]any)
		input, _ := params["input"].([]any)
		for _, value := range input {
			block, _ := value.(map[string]any)
			if elements, ok := block["text_elements"].([]any); ok && len(elements) == 0 {
				delete(block, "text_elements")
			}
		}
	}
}

func codexOpenRequestID(frame map[string]any) (string, bool) {
	direction, _ := frame["direction"].(string)
	if direction != "c2s" {
		return "", false
	}
	wire, _ := frame["wire"].(map[string]any)
	method, _ := wire["method"].(string)
	if method != "thread/start" && method != "thread/resume" {
		return "", false
	}
	return fmt.Sprint(wire["id"]), true
}

func frameWireID(frame map[string]any) (string, bool) {
	direction, _ := frame["direction"].(string)
	if direction != "s2c" {
		return "", false
	}
	wire, _ := frame["wire"].(map[string]any)
	if wire == nil || wire["id"] == nil {
		return "", false
	}
	return fmt.Sprint(wire["id"]), true
}

func codexThread(frame map[string]any) (map[string]any, bool) {
	direction, _ := frame["direction"].(string)
	if direction != "s2c" {
		return nil, false
	}
	wire, _ := frame["wire"].(map[string]any)
	result, _ := wire["result"].(map[string]any)
	thread, ok := result["thread"].(map[string]any)
	if !ok {
		return nil, false
	}
	id, _ := thread["id"].(string)
	return thread, id != ""
}

func ClaudePromptFrames(sessionID string) []any {
	return []any{
		ScenarioFrame(1, "client", map[string]any{
			"type":       "control_request",
			"request_id": "init",
			"request":    map[string]any{"subtype": "initialize", "hooks": nil, "forwardSubagentText": true},
		}),
		ScenarioFrame(2, "server", map[string]any{
			"type":     "control_response",
			"response": map[string]any{"subtype": "success", "request_id": "init", "response": map[string]any{}},
		}),
		ScenarioFrame(3, "server", map[string]any{
			"type": "system", "subtype": "init", "claude_code_version": nativeclaude.MinimumCLIVersion, "session_id": sessionID, "cwd": "/synthetic", "model": "synthetic", "tools": []any{"Bash"},
		}),
		ScenarioFrame(4, "client", map[string]any{
			"type": "user", "message": map[string]any{"role": "user", "content": "hello"}, "parent_tool_use_id": nil, "session_id": "", "priority": "next", "shouldQuery": true,
		}),
	}
}

func AppendServerFrame(frames []any, data map[string]any) []any {
	return append(frames, ScenarioFrame(len(frames)+1, "server", data))
}

func ScenarioFrame(ordinal int, direction string, data any) map[string]any {
	return map[string]any{"ordinal": ordinal, "channel": "protocol", "direction": direction, "data": data}
}

func QuestionAnswer(kind string) map[string]any {
	answers := map[string]any{"format": map[string]any{"answers": []any{"json"}}}
	if kind == "claude" {
		answers = map[string]any{"Which format?": "json"}
	}
	return map[string]any{"action": "accept", "content": map[string]any{"answers": answers}}
}

func Context(t *testing.T) context.Context {
	t.Helper()
	c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return c
}

func CodexScenario(t *testing.T) (string, string) {
	t.Helper()
	data := ReadScenario(t, "codex.json")
	var fixture map[string]any
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	require.NoError(t, decoder.Decode(&fixture))
	EnsureReadyObservation(fixture, "codex")
	return WriteNativeScenario(t, fixture)
}

func ReplaceWorkspace(t *testing.T, path, work string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	var scenario map[string]any
	require.NoError(t, json.Unmarshal(b, &scenario))
	var replace func(any)
	replace = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, x := range v {
				if k == "cwd" {
					v[k] = work
				} else {
					replace(x)
				}
			}
		case []any:
			for _, x := range v {
				replace(x)
			}
		}
	}
	replace(scenario)
	b, err = json.Marshal(scenario)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, b, 0o600))
	return path
}

// Retain only the handshake/open and unsubscribe/closed exchanges. The strict
// SDK peer rejects any implicit input between creation and explicit close.
func CodexIdentityScenario(t *testing.T, id string) (string, string) {
	t.Helper()
	path, work := CodexScenario(t)
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	var fixture map[string]any
	require.NoError(t, json.Unmarshal(b, &fixture))
	frames, ok := fixture["frames"].([]any)
	require.True(t, ok)
	turnStart, unsubscribe := -1, -1
	for index, value := range frames {
		frame, _ := value.(map[string]any)
		wire, _ := frame["wire"].(map[string]any)
		method, _ := wire["method"].(string)
		switch method {
		case "turn/start":
			if turnStart < 0 {
				turnStart = index
			}
		case "thread/unsubscribe":
			unsubscribe = index
		}
	}
	require.Positive(t, turnStart)
	require.Greater(t, unsubscribe, turnStart)
	fixture["frames"] = append(frames[:turnStart], frames[unsubscribe:]...)
	b, err = json.Marshal(fixture)
	require.NoError(t, err)
	b = bytes.ReplaceAll(b, []byte("codex-session"), []byte(id))
	path = filepath.Join(t.TempDir(), "invalid-id.json")
	require.NoError(t, os.WriteFile(path, b, 0o600))
	return path, work
}

func ReadScenario(t *testing.T, name string) []byte {
	t.Helper()
	dir, err := massdtest.IntegrationTestData()
	require.NoError(t, err)
	raw, err := os.ReadFile(filepath.Join(dir, name))
	require.NoError(t, err)
	return raw
}
