// The DWS fixture simulates the CLI for process tests. It never connects to DingTalk.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

func main() {
	args := strings.Join(os.Args[1:], " ")
	if args == "--version" {
		if receipt := os.Getenv("DWS_FIXTURE_VERSION_RECEIPT"); receipt != "" {
			record, err := json.Marshal(struct {
				PID, Parent int
				Args        []string
			}{os.Getpid(), os.Getppid(), os.Args[1:]})
			pending := receipt + ".tmp"
			if err != nil || os.WriteFile(pending, record, 0o600) != nil || os.Rename(pending, receipt) != nil {
				os.Exit(2)
			}
			time.Sleep(30 * time.Second)
		}
		fmt.Println("dws version v1.0.64 (test executable)")
		return
	}
	if args == "event consume --help" {
		fmt.Println("--flatten --profile --open-dingtalk-id --group --format")
		return
	}
	if identity(os.Args[1:]) {
		return
	}
	if len(os.Args) > 2 && os.Args[1] == "chat" {
		egress(os.Args[2:])
		return
	}
	if len(os.Args) < 4 || os.Args[1] != "event" || os.Args[2] != "consume" {
		fmt.Fprintln(os.Stderr, "Error: unexpected command")
		os.Exit(2)
	}
	eventKey := os.Args[3]
	command := os.Args[4:]
	path := os.Getenv("DWS_FIXTURE_INPUT")
	mode := os.Getenv("DWS_FIXTURE_MODE")
	selector := ""
	switch eventKey {
	case "user_im_message_receive_o2o_all":
		selector = "direct"
	case "user_im_message_receive_o2o":
		if flag(command, "--open-dingtalk-id") == "self" || mode == "shared" {
			selector = "self"
		}
	case "user_im_message_receive_group":
		selector = flag(command, "--group")
	}
	profile := os.Getenv("DWS_FIXTURE_PROFILE")
	if profile == "" {
		profile = "corp:account"
	}
	if selector == "" || flag(command, "--profile") != profile || flag(command, "--format") != "ndjson" || !strings.Contains(args, " --flatten ") {
		fmt.Fprintln(os.Stderr, "Error: unexpected arguments")
		os.Exit(2)
	}
	if mode == "multi" {
		path = filepath.Join(path, selector+".ndjson")
	}
	if pidPath := os.Getenv("DWS_FIXTURE_PID"); pidPath != "" {
		_ = os.WriteFile(pidPath, fmt.Append(nil, os.Getpid()), 0o600)
	}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	eof := make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, os.Stdin); close(eof) }()
	if mode == "shared" {
		<-stop
		return
	}
	if mode != "not-ready" {
		fmt.Fprintf(os.Stderr, "[event] ready event_key=%s bus_pid=999999 subscribe_id=fixture\n", eventKey)
	}
	if mode == "feed" {
		feed(os.Getenv("DWS_FIXTURE_INPUT"), stop, eof)
		return
	}
	if path != "" {
		for mode == "await-file" {
			if _, err := os.Stat(path); err == nil {
				break
			}
			select {
			case <-stop:
				return
			case <-eof:
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
		f, err := os.Open(path)
		if err != nil {
			os.Exit(2)
		}
		scan := bufio.NewScanner(f)
		for scan.Scan() {
			select {
			case <-stop:
				_ = f.Close()
				return
			case <-eof:
				_ = f.Close()
				return
			case <-time.After(10 * time.Millisecond):
			}
			fmt.Println(scan.Text())
		}
		_ = f.Close()
	}
	if mode == "disconnect" {
		fmt.Fprintln(os.Stderr, "[event] exited — received 0 event(s) (reason: bus_shutdown)")
		return
	}
	select {
	case <-stop:
	case <-eof:
	}
}

func identity(args []string) bool {
	if len(args) < 2 {
		return false
	}
	mode := os.Getenv("DWS_FIXTURE_IDENTITY")
	switch {
	case args[0] == "profile" && args[1] == "list":
		current := "corp:account"
		if mode == "missing_profile" {
			current = ""
		}
		writeResult(map[string]any{"currentProfile": current})
	case args[0] == "contact" && args[1] == "user" && len(args) > 2 && args[2] == "get-self":
		corp, account, ok := strings.Cut(flag(args, "--profile"), ":")
		if !ok || os.Getenv("SUPERAGENT_TRIGGER_TOKEN") != "" {
			os.Exit(2)
		}
		if mode == "mismatch" {
			account = "another"
		}
		openID := "self"
		if mode == "missing_self" {
			openID = ""
		}
		writeResult(map[string]any{"result": []map[string]any{{"orgEmployeeModel": map[string]string{
			"corpId": corp, "userId": account, "openDingTalkId": openID,
		}}}})
	case args[0] == "chat" && args[1] == "+conversation-info":
		conv := os.Getenv("DWS_FIXTURE_SELF_CONVERSATION")
		if conv == "" {
			conv = "CID:a/b%"
		}
		if mode == "missing_conversation" {
			conv = ""
		}
		if flag(args, "--open-dingtalk-id") != "self" || flag(args, "--profile") == "" {
			os.Exit(2)
		}
		writeResult(map[string]any{"result": map[string]any{
			"conversationInfo": map[string]string{"openConversationId": conv},
		}})
	default:
		return false
	}
	return true
}

func feed(dir string, stop <-chan os.Signal, eof <-chan struct{}) {
	for next := 1; ; {
		body, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("event-%03d.json", next)))
		if err == nil {
			fmt.Println(string(body))
			next++
		}
		select {
		case <-stop:
			return
		case <-eof:
			return
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func flag(args []string, name string) string {
	for i, arg := range args {
		if arg == name && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

func messageHistory(args []string) {
	id := flag(args, "--msg-ids")
	if id == "" || !slices.Contains(args, "--no-reactions") || !slices.Contains(args, "--no-threads") {
		os.Exit(2)
	}
	dir := os.Getenv("DWS_FIXTURE_EGRESS")
	var messages []json.RawMessage
	if dir != "" {
		calls, err := os.OpenFile(filepath.Join(dir, "history-calls.ndjson"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
		if err != nil {
			os.Exit(2)
		}
		err = json.NewEncoder(calls).Encode(id)
		_ = calls.Close()
		if err != nil {
			os.Exit(2)
		}
		if filepath.Base(id) == id {
			if data, err := os.ReadFile(filepath.Join(dir, "history-"+id+".json")); err == nil {
				if !json.Valid(data) {
					os.Exit(2)
				}
				messages = append(messages, json.RawMessage(data))
			}
		}
	}
	writeResult(map[string]any{"complete": true, "foundCount": len(messages), "messages": messages})
}

func egress(args []string) {
	if args[len(args)-1] == "--help" {
		fmt.Println("--open-dingtalk-id --content --idempotency-key --profile --format --open-task-id --message-id --ref-sender --group --yes --conversation-id --msg-id --msg-ids --emoji")
		return
	}
	if flag(args, "--profile") != "corp:account" || flag(args, "--format") != "json" {
		os.Exit(2)
	}
	if args[0] == "+messages-mget" {
		messageHistory(args)
		return
	}
	dir := os.Getenv("DWS_FIXTURE_EGRESS")
	if dir == "" {
		os.Exit(2)
	}
	if args[0] == "+messages-add-emoji" || args[0] == "+messages-remove-emoji" || args[0] == "message" && args[1] == "list-emotion-replies" {
		reaction(dir, args)
		return
	}
	f, err := os.OpenFile(filepath.Join(dir, "calls.ndjson"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		os.Exit(2)
	}
	err = json.NewEncoder(f).Encode(args)
	_ = f.Close()
	if err != nil {
		os.Exit(2)
	}
	switch args[0] {
	case "+messages-query-send-status":
		task := flag(args, "--open-task-id")
		if !strings.HasPrefix(task, "task-send_") || filepath.Base(task) != task {
			os.Exit(2)
		}
		if body, err := os.ReadFile(filepath.Join(dir, task+".json")); err == nil {
			fmt.Println(string(body))
		} else {
			writeResult(map[string]any{"success": true, "openTaskId": task, "result": map[string]string{"sendStatus": "PENDING"}})
		}
	case "+messages-reply":
		attempt := flag(args, "--idempotency-key")
		if !strings.HasPrefix(attempt, "send_") || flag(args, "--group") == "" || flag(args, "--message-id") == "" ||
			flag(args, "--ref-sender") == "" || flag(args, "--content") == "" {
			os.Exit(2)
		}
		if body, err := os.ReadFile(filepath.Join(dir, "send-result.json")); err == nil {
			fmt.Println(string(body))
			return
		}
		writeResult(map[string]any{
			"ok": true, "result": map[string]any{"success": true, "result": map[string]string{"openTaskId": "task-" + attempt}},
			"sendReceipt": map[string]string{"openTaskId": "task-" + attempt},
		})
	default:
		os.Exit(2)
	}
}

type emojiReaction struct {
	Emoji string   `json:"emoji"`
	Users []string `json:"replyUsers"`
}

func reaction(dir string, args []string) {
	read := flag(args, "--msg-ids")
	message := read
	if message == "" {
		message = flag(args, "--msg-id")
	}
	if message == "" || filepath.Base(message) != message {
		os.Exit(2)
	}
	path := filepath.Join(dir, "reaction-"+message+".json")
	emotions := []emojiReaction{}
	if raw, err := os.ReadFile(path); err == nil {
		if json.Unmarshal(raw, &emotions) != nil {
			os.Exit(2)
		}
	}
	_, displayNamesErr := os.Stat(filepath.Join(dir, "reaction-display-names-"+message))
	if read != "" {
		rows := make([]map[string]any, 0, len(emotions))
		for _, emotion := range emotions {
			users := make([]any, 0, len(emotion.Users))
			for _, user := range emotion.Users {
				if displayNamesErr == nil {
					users = append(users, "DingTalk Display Name")
				} else {
					users = append(users, map[string]string{"openDingTalkId": user})
				}
			}
			rows = append(rows, map[string]any{"emoji": emotion.Emoji, "replyUsers": users})
		}
		writeResult(map[string]any{"success": true, "result": map[string]any{
			"messages": []map[string]any{{"openMessageId": message, "emotionReplyList": rows}},
		}})
		return
	}
	emoji, remove := flag(args, "--emoji"), args[0] == "+messages-remove-emoji"
	if (emoji != "思考" && emoji != "Done") || flag(args, "--conversation-id") == "" || !slices.Contains(args, "--yes") {
		os.Exit(2)
	}
	if _, err := os.Stat(filepath.Join(dir, "block-reaction-"+message)); err == nil {
		os.Exit(1)
	}
	if remove {
		if _, err := os.Stat(filepath.Join(dir, "block-reaction-remove-"+message)); err == nil {
			os.Exit(1)
		}
	}
	i := slices.IndexFunc(emotions, func(r emojiReaction) bool { return r.Emoji == emoji })
	switch {
	case remove && i >= 0:
		emotions[i].Users = slices.DeleteFunc(emotions[i].Users, func(user string) bool { return user == "self" })
		if len(emotions[i].Users) == 0 {
			emotions = slices.Delete(emotions, i, i+1)
		}
	case !remove && i < 0:
		emotions = append(emotions, emojiReaction{Emoji: emoji, Users: []string{"self"}})
	case !remove && !slices.Contains(emotions[i].Users, "self"):
		emotions[i].Users = append(emotions[i].Users, "self")
	}
	payload, err := json.Marshal(emotions)
	if err != nil || os.WriteFile(path+".next", payload, 0o600) != nil {
		os.Exit(2)
	}
	if err := os.Rename(path+".next", path); err != nil {
		os.Exit(2)
	}
	if displayNamesErr == nil {
		writeResult(map[string]any{"success": true, "result": map[string]any{"retryable": false}})
		return
	}
	// The write applied, but the CLI acknowledgement was lost.
	os.Exit(1)
}

func writeResult(result any) {
	if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
		os.Exit(2)
	}
}
