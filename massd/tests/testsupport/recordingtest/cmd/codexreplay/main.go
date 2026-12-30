// codexreplay binds fixture identities and adapts legacy protocol exchanges
// before forwarding the captured connection to strict Replay.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/google/uuid"

	"github.com/zoumo/mass/massd/tests/testsupport/recordingtest/replaybridge"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer/rawjson"
)

func main() {
	args := os.Args[1:]
	startup := legacyExchange{client: os.Stdout}
	if len(args) >= 3 && args[0] == "--workspace" {
		startup.localCwd, startup.recordedCwd = args[1], args[2]
		if !filepath.IsAbs(startup.localCwd) || !filepath.IsAbs(startup.recordedCwd) {
			fmt.Fprintln(os.Stderr, "expected absolute local and recorded workspaces")
			os.Exit(1)
		}
		args = args[3:]
	}
	if len(args) >= 2 && args[0] == "--user-ids" {
		if args[1] != "" {
			startup.capturedInputs = strings.Split(args[1], ",")
		}
		startup.bindInputs = true
		args = args[2:]
	}
	if len(args) >= 2 && args[0] == "--behavior" {
		startup.behaviorThread = args[1]
		args = args[2:]
	}
	if len(args) >= 2 && args[0] == "--resume-metadata" {
		if err := startup.loadResumeMetadata(args[1]); err != nil {
			fmt.Fprintln(os.Stderr, "Codex consumer replay:", err)
			os.Exit(1)
		}
		args = args[2:]
	}
	if len(args) > 0 && args[0] == "--workspace-only" {
		startup.workspaceOnly = true
		args = args[1:]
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
	client          io.Writer
	localCwd        string
	recordedCwd     string
	workspaceOnly   bool
	bindInputs      bool
	capturedInputs  []string
	resumeMetadata  *rawjson.Value
	readAfterInject bool
	metadata        atomic.Pointer[rawjson.Value]
	requestID       atomic.Pointer[rawjson.Value]
	behaviorThread  string
	reads           atomic.Int64
}

func (b *legacyExchange) loadResumeMetadata(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	value, err := rawjson.Parse(data)
	if err != nil {
		return err
	}
	delayed, _ := value.Member("readAfterInject")
	b.readAfterInject, err = delayed.Bool()
	if err != nil {
		return err
	}
	result, _ := value.Member("result")
	thread, _ := result.Member("thread")
	status, _ := thread.Member("status")
	if b.behaviorThread == "" || memberString(thread, "id") != b.behaviorThread ||
		memberString(thread, "cwd") != b.recordedCwd || memberString(status, "type") != "idle" {
		return errors.New("resume metadata must describe the recorded idle thread in its workspace")
	}
	result, err = bindCwd(result, b.recordedCwd, b.localCwd, []string{"thread", "cwd"})
	if err != nil {
		return err
	}
	b.resumeMetadata = &result
	return nil
}

func (b *legacyExchange) answerRead(frame rawjson.Value, metadata *rawjson.Value) error {
	id, ok := frame.Member("id")
	params, _ := frame.Member("params")
	turns, _ := params.Member("includeTurns")
	include, err := turns.Bool()
	if !ok || id.Kind() == rawjson.Null || err != nil || include || len(params.Keys()) != 2 ||
		memberString(params, "threadId") != b.behaviorThread || metadata == nil {
		return errors.New("invalid replay thread/read")
	}
	return json.NewEncoder(b.client).Encode(map[string]json.RawMessage{"id": id.Raw(), "result": metadata.Raw()})
}

func (b *legacyExchange) bindInputID(frame rawjson.Value, seen map[string]bool) (rawjson.Value, error) {
	method := memberString(frame, "method")
	if !b.bindInputs || (method != "turn/start" && method != "turn/steer") {
		return frame, nil
	}
	params, _ := frame.Member("params")
	const key = "clientUserMessageId"
	liveID := memberString(params, key)
	if id, err := uuid.Parse(liveID); err != nil || id.String() != liveID || seen[liveID] {
		return rawjson.Value{}, errors.New("expected a distinct generated Codex input attempt ID")
	}
	if len(seen) >= len(b.capturedInputs) {
		return rawjson.Value{}, errors.New("unexpected Codex input attempt")
	}
	captured := b.capturedInputs[len(seen)]
	seen[liveID] = true
	var body []byte
	var err error
	if captured == "-" {
		body, err = omitParams(frame, params, key)
	} else {
		body, err = replace(frame, []string{"params", key}, captured)
	}
	if err != nil {
		return rawjson.Value{}, err
	}
	return rawjson.Parse(body)
}

func bindCwd(frame rawjson.Value, from, to string, paths ...[]string) (rawjson.Value, error) {
	if from == "" || from == to {
		return frame, nil
	}
	for _, path := range paths {
		value := frame
		for _, key := range path {
			value, _ = value.Member(key)
		}
		if text, _ := value.String(); text == from {
			body, err := replace(frame, path, to)
			if err != nil {
				return rawjson.Value{}, err
			}
			frame, err = rawjson.Parse(body)
			if err != nil {
				return rawjson.Value{}, err
			}
		}
	}
	return frame, nil
}

func (b *legacyExchange) forwardInput(source io.Reader, destination io.Writer) error {
	pending := false
	detached := false
	afterResume := false
	seen := make(map[string]bool)
	err := forwardLines(source, destination, func(frame rawjson.Value) ([]byte, error) {
		frame, err := bindCwd(frame, b.localCwd, b.recordedCwd, []string{"params", "cwd"})
		if err != nil {
			return nil, err
		}
		frame, err = b.bindInputID(frame, seen)
		if err != nil || b.workspaceOnly {
			return frame.Raw(), err
		}
		method := memberString(frame, "method")
		if strings.HasPrefix(memberString(frame, "id"), readID) {
			return nil, errors.New("reserved Codex replay request ID")
		}
		if b.behaviorThread != "" && method == "thread/unsubscribe" {
			detached = true
		}
		if detached && method == "thread/read" {
			metadata := b.metadata.Load()
			if b.resumeMetadata != nil {
				metadata = b.resumeMetadata
			}
			detached = false
			return nil, b.answerRead(frame, metadata)
		}
		if afterResume && method == "thread/read" {
			afterResume = false
			if b.readAfterInject {
				return nil, b.answerRead(frame, b.resumeMetadata)
			}
			pending = false
		}
		if method == "thread/start" || method == "thread/resume" {
			pending = true
		}
		if b.behaviorThread != "" && method == "thread/resume" {
			afterResume = b.resumeMetadata != nil
			params, _ := frame.Member("params")
			if page, exists := params.Member("initialTurnsPage"); exists {
				exclude, _ := params.Member("excludeTurns")
				excluded, err := exclude.Bool()
				if err != nil || !excluded || len(page.Keys()) != 2 ||
					memberString(page, "itemsView") != "full" || memberString(page, "sortDirection") != "desc" {
					return nil, errors.New("unexpected initial turns page for legacy Codex resume")
				}
				return omitParams(frame, params, "initialTurnsPage")
			}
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
	if err == nil && b.bindInputs && len(seen) != len(b.capturedInputs) {
		return errors.New("missing Codex input attempts")
	}
	return err
}

func (b *legacyExchange) forwardOutput(source io.Reader, destination io.Writer) error {
	threadID := b.behaviorThread
	var confirmed int64
	err := forwardLines(source, destination, func(frame rawjson.Value) ([]byte, error) {
		frame, err := bindCwd(frame, b.recordedCwd, b.localCwd,
			[]string{"result", "cwd"}, []string{"result", "thread", "cwd"}, []string{"params", "thread", "cwd"})
		if err != nil || b.workspaceOnly {
			return frame.Raw(), err
		}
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
	if b.workspaceOnly {
		return err
	}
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

func omitParams(frame, params rawjson.Value, omitted string) ([]byte, error) {
	fields := make(map[string]json.RawMessage, len(params.Keys())-1)
	for _, field := range params.Keys() {
		if field != omitted {
			value, _ := params.Member(field)
			fields[field] = value.Raw()
		}
	}
	return replace(frame, []string{"params"}, fields)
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
