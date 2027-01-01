// Owned synthetic JSONL server. No agent, credentials, or model calls.
package main

import (
	"bufio"
	"encoding/json"
	"os"
	"strings"
	"time"

	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

func main() {
	enc := json.NewEncoder(os.Stdout)
	send := func(v any) {
		if err := enc.Encode(v); err != nil {
			panic(err)
		}
	}
	passes, resumes, reads := 0, 0, 0
	mode := os.Getenv("LOAD_MODE")
	cursorMode := strings.HasPrefix(mode, "cursor-")
	earlyLive := strings.HasPrefix(mode, "cursor-early-live")
	pagedImport := strings.HasPrefix(mode, "import-paged")
	const boundary = "resume/+:boundary"
	lastItem := map[string]any{"turnId": "turn-a", "item": map[string]any{"id": "last", "type": "agentMessage", "text": "saved last"}, "completedAtMs": 17}
	evidence := func(method string, params any) {
		if path := os.Getenv("LOAD_EVIDENCE"); path != "" {
			f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				panic(err)
			}
			defer f.Close()
			if err := json.NewEncoder(f).Encode(map[string]any{"method": method, "params": params, "pid": os.Getpid()}); err != nil {
				panic(err)
			}
		}
	}
	requireProjectIsolation := func(params map[string]any) {
		if os.Getenv("LOAD_EXPECT_PROJECT_ISOLATION") != "1" {
			return
		}
		config, ok := params["config"].(map[string]any)
		if !ok {
			panic("thread/resume must include config")
		}
		projects, ok := config["projects"].(map[string]any)
		if !ok {
			panic("thread/resume config must include projects")
		}
		project, ok := projects[os.Getenv("LOAD_CWD")].(map[string]any)
		if !ok || project["trust_level"] != "untrusted" {
			panic("thread/resume must mark cwd untrusted")
		}
	}
	defer evidence("released", nil)
	scan := bufio.NewScanner(os.Stdin)
	thread := func() any {
		cwd := os.Getenv("LOAD_CWD")
		if mode == "identity" {
			cwd += "/wrong"
		}
		nativeSession := "native-session"
		if mode == "resume-drift" && resumes > 0 {
			nativeSession = "different-session"
		}
		status := "idle"
		if strings.HasPrefix(mode, "cold") && resumes == 0 {
			status = "notLoaded"
		}
		nativeStatus := map[string]any{"type": status}
		if strings.HasPrefix(mode, "cold") {
			nativeStatus["retainedExtension"] = "unchanged"
		}
		t := map[string]any{"id": "native-thread", "sessionId": nativeSession, "cliVersion": "synthetic", "createdAt": 1, "updatedAt": 2, "cwd": cwd, "ephemeral": false, "modelProvider": "synthetic", "preview": "not transcript", "projectId": nil, "source": "appServer", "status": nativeStatus, "turns": []any{}}
		if cursorMode || pagedImport {
			t["historyMode"] = "paginated"
		}
		if strings.HasPrefix(mode, "cold") {
			t["path"] = "/synthetic/rollouts/native-thread.jsonl"
		}
		if strings.HasPrefix(mode, "cold-materialized") {
			t["environments"] = nil
			if resumes > 0 {
				t["updatedAt"] = 3
				t["environments"] = []any{map[string]any{"cwd": cwd, "environmentId": "owned-local", "runtimeWorkspaceRoots": []any{cwd}}}
				if strings.HasPrefix(mode, "cold-materialized-empty") {
					t["environments"] = []any{}
				}
			}
		}
		if mode == "cold-timestamp" && resumes > 0 {
			t["updatedAt"] = 3
		}
		if strings.HasPrefix(mode, "cold-materialized-direct") {
			t["canAcceptDirectInput"] = nil
			if resumes > 0 {
				t["canAcceptDirectInput"] = true
			}
		}
		for _, value := range []string{"null", "false", "true"} {
			if strings.Split(mode, ":")[0] == "cold-direct-equal-"+value {
				t["canAcceptDirectInput"] = nil
				if value != "null" {
					t["canAcceptDirectInput"] = value == "true"
				}
			}
		}
		if strings.HasPrefix(mode, "loaded:") {
			t["environments"] = nil
		}
		if strings.HasPrefix(mode, "loaded-direct:") {
			t["canAcceptDirectInput"] = nil
			if resumes > 0 {
				t["canAcceptDirectInput"] = true
			}
		}
		stage := "pre"
		if resumes > 0 {
			stage = "resume"
		}
		if reads > 2 && (resumes > 0 || reads%4 == 0) {
			stage = "after"
		}
		if parts := strings.Split(mode, ":"); len(parts) == 3 && parts[1] == stage {
			switch parts[2] {
			case "directMissing":
				delete(t, "canAcceptDirectInput")
			case "directNull":
				t["canAcceptDirectInput"] = nil
			case "directTrue", "directFalse":
				t["canAcceptDirectInput"] = parts[2] == "directTrue"
			case "directString":
				t["canAcceptDirectInput"] = "true"
			case "directNumber":
				t["canAcceptDirectInput"] = 1
			case "active":
				nativeStatus["type"], nativeStatus["activeFlags"] = "active", []any{}
			case "idle", "unknown", "notLoaded", "systemError":
				nativeStatus["type"] = parts[2]
			case "statusMetadata":
				nativeStatus["retainedExtension"] = "changed"
			case "id", "sessionId", "cwd", "modelProvider", "preview":
				t[parts[2]] = "different"
			case "source":
				t["source"] = "cli"
				if stage == "pre" {
					t["source"] = "unknown"
				}
			case "createdAt", "updatedAt":
				t[parts[2]] = 3
			case "updatedAtRegression":
				t["updatedAt"] = 1
			case "updatedAtNegative":
				t["updatedAt"] = -1
			case "updatedAtBeforeCreated":
				t["updatedAt"] = 0
			case "updatedAtAdvance":
				t["updatedAt"] = 4
			case "environmentsMissing":
				delete(t, "environments")
			case "environmentsNull":
				t["environments"] = nil
			case "environmentsEmpty":
				t["environments"] = []any{}
			case "environmentUnknown":
				t["environments"] = []any{map[string]any{"cwd": cwd, "environmentId": "owned-local", "runtimeWorkspaceRoots": []any{cwd}, "futureMetadata": "must remain checked"}}
			case "ephemeral":
				t["ephemeral"] = true
			case "path":
				t["path"] = "/synthetic/rollouts/different.jsonl"
			case "outsideHome":
				t["path"] = "/different-home/native-thread.jsonl"
			case "relativePath":
				t["path"] = "relative/native-thread.jsonl"
			case "metadata":
				t["futureMetadata"] = "must remain checked"
			default:
				panic("unknown cold fault")
			}
		}
		return t
	}
	for scan.Scan() {
		var v struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.Unmarshal(scan.Bytes(), &v); err != nil {
			panic(err)
		}
		evidence(v.Method, v.Params)
		respond := func(r any) {
			if v.Method == "thread/read" || v.Method == "thread/resume" {
				evidence(v.Method+"/result", r)
			}
			send(map[string]any{"id": v.ID, "result": r})
		}
		switch v.Method {
		case "initialize":
			respond(map[string]any{"userAgent": "synthetic", "codexHome": "/synthetic", "platformFamily": "unix", "platformOs": "linux"})
		case "initialized":
		case "config/read":
			respond(testpeer.CodexConfigReadResult())
		case "thread/read":
			reads++
			result := thread()
			if strings.HasPrefix(mode, "cold-import") && v.Params["includeTurns"] == true {
				result.(map[string]any)["turns"] = []any{
					map[string]any{
						"id": "turn-z", "status": "completed",
						"items": []any{
							map[string]any{"id": "first", "type": "userMessage", "content": []any{map[string]any{"type": "text", "text": "saved first", "text_elements": []any{}}}},
							map[string]any{"id": "answer", "type": "agentMessage", "text": "saved answer"},
						},
					},
					map[string]any{"id": "turn-a", "status": "completed", "items": []any{lastItem["item"]}},
				}
			}
			respond(map[string]any{"thread": result})
		case "thread/resume":
			resumes++
			if resumes > 1 {
				panic("load retried resume")
			}
			requireProjectIsolation(v.Params)
			result := map[string]any{"thread": thread(), "approvalPolicy": "never", "approvalsReviewer": "user", "cwd": os.Getenv("LOAD_CWD"), "model": "synthetic", "modelProvider": "synthetic", "sandbox": map[string]any{"type": "dangerFullAccess"}}
			switch mode {
			case "echo-resume-cwd":
				result["cwd"] = v.Params["cwd"]
			case "conflicting-resume-cwd":
				result["cwd"] = os.Getenv("LOAD_CWD") + "/wrong"
			}
			if cursorMode {
				result["itemsBackwardsCursor"] = boundary
				if mode == "cursor-empty" {
					result["itemsBackwardsCursor"] = nil
				}
			}
			send(map[string]any{"method": "thread/status/changed", "params": map[string]any{"threadId": "native-thread", "status": map[string]any{"type": "idle"}}})
			respond(result)
		case "thread/turns/list":
			if cursorMode {
				panic("resume cursor must be used without turn paging")
			}
			if v.Params["cursor"] == nil {
				passes++
			}
			if v.Params["sortDirection"] != "asc" || v.Params["itemsView"] != "full" {
				panic("must request full ascending turns")
			}
			var data []any
			var next any
			switch v.Params["cursor"] {
			case nil:
				view := "full"
				if mode == "summary" {
					view = "summary"
				}
				data = []any{map[string]any{"id": "turn-z", "status": "completed", "items": []any{}, "itemsView": view}}
				next = "turn/+:next"
			case "turn/+:next":
				data = []any{map[string]any{"id": "turn-a", "status": "completed", "items": []any{}, "itemsView": "full"}}
			default:
				panic("cursor changed")
			}
			respond(map[string]any{"data": data, "nextCursor": next})
		case "thread/items/list":
			if pagedImport {
				if v.Params["sortDirection"] != "asc" || v.Params["turnId"] != nil {
					panic("import must read ascending thread-level pages")
				}
				if v.Params["cursor"] == nil {
					passes++
					first := map[string]any{"turnId": "turn-z", "item": map[string]any{"id": "first", "type": "userMessage", "content": []any{map[string]any{"type": "text", "text": "saved first", "text_elements": []any{}}}}}
					respond(map[string]any{"data": []any{first}, "nextCursor": "item/+:next"})
					continue
				}
				if v.Params["cursor"] != "item/+:next" {
					panic("import changed opaque page cursor")
				}
				last := map[string]any{"id": "last", "type": "agentMessage", "text": "saved last"}
				if mode == "import-paged-repeat" {
					last["id"] = "first"
				}
				if mode == "import-paged-drift" && passes%2 == 0 {
					last["text"] = "mutated"
				}
				if mode == "import-paged-unsupported" {
					last = map[string]any{"id": "unsupported", "type": "sleep", "durationMs": 1}
				}
				data := []any{
					map[string]any{"turnId": "turn-z", "item": map[string]any{"id": "answer", "type": "agentMessage", "text": "saved answer"}},
					map[string]any{"turnId": "turn-a", "item": last},
				}
				if mode == "import-paged-rich" {
					data = data[:1]
					for _, item := range []map[string]any{
						{"id": "thought", "type": "reasoning", "content": []any{"retained thought"}, "summary": []any{"separate summary"}},
						{"id": "thought-content-only", "type": "reasoning", "content": []any{"content-only thought"}},
						{"id": "shell", "type": "commandExecution", "command": "printf ok", "cwd": os.Getenv("LOAD_CWD"), "commandActions": []any{}, "status": "completed", "aggregatedOutput": "ok", "exitCode": 0, "durationMs": 1},
						{"id": "no-output", "type": "commandExecution", "command": "true", "cwd": os.Getenv("LOAD_CWD"), "commandActions": []any{}, "status": "completed"},
						{"id": "null-output", "type": "commandExecution", "command": "true", "cwd": os.Getenv("LOAD_CWD"), "commandActions": []any{}, "status": "completed", "aggregatedOutput": nil},
						{"id": "empty-output", "type": "commandExecution", "command": "true", "cwd": os.Getenv("LOAD_CWD"), "commandActions": []any{}, "status": "completed", "aggregatedOutput": ""},
						{"id": "truncated-output", "type": "commandExecution", "command": "no-run", "cwd": os.Getenv("LOAD_CWD"), "commandActions": []any{}, "status": "completed", "aggregatedOutput": "partial", "truncated": true},
						{"id": "mcp", "type": "mcpToolCall", "server": "synthetic", "tool": "lookup", "arguments": map[string]any{"number": 9007199254740993}, "status": "completed", "result": map[string]any{"content": []any{map[string]any{"type": "text", "text": "mcp saved"}}}},
						{"id": "dynamic", "type": "dynamicToolCall", "tool": "lookup", "arguments": nil, "status": "completed", "success": true, "contentItems": []any{map[string]any{"type": "inputText", "text": "dynamic saved"}}},
					} {
						data = append(data, map[string]any{"turnId": "turn-a", "item": item})
					}
				}
				result := map[string]any{"nextCursor": nil, "data": data}
				if mode == "import-paged-omitted" {
					delete(result, "nextCursor")
				} else if mode == "import-paged-loop" {
					result["nextCursor"] = "item/+:next"
				}
				respond(result)
				continue
			}
			if cursorMode {
				if mode == "cursor-empty" || v.Params["turnId"] != nil {
					panic("unexpected bounded history request")
				}
				switch {
				case v.Params["sortDirection"] == "desc" && v.Params["cursor"] == boundary && v.Params["limit"] == float64(1):
					respond(map[string]any{"data": []any{lastItem}, "nextCursor": nil})
				case v.Params["sortDirection"] == "asc" && v.Params["cursor"] == nil:
					if earlyLive {
						live := map[string]any{"id": "early-live", "type": "agentMessage", "text": "live during native history read"}
						send(map[string]any{"method": "item/completed", "params": map[string]any{"threadId": "native-thread", "turnId": "early-live-turn", "completedAtMs": 23, "item": live}})
						if err := os.WriteFile(os.Getenv("LOAD_HISTORY_GATE")+".ready", nil, 0o600); err != nil {
							panic(err)
						}
						waitForHistoryRelease(os.Getenv("LOAD_HISTORY_GATE"))
					}
					first := map[string]any{"turnId": "turn-z", "item": map[string]any{"id": "first", "type": "userMessage", "content": []any{map[string]any{"type": "text", "text": "saved first", "text_elements": []any{}}}}}
					respond(map[string]any{"data": []any{first}, "nextCursor": "item/+:next"})
				case v.Params["sortDirection"] == "asc" && v.Params["cursor"] == "item/+:next":
					data := []any{}
					if mode != "cursor-missing-boundary" && mode != "cursor-early-live-failure" {
						data = append(data, lastItem, map[string]any{"turnId": "later", "item": map[string]any{"id": "outside", "type": "agentMessage", "text": "outside resume boundary"}})
					}
					respond(map[string]any{"data": data, "nextCursor": nil})
				default:
					panic("unexpected history cursor request")
				}
				continue
			}
			if v.Params["sortDirection"] != "asc" {
				panic("must request ascending items")
			}
			tid := v.Params["turnId"].(string)
			var data []any
			var next any
			if tid == "turn-z" {
				switch v.Params["cursor"] {
				case nil:
					data = []any{map[string]any{"turnId": tid, "item": map[string]any{"id": "first", "type": "userMessage", "content": []any{map[string]any{"type": "text", "text": "saved first", "text_elements": []any{}}}}}}
					next = "item/+:next"
				case "item/+:next":
					data = []any{map[string]any{"turnId": tid, "item": map[string]any{"id": "answer", "type": "agentMessage", "text": "saved answer"}}}
				default:
					panic("item cursor changed")
				}
			} else {
				data = []any{map[string]any{"turnId": tid, "item": map[string]any{"id": "last", "type": "agentMessage", "text": "saved last"}}}
			}

			if mode == "rich" && tid == "turn-a" {
				data = []any{}
				for _, item := range []map[string]any{
					{"id": "thought", "type": "reasoning", "content": []any{"retained thought"}, "summary": []any{"separate summary"}},
					{"id": "thought-content-only", "type": "reasoning", "content": []any{"content-only thought"}},
					{"id": "shell", "type": "commandExecution", "command": "printf ok", "cwd": os.Getenv("LOAD_CWD"), "commandActions": []any{}, "status": "completed", "aggregatedOutput": "ok", "exitCode": 0, "durationMs": 1},
					{"id": "no-output", "type": "commandExecution", "command": "true", "cwd": os.Getenv("LOAD_CWD"), "commandActions": []any{}, "status": "completed"},
					{"id": "null-output", "type": "commandExecution", "command": "true", "cwd": os.Getenv("LOAD_CWD"), "commandActions": []any{}, "status": "completed", "aggregatedOutput": nil},
					{"id": "empty-output", "type": "commandExecution", "command": "true", "cwd": os.Getenv("LOAD_CWD"), "commandActions": []any{}, "status": "completed", "aggregatedOutput": ""},
					{"id": "truncated-output", "type": "commandExecution", "command": "no-run", "cwd": os.Getenv("LOAD_CWD"), "commandActions": []any{}, "status": "completed", "aggregatedOutput": "partial", "truncated": true},
					{"id": "mcp", "type": "mcpToolCall", "server": "synthetic", "tool": "lookup", "arguments": map[string]any{"number": 9007199254740993}, "status": "completed", "result": map[string]any{"content": []any{map[string]any{"type": "text", "text": "mcp saved"}}}},
					{"id": "dynamic", "type": "dynamicToolCall", "tool": "lookup", "arguments": nil, "status": "completed", "success": true, "contentItems": []any{map[string]any{"type": "inputText", "text": "dynamic saved"}}},
				} {
					data = append(data, map[string]any{"turnId": tid, "item": item})
				}
			}

			if tid == "turn-a" {
				switch mode {
				case "repeat":
					data = []any{map[string]any{"turnId": tid, "item": map[string]any{"id": "first", "type": "agentMessage", "text": "legitimate repeated native ID"}}}
				case "valid-unsupported":
					data = []any{map[string]any{"turnId": tid, "item": map[string]any{"id": "sleep", "type": "sleep", "durationMs": 1}}}
				case "unsupported":
					data = []any{map[string]any{"turnId": tid, "item": map[string]any{"id": "unsupported", "type": "futureContent", "text": "must not disappear"}}}
				case "parent":
					data = []any{map[string]any{"turnId": "wrong-parent", "item": map[string]any{"id": "last", "type": "agentMessage", "text": "wrong scope"}}}
				case "drift":
					if passes > 1 {
						data = []any{map[string]any{"turnId": tid, "item": map[string]any{"id": "last", "type": "agentMessage", "text": "changed within same second"}}}
					}
				case "omitted":
					respond(map[string]any{"data": data})
					continue
				case "loop":
					next = "item/+:again"
				}
			}
			respond(map[string]any{"data": data, "nextCursor": next})
		case "thread/unsubscribe":
			respond(map[string]any{"status": "unsubscribed"})
		case "turn/start":
			if v.Params["threadId"] != "native-thread" {
				panic("replaced connection")
			}
			turn := map[string]any{"id": "continued", "status": "inProgress", "items": []any{}}
			respond(map[string]any{"turn": turn})
			send(map[string]any{"method": "thread/status/changed", "params": map[string]any{"threadId": "native-thread", "status": map[string]any{"type": "active", "activeFlags": []string{}}}})
			send(map[string]any{"method": "item/completed", "params": map[string]any{"threadId": "native-thread", "turnId": "continued", "completedAtMs": 3, "item": map[string]any{"id": "live", "type": "agentMessage", "text": "same resumed connection"}}})
			send(map[string]any{"method": "thread/status/changed", "params": map[string]any{"threadId": "native-thread", "status": map[string]any{"type": "idle"}}})
			send(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": "native-thread", "turn": map[string]any{"id": "continued", "status": "completed", "items": []any{}}}})
		default:
			panic("unexpected method " + v.Method)
		}
	}
}

func waitForHistoryRelease(path string) {
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		} else if !os.IsNotExist(err) {
			panic(err)
		}
		if time.Now().After(deadline) {
			panic("test did not release the native history response")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
