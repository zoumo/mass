package fixture

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	nativeclaude "github.com/zoumo/agent-sdk-go/client/claude"

	"github.com/zoumo/mass/internal/massdtest"
	"github.com/zoumo/mass/internal/testpeer"
	"github.com/zoumo/mass/internal/testpeer/replay"
	"github.com/zoumo/mass/massd/pkg/events"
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

func MessageItemID(kind, responseID string) string {
	if kind == "claude" {
		return responseID + ":0"
	}
	return responseID
}

func NativeScenario(t *testing.T, kind, mode string) (string, string) {
	t.Helper()
	data := ReadScenario(t, kind+"-"+mode+".json")
	if kind == "claude" && mode == "lifecycle-resume" {
		for _, prefix := range []string{`"msg-`, `"tool-`, `"value-`, `"delta-only"`} {
			data = bytes.ReplaceAll(data, []byte(prefix), []byte(`"resumed-`+prefix[1:]))
		}
	}
	var scenario map[string]any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	require.NoError(t, dec.Decode(&scenario))
	NormalizeClaudeVersion(scenario, kind)
	EnsureReadyObservation(scenario, kind)
	return WriteNativeScenario(t, scenario)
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
	ExpandCodexIdentityReads(scenario)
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

// expandCodexIdentityReads adds the provider's metadata-only identity probe
// after every authored Codex open. The read response is derived from the
// preceding start or resume response, but remains explicit traffic consumed by
// the strict scenario peer.
func ExpandCodexIdentityReads(scenario map[string]any) {
	frames, ok := scenario["frames"].([]any)
	if !ok {
		return
	}
	expanded := make([]any, 0, len(frames)+4)
	openRequests := map[string]struct{}{}
	for index := range frames {
		frame, ok := frames[index].(map[string]any)
		if !ok {
			expanded = append(expanded, frames[index])
			continue
		}
		expanded = append(expanded, frame)
		if requestID, open := codexOpenRequestID(frame); open {
			if requestID != "" {
				openRequests[requestID] = struct{}{}
			}
			continue
		}
		responseID, _ := frameWireID(frame)
		if _, open := openRequests[responseID]; !open {
			continue
		}
		delete(openRequests, responseID)
		thread, ok := codexThread(frame)
		if !ok {
			continue
		}
		if next, ok := frameWireMethodAt(frames, index+1); ok && next == "thread/read" {
			continue
		}
		id := "sdk-thread-read-" + strconv.Itoa(index)
		expanded = append(expanded,
			map[string]any{
				"channel":   "protocol",
				"direction": "c2s",
				"epoch":     1,
				"wire": map[string]any{
					"id":     id,
					"method": "thread/read",
					"params": map[string]any{
						"threadId":     thread["id"],
						"includeTurns": false,
					},
				},
			},
			map[string]any{
				"channel":   "protocol",
				"direction": "s2c",
				"epoch":     1,
				"wire": map[string]any{
					"id":     id,
					"result": map[string]any{"thread": thread},
				},
			},
		)
	}
	for index, value := range expanded {
		if frame, ok := value.(map[string]any); ok {
			frame["ordinal"] = index + 1
		}
	}
	scenario["frames"] = expanded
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

func frameWireMethodAt(frames []any, index int) (string, bool) {
	if index < 0 || index >= len(frames) {
		return "", false
	}
	frame, ok := frames[index].(map[string]any)
	if !ok {
		return "", false
	}
	wire, _ := frame["wire"].(map[string]any)
	method, ok := wire["method"].(string)
	return method, ok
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
