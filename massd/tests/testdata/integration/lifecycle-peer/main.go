// Synthetic native protocol boundary. No tools, models, or user data are used.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/zoumo/mass/massd/tests/testdata/integration/clipeer"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

func main() {
	if clipeer.Version() {
		return
	}
	pidPath := os.Getenv("PEER_PID")
	if os.Getenv("PEER_CONTROL") == "overload" {
		pidPath += "." + strconv.Itoa(os.Getpid())
	}
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		panic(err)
	}
	enc := json.NewEncoder(os.Stdout)
	var audit *json.Encoder
	if os.Getenv("PEER_CONTROL") == "external-resume" {
		file, err := os.OpenFile(pidPath+".calls", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			panic(err)
		}
		defer file.Close()
		audit = json.NewEncoder(file)
	}
	record := func(method string, params any) {
		if audit != nil {
			if err := audit.Encode(map[string]any{"method": method, "params": params, "pid": os.Getpid()}); err != nil {
				panic(err)
			}
		}
	}
	record("process/start", map[string]int{"ppid": os.Getppid()})
	send := func(v any) {
		if err := enc.Encode(v); err != nil {
			panic(err)
		}
	}
	notify := func(method string, params any) { send(map[string]any{"method": method, "params": params}) }
	if os.Getenv("PEER_KIND") == "claude" {
		claude(send)
		return
	}
	threads, interrupts := 0, 0
	turns := 0
	threadCwds := map[string]any{}
	// A replacement peer must answer thread/read before resume supplies cwd.
	// Keep metadata outside the overload cleanup's owned-pid.* glob.
	threadsPath := filepath.Join(filepath.Dir(pidPath), "threads-"+filepath.Base(pidPath)+".json")
	if data, err := os.ReadFile(threadsPath); err == nil {
		if err := json.Unmarshal(data, &threadCwds); err != nil {
			panic(err)
		}
	} else if !os.IsNotExist(err) {
		panic(err)
	}
	latestTurns := map[string]map[string]any{}
	scan := bufio.NewScanner(os.Stdin)
	for scan.Scan() {
		var v struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.Unmarshal(scan.Bytes(), &v); err != nil {
			panic(err)
		}
		// The SDK owns answers to server requests. A response has no method and
		// must not be mistaken for an unexpected native request.
		if v.Method == "" {
			if v.ID == "old-approval" {
				record("approval/answer", nil)
			}
			continue
		}
		if os.Getenv("PEER_CONTROL") == "exit-on-"+v.Method {
			file, err := os.OpenFile(pidPath+".exits", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
			if err != nil {
				panic(err)
			}
			if _, err := fmt.Fprintln(file, v.Method); err != nil {
				panic(err)
			}
			if err := file.Close(); err != nil {
				panic(err)
			}
			return
		}
		respond := func(result any) { send(map[string]any{"id": v.ID, "result": result}) }
		switch v.Method {
		case "initialize":
			respond(map[string]any{"userAgent": "synthetic", "codexHome": "/synthetic", "platformFamily": "unix", "platformOs": "linux"})
		case "initialized":
		case "config/read":
			respond(testpeer.CodexConfigReadResult())
		case "thread/name/set":
			respond(map[string]any{})
		case "thread/inject_items":
			for _, item := range v.Params["items"].([]any) {
				record(v.Method, map[string]any{"threadId": v.Params["threadId"], "role": item.(map[string]any)["role"]})
			}
			respond(map[string]any{})
		case "thread/start", "thread/resume":
			threads++
			id := "healthy"
			if threads == 2 {
				id = "damaged"
			}
			if v.Method == "thread/resume" {
				id = v.Params["threadId"].(string)
			}
			record(v.Method, map[string]string{"threadId": id})
			threadCwds[id] = v.Params["cwd"]
			if v.Method == "thread/start" {
				data, err := json.Marshal(threadCwds)
				if err != nil {
					panic(err)
				}
				if err := os.WriteFile(threadsPath, data, 0o600); err != nil {
					panic(err)
				}
			}
			respond(map[string]any{"thread": map[string]any{"id": id, "sessionId": id, "turns": []any{}, "cliVersion": "synthetic", "createdAt": 1, "updatedAt": 1, "cwd": v.Params["cwd"], "ephemeral": false, "modelProvider": "synthetic", "preview": "", "projectId": nil, "source": "appServer", "status": map[string]any{"type": "idle"}}, "approvalPolicy": "never", "approvalsReviewer": "user", "cwd": v.Params["cwd"], "model": "synthetic", "modelProvider": "synthetic", "sandbox": map[string]any{"type": "dangerFullAccess"}})
			notify("thread/status/changed", map[string]any{"threadId": id, "status": map[string]any{"type": "idle"}})
		case "thread/read":
			id := v.Params["threadId"].(string)
			record(v.Method, map[string]string{"threadId": id})
			respond(map[string]any{"thread": map[string]any{"id": id, "sessionId": id, "turns": []any{}, "cliVersion": "synthetic", "createdAt": 1, "updatedAt": 1, "cwd": threadCwds[id], "ephemeral": false, "modelProvider": "synthetic", "preview": "", "projectId": nil, "source": "appServer", "status": map[string]any{"type": "idle"}}})
		case "thread/turns/list":
			data := []any{}
			if latest := latestTurns[v.Params["threadId"].(string)]; latest != nil {
				data = append(data, latest)
			}
			respond(map[string]any{"data": data, "nextCursor": nil})
		case "thread/unsubscribe":
			status := "unsubscribed"
			if v.Params["threadId"] == "damaged" && os.Getenv("PEER_CONTROL") != "overload" && audit == nil {
				status = "unverified-release"
			}
			respond(map[string]any{"status": status})
			if os.Getenv("PEER_CONTROL") == "overload" {
				notify("thread/closed", map[string]any{"threadId": v.Params["threadId"]})
			}
		case "turn/start":
			id := v.Params["threadId"].(string)
			turnID := "native-turn-" + id
			if audit != nil {
				turns++
				turnID = fmt.Sprintf("%d-%d", os.Getpid(), turns)
			}
			turn := map[string]any{"id": turnID, "status": "inProgress", "items": []any{}}
			respond(map[string]any{"turn": turn})
			notify("thread/status/changed", map[string]any{"threadId": id, "status": map[string]any{"type": "active", "activeFlags": []string{}}})
			notify("turn/started", map[string]any{"threadId": id, "turn": turn})
			if audit != nil {
				latestTurns[id] = turn
				externalResumeTurn(send, notify, record, id, turn, threadCwds[id], v.Params["input"])
				continue
			}
			if os.Getenv("PEER_CONTROL") == "write-failure" {
				closedInput(func() {
					notify("item/completed", map[string]any{"threadId": id, "turnId": turnID, "completedAtMs": 1, "item": map[string]any{"id": "write-fault-ready", "type": "agentMessage", "text": "native input pipe closed"}})
				})
			}
			if os.Getenv("PEER_CONTROL") == "overload" {
				n := 1
				mixed := os.Getenv("PEER_OVERLOAD_MIXED") == "1"
				if id == "damaged" {
					n = 160
					if mixed {
						n = 96
					}
				}
				for i := range n {
					if mixed {
						notify("item/plan/delta", map[string]any{"threadId": id, "turnId": turnID, "itemId": "plan", "delta": "synthetic pressure"})
					}
					notify("item/completed", map[string]any{"threadId": id, "turnId": turnID, "item": map[string]any{"id": fmt.Sprintf("final-%d", i), "type": "agentMessage", "text": "complete synthetic fact"}, "completedAtMs": 1})
				}
				notify("thread/status/changed", map[string]any{"threadId": id, "status": map[string]any{"type": "idle"}})
				notify("turn/completed", map[string]any{"threadId": id, "turn": map[string]any{"id": turnID, "status": "completed", "items": []any{}}})
				continue
			}
			if id == "damaged" {
				for i := range 160 {
					notify("item/completed", map[string]any{"threadId": id, "turnId": turnID, "item": map[string]any{"id": fmt.Sprintf("final-%d", i), "type": "agentMessage", "text": "accepted before close"}, "completedAtMs": 1})
				}
				notify("thread/status/changed", map[string]any{"threadId": id, "status": map[string]any{"type": "idle"}})
				notify("turn/completed", map[string]any{"threadId": id, "turn": map[string]any{"id": turnID, "status": "completed", "items": []any{}}})
				send(map[string]any{"id": "queued-question", "method": "item/tool/requestUserInput", "params": map[string]any{"threadId": id, "turnId": turnID, "itemId": "late-question", "questions": []any{map[string]any{"id": "format", "header": "Format", "question": "Which format?", "isOther": false, "isSecret": false, "options": []any{map[string]any{"label": "json", "description": "JSON"}}}}}})
				// Malformed supported notification: the original protocol failure
				// must remain separate from the unknown unsubscribe result.
				notify("item/completed", map[string]any{"threadId": id, "turnId": turnID, "completedAtMs": 1})
			}
		case "turn/interrupt":
			if v.Params["threadId"] != "healthy" || v.Params["turnId"] != "native-turn-healthy" {
				panic("wrong native cancellation target")
			}
			interrupts++
			if interrupts == 1 && os.Getenv("PEER_CONTROL") == "unknown" {
				notify("item/completed", map[string]any{"threadId": "healthy", "turnId": "native-turn-healthy", "completedAtMs": 1, "item": map[string]any{"id": "interrupt-admitted", "type": "agentMessage", "text": "interrupt admitted; no acknowledgment"}})
			} else if interrupts > 1 || os.Getenv("PEER_CONTROL") == "rejected" {
				send(map[string]any{"id": v.ID, "error": map[string]any{"code": -32000, "message": "duplicate interrupt"}})
			} else {
				respond(map[string]any{})
			}
		default:
			record("unexpected/"+v.Method, nil)
			panic("unexpected method: " + v.Method)
		}
	}
}

func externalResumeTurn(send func(any), notify, record func(string, any), id string, turn map[string]any, cwd, input any) {
	turnID := turn["id"].(string)
	var text string
	for _, entry := range input.([]any) {
		if block := entry.(map[string]any); block["type"] == "text" {
			text, _ = block["text"].(string)
			break
		}
	}
	record("turn/start", map[string]string{"threadId": id, "text": text})
	if text == "hold after tool" {
		record("tool/executed", map[string]string{"threadId": id})
		notify("item/completed", map[string]any{
			"threadId": id, "turnId": turnID, "completedAtMs": 1,
			"item": map[string]any{"id": "old-tool", "type": "commandExecution", "command": "synthetic tool", "cwd": cwd, "status": "completed", "aggregatedOutput": "fixture effect", "exitCode": 0, "commandActions": []any{}},
		})
		notify("thread/status/changed", map[string]any{"threadId": id, "status": map[string]any{"type": "active", "activeFlags": []string{"waitingOnApproval"}}})
		send(map[string]any{
			"id": "old-approval", "method": "item/commandExecution/requestApproval",
			"params": map[string]any{"threadId": id, "turnId": turnID, "itemId": "pending-tool", "startedAtMs": 2},
		})
		return
	}
	notify("item/completed", map[string]any{
		"threadId": id, "turnId": turnID, "completedAtMs": 1,
		"item": map[string]any{"id": turnID + "-reply", "type": "agentMessage", "text": "reply: " + text},
	})
	turn["status"] = "completed"
	notify("thread/status/changed", map[string]any{"threadId": id, "status": map[string]any{"type": "idle"}})
	notify("turn/completed", map[string]any{"threadId": id, "turn": turn})
}

func claude(send func(any)) {
	sessionID := "77777777-7777-4777-8777-777777777777"
	cwd, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	for _, arg := range os.Args[1:] {
		if value, ok := strings.CutPrefix(arg, "--session-id="); ok {
			sessionID = value
		}
		if value, ok := strings.CutPrefix(arg, "--resume="); ok {
			sessionID = value
		}
	}
	if clipeer.AwaitingClaim() {
		sessionID = uuid.NewString()
	}
	interrupts := 0
	inputs := 0
	scan := bufio.NewScanner(os.Stdin)
	for scan.Scan() {
		var v struct {
			Type    string `json:"type"`
			ID      string `json:"request_id"`
			Request struct {
				Subtype string `json:"subtype"`
				CWD     string `json:"cwd"`
			} `json:"request"`
		}
		if err := json.Unmarshal(scan.Bytes(), &v); err != nil {
			panic(err)
		}
		if v.Type == "user" {
			inputs++
			send(map[string]any{"type": "system", "subtype": "session_state_changed", "session_id": sessionID, "state": "running"})
			if os.Getenv("PEER_CONTROL") == "targets" {
				if inputs == 3 || inputs == 5 {
					send(map[string]any{"type": "system", "subtype": "session_state_changed", "session_id": sessionID, "state": "idle"})
				}
				continue
			}
			send(map[string]any{"type": "stream_event", "session_id": sessionID, "event": map[string]any{"type": "message_start", "message": map[string]any{"id": "active", "role": "assistant", "content": []any{}}}})
			if os.Getenv("PEER_CONTROL") == "write-failure" {
				closedInput(func() {
					send(map[string]any{"type": "assistant", "session_id": sessionID, "message": map[string]any{"id": "write-fault-ready", "role": "assistant", "content": []any{map[string]any{"type": "text", "text": "native input pipe closed", "apiBlockIndex": 0}}}})
				})
			}
			if os.Getenv("PEER_CONTROL") == "overload" {
				n := 1
				mixed := os.Getenv("PEER_OVERLOAD_MIXED") == "1"
				if filepath.Base(cwd) == "damaged" {
					n = 160
					if mixed {
						n = 96
					}
				}
				for i := range n {
					if mixed {
						send(map[string]any{"type": "stream_event", "session_id": sessionID, "event": map[string]any{"type": "message_delta", "delta": map[string]any{"syntheticPressure": i}}})
					}
					send(map[string]any{"type": "assistant", "session_id": sessionID, "message": map[string]any{"id": fmt.Sprintf("final-%d", i), "role": "assistant", "content": []any{map[string]any{"type": "text", "text": "complete synthetic fact", "apiBlockIndex": 0}}}})
				}
				send(map[string]any{"type": "result", "subtype": "success", "session_id": sessionID, "is_error": false, "result": "settled"})
				send(map[string]any{"type": "system", "subtype": "session_state_changed", "session_id": sessionID, "state": "idle"})
				continue
			}
			if os.Getenv("PEER_CONTROL") == "eof" {
				send(map[string]any{"type": "result", "subtype": "success", "session_id": sessionID, "is_error": false, "result": "settled"})
				send(map[string]any{"type": "system", "subtype": "session_state_changed", "session_id": sessionID, "state": "idle"})
				for i := range 160 {
					send(map[string]any{"type": "assistant", "session_id": sessionID, "message": map[string]any{"id": fmt.Sprintf("final-%d", i), "role": "assistant", "content": []any{map[string]any{"type": "text", "text": "accepted before EOF", "apiBlockIndex": 0}}}})
				}
				// The SDK answers unsupported controls independently of Receive.
				// Its reply proves all preceding native frames were admitted.
				send(map[string]any{"type": "control_request", "request_id": "drain-barrier", "request": map[string]any{"subtype": "synthetic_barrier"}})
			}
			continue
		}
		if v.Type == "control_response" && os.Getenv("PEER_CONTROL") == "eof" {
			return
		}
		if v.Type != "control_request" {
			panic("unexpected Claude frame")
		}
		if v.Request.Subtype == "claim_session" {
			if v.Request.CWD == "" {
				panic("claim_session has no working directory")
			}
			send(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": v.ID, "response": map[string]any{"status": "ok", "session_id": sessionID, "cwd": v.Request.CWD}}})
			continue
		}
		if v.Request.Subtype == "interrupt" {
			interrupts++
			if os.Getenv("PEER_CONTROL") == "targets" {
				expected := 1
				if os.Getenv("PEER_CANCEL_A") == "true" {
					if interrupts == 1 && inputs == 1 {
						send(clipeer.StartupReply(v.Request.Subtype, v.ID))
						continue
					}
					expected++
				}
				if interrupts != expected || inputs != 4 {
					panic("unexpected interrupt target")
				}
				if err := os.WriteFile(os.Getenv("PEER_ADMITTED"), []byte("B"), 0o600); err != nil {
					panic(err)
				}
				if os.Getenv("PEER_UNKNOWN") != "true" {
					send(clipeer.StartupReply(v.Request.Subtype, v.ID))
				}
				continue
			}
			if interrupts == 1 && os.Getenv("PEER_CONTROL") == "unknown" {
				send(map[string]any{"type": "assistant", "session_id": sessionID, "message": map[string]any{"id": "interrupt-admitted", "role": "assistant", "content": []any{map[string]any{"type": "text", "text": "interrupt admitted; no acknowledgment", "apiBlockIndex": 0}}}})
				continue
			}
			if interrupts > 1 || os.Getenv("PEER_CONTROL") == "rejected" {
				send(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "error", "request_id": v.ID, "error": "native interrupt rejected"}})
				continue
			}
		}
		send(clipeer.StartupReply(v.Request.Subtype, v.ID))
		if v.Request.Subtype == "initialize" {
			cwd, err := os.Getwd()
			if err != nil {
				panic(err)
			}
			send(map[string]any{"type": "system", "subtype": "init", "claude_code_version": clipeer.VersionNumber, "session_id": sessionID, "cwd": cwd, "model": "synthetic", "tools": []any{}})
			send(map[string]any{"type": "system", "subtype": "session_state_changed", "session_id": sessionID, "state": "idle"})
		}
	}
}

func closedInput(ready func()) {
	if err := os.Stdin.Close(); err != nil {
		panic(err)
	}
	ready()
	// Keep stdout alive so the next control fails at the write boundary rather
	// than racing a native EOF. The test owns and reaps this synthetic process.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	<-sig
}
