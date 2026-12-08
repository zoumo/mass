package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/zoumo/mass/massd/tests/testdata/integration/clipeer"
)

func claude() {
	log, err := os.OpenFile(os.Getenv("LOAD_EVIDENCE"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		panic(err)
	}
	defer log.Close()
	record := func(event string, fields map[string]any) {
		fields["event"] = event
		fields["pid"] = os.Getpid()
		if err := json.NewEncoder(log).Encode(fields); err != nil {
			panic(err)
		}
	}
	opened := map[string]any{"args": os.Args[1:]}
	if os.Getenv("LOAD_SCOPED") == "1" {
		opened["home"] = os.Getenv("HOME")
		if configDir, ok := os.LookupEnv("CLAUDE_CONFIG_DIR"); ok {
			opened["configDir"] = configDir
		}
		if hostOnly, ok := os.LookupEnv("MASS_NATIVE_HOST_ONLY"); ok {
			opened["hostOnly"] = hostOnly
		}
	}
	record("opened", opened)
	defer record("released", map[string]any{})
	id := os.Getenv("LOAD_ID")
	resumed := false
	for _, arg := range os.Args[1:] {
		if arg == "--resume="+id {
			resumed = true
		}
	}
	if !resumed {
		panic("must resume requested identity")
	}
	record("resumed", map[string]any{"id": id})
	enc := json.NewEncoder(os.Stdout)
	send := func(v any) {
		if err := enc.Encode(v); err != nil {
			panic(err)
		}
	}
	n := 0
	var link string
	complete := func() {
		message := map[string]any{"type": "assistant", "session_id": id, "user_message_uuid": link, "message": map[string]any{"id": fmt.Sprintf("live-%d", n), "role": "assistant", "content": []any{map[string]any{"type": "text", "text": "same retained connection", "apiBlockIndex": 0}}}}
		result := map[string]any{"type": "result", "subtype": "success", "session_id": id, "uuid": fmt.Sprintf("result-%d", n), "user_message_uuid": link}
		if link == "" || os.Getenv("LOAD_MODE") == "unlinked" {
			delete(message, "user_message_uuid")
			delete(result, "user_message_uuid")
		}
		send(message)
		send(result)
		state := "idle"
		if os.Getenv("LOAD_MODE") == "unlinked" {
			// A result alone has no state authority. Keep native work running
			// until an explicit interrupt produces a native idle observation.
			state = "running"
		}
		send(map[string]any{"type": "system", "subtype": "session_state_changed", "session_id": id, "state": state})
	}

	scan := bufio.NewScanner(os.Stdin)
	for scan.Scan() {
		var v map[string]any
		if err := json.Unmarshal(scan.Bytes(), &v); err != nil {
			panic(err)
		}
		switch v["type"] {
		case "control_request":
			r := v["request"].(map[string]any)
			cwd, _ := os.Getwd()
			if reply, ok := clipeer.StatusReply(v, id, cwd); ok {
				send(reply)
				continue
			}
			send(clipeer.StartupReply(r["subtype"].(string), v["request_id"]))
			switch r["subtype"] {
			case "initialize":
				cwd, _ := os.Getwd()
				send(map[string]any{"type": "system", "subtype": "init", "session_id": id, "cwd": cwd})
				send(map[string]any{"type": "system", "subtype": "session_state_changed", "session_id": id, "state": "idle"})
			case "interrupt":
				send(map[string]any{"type": "result", "subtype": "success", "session_id": id, "user_message_uuid": link})
				send(map[string]any{"type": "system", "subtype": "session_state_changed", "session_id": id, "state": "idle"})
			}
		case "user":
			n++
			link, _ = v["uuid"].(string)
			if v["priority"] != "next" || v["shouldQuery"] != true {
				panic("missing native start-or-steer options")
			}
			record("input", map[string]any{"uuid": link, "input": n, "content": v["message"].(map[string]any)["content"]})
			send(map[string]any{"type": "control_request", "user_message_uuid": link, "request_id": fmt.Sprintf("approval-%d", n), "request": map[string]any{"subtype": "can_use_tool", "tool_name": "Bash", "input": map[string]any{"command": "echo synthetic"}, "tool_use_id": fmt.Sprintf("tool-live-%d", n)}})
		case "control_response":
			response := v["response"].(map[string]any)
			if response["request_id"] != fmt.Sprintf("approval-%d", n) || response["subtype"] != "success" {
				panic("wrong current answer")
			}
			body := response["response"].(map[string]any)
			if body["behavior"] != "allow" {
				panic("not allowed")
			}
			record("answer", map[string]any{"uuid": link, "input": n, "behavior": body["behavior"]})
			complete()
		default:
			panic("unexpected frame " + strings.TrimSpace(string(scan.Bytes())))
		}
	}
	if err := scan.Err(); err != nil {
		panic(err)
	}
}
