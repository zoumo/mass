// codexreplay adapts the permission exchange for a legacy Codex recording
// while replaying the rest of the exchange through the Replay library.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync/atomic"

	"github.com/zoumo/mass/superagent/integration/testsupport/recordingtest/replaybridge"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer/rawjson"
)

func main() {
	args := os.Args[1:]
	startup := legacyExchange{client: os.Stdout}
	if len(args) >= 2 && args[0] == "--behavior" {
		startup.behaviorThread = args[1]
		args = args[2:]
	}
	if len(args) < 2 {
		fmt.Fprintln(os.Stderr, "expected receipt path and Replay peer launcher")
		os.Exit(1)
	}
	err := replaybridge.Relay(args[1:], args[0], os.Stderr,
		func(destination io.Writer) error { return startup.forwardInput(os.Stdin, destination) },
		func(source io.Reader) error { return startup.forwardOutput(source, os.Stdout) },
	)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Codex consumer replay:", err)
		os.Exit(1)
	}
}

const readID = "mass-legacy-thread-read"

type legacyExchange struct {
	client         io.Writer
	metadata       atomic.Pointer[rawjson.Value]
	requestID      atomic.Pointer[rawjson.Value]
	behaviorThread string
	reads          atomic.Int64
}

func (b *legacyExchange) forwardInput(source io.Reader, destination io.Writer) error {
	pending := false
	detached := false
	return forwardLines(source, destination, func(frame rawjson.Value) ([]byte, error) {
		method := memberString(frame, "method")
		if strings.HasPrefix(memberString(frame, "id"), readID) {
			return nil, errors.New("reserved Codex replay request ID")
		}
		// Legacy behavior recordings only read metadata after attachment.
		// Answer the additional pre-resume probe from that verified idle snapshot.
		if b.behaviorThread != "" && method == "thread/unsubscribe" {
			detached = true
		}
		if detached && method == "thread/read" {
			id, ok := frame.Member("id")
			params, _ := frame.Member("params")
			turns, _ := params.Member("includeTurns")
			include, err := turns.Bool()
			metadata := b.metadata.Load()
			if !ok || id.Kind() == rawjson.Null || err != nil || include || len(params.Keys()) != 2 || memberString(params, "threadId") != b.behaviorThread || metadata == nil {
				return nil, errors.New("invalid pre-resume thread/read")
			}
			detached = false
			return nil, json.NewEncoder(b.client).Encode(map[string]json.RawMessage{"id": id.Raw(), "result": metadata.Raw()})
		}
		if method == "thread/start" || method == "thread/resume" {
			pending = true
		}
		if pending && (method == "turn/start" || method == "thread/settings/update") {
			params, _ := frame.Member("params")
			threadID := memberString(params, "threadId")
			if threadID == "" || (b.behaviorThread != "" && threadID != b.behaviorThread) {
				return nil, errors.New("invalid Codex replay threadId")
			}
			pending = false
			if err := json.NewEncoder(destination).Encode(map[string]any{
				"id": fmt.Sprint(readID, b.reads.Add(1)), "method": "thread/read",
				"params": map[string]any{"threadId": threadID, "includeTurns": false},
			}); err != nil {
				return nil, err
			}
		}
		if b.behaviorThread != "" || method != "thread/start" {
			return frame.Raw(), nil
		}
		id, hasID := frame.Member("id")
		params, _ := frame.Member("params")
		if !hasID || !b.requestID.CompareAndSwap(nil, &id) ||
			memberString(params, "approvalPolicy") != "on-request" ||
			memberString(params, "approvalsReviewer") != "auto_review" ||
			memberString(params, "sandbox") != "workspace-write" {
			return nil, errors.New("expected one Codex thread/start with autoReview and workspace-write")
		}
		fields := make(map[string]json.RawMessage, len(params.Keys())-3)
		for _, key := range params.Keys() {
			switch key {
			case "approvalPolicy", "approvalsReviewer", "sandbox":
			default:
				value, _ := params.Member(key)
				fields[key] = value.Raw()
			}
		}
		return replace(frame, []string{"params"}, fields)
	})
}

func (b *legacyExchange) forwardOutput(source io.Reader, destination io.Writer) error {
	threadID := b.behaviorThread
	var confirmed int64
	err := forwardLines(source, destination, func(frame rawjson.Value) ([]byte, error) {
		if _, isRequest := frame.Member("method"); isRequest {
			return frame.Raw(), nil
		}
		result, _ := frame.Member("result")
		thread, _ := result.Member("thread")
		if responseID := memberString(frame, "id"); strings.HasPrefix(responseID, readID) {
			status, _ := thread.Member("status")
			if confirmed >= b.reads.Load() || responseID != fmt.Sprint(readID, confirmed+1) ||
				threadID == "" || memberString(thread, "id") != threadID || memberString(status, "type") != "idle" {
				return nil, errors.New("expected recorded idle Codex thread/read for the opened thread")
			}
			b.metadata.Store(&result)
			confirmed++
			return nil, nil
		}
		id, hasID := frame.Member("id")
		threadStartID := b.requestID.Load()
		if !hasID || threadStartID == nil || !rawjson.Equal(id, *threadStartID) {
			return frame.Raw(), nil
		}
		sandbox, _ := result.Member("sandbox")
		if threadID != "" || memberString(thread, "id") == "" || memberString(result, "approvalPolicy") != "on-request" ||
			memberString(result, "approvalsReviewer") != "user" || memberString(sandbox, "type") != "readOnly" {
			return nil, errors.New("expected the recorded Codex thread/start permission response")
		}
		reviewer, err := rawjson.Parse([]byte(`"auto_review"`))
		if err != nil {
			return nil, err
		}
		frame, err = frame.Replace([]string{"result", "approvalsReviewer"}, reviewer)
		if err != nil {
			return nil, err
		}
		threadID = memberString(thread, "id")
		return replace(frame, []string{"result", "sandbox"}, map[string]string{"type": "workspaceWrite"})
	})
	if err == nil && threadID == "" {
		return errors.New("missing Codex thread/start permission response")
	}
	if err == nil && (confirmed == 0 || confirmed != b.reads.Load()) {
		return errors.New("missing Codex thread/read response")
	}
	return err
}

func forwardLines(source io.Reader, destination io.Writer, transform func(rawjson.Value) ([]byte, error)) error {
	lines := replaybridge.ProtocolLines(source)
	for lines.Scan() {
		frame, err := rawjson.Parse(lines.Bytes())
		if err != nil || frame.Kind() != rawjson.Object {
			return errors.New("expected a Codex JSON object")
		}
		line, err := transform(frame)
		if err != nil {
			return err
		}
		if line == nil {
			continue
		}
		if _, err := fmt.Fprintf(destination, "%s\n", line); err != nil {
			return err
		}
	}
	return lines.Err()
}

func memberString(frame rawjson.Value, key string) string {
	field, _ := frame.Member(key)
	value, _ := field.String()
	return value
}

func replace(frame rawjson.Value, path []string, value any) ([]byte, error) {
	body, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	replacement, err := rawjson.Parse(body)
	if err != nil {
		return nil, err
	}
	modified, err := frame.Replace(path, replacement)
	return modified.Raw(), err
}
