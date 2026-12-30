// claudereplay binds Claude's live workspace and user UUID to the corresponding
// values expected by strict replay of a consumer recording.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zoumo/mass/massd/tests/testsupport/recordingtest/replaybridge"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer/rawjson"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer/replay"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer/scenario"
)

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "Claude consumer replay:", err)
		os.Exit(1)
	}
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) > 0 && args[0] == "--observe-effort" {
		if len(args) < 3 {
			return errors.New("expected effort observation receipt path and native launcher")
		}
		observation := replaybridge.NewEffortObservation()
		return replaybridge.Relay(args[2:], args[1], stderr,
			func(destination io.Writer) error { return observation.ForwardInput(stdin, destination) },
			func(source io.Reader) error { return observation.ForwardOutput(source, stdout) },
		)
	}
	legacyPermissions := len(args) > 0 && args[0] == "--legacy-permissions"
	if legacyPermissions {
		args = args[1:]
	}
	var binding replayBinding
	behavior := len(args) > 0 && args[0] == "--behavior"
	if behavior {
		args = args[1:]
	}
	if behavior && len(args) >= 3 && args[0] == "--init-version" {
		binding.recordedVersion, binding.replayVersion = args[1], args[2]
		if binding.recordedVersion == "" || binding.replayVersion == "" {
			return errors.New("expected captured and simulated Claude init versions")
		}
		args = args[3:]
	}
	if behavior && len(args) > 0 && args[0] == "--pace-permission-request" {
		if len(args) < 2 || !filepath.IsAbs(args[1]) {
			return errors.New("expected an absolute recording path for output timing")
		}
		file, err := os.Open(args[1])
		if err != nil {
			return err
		}
		defer file.Close()
		binding.outputDelays, err = recordedPermissionDelays(file)
		if err != nil {
			return err
		}
		args = args[2:]
	}
	if len(args) > 0 && args[0] == "--workspace" {
		if len(args) < 5 || !filepath.IsAbs(args[1]) || (!behavior || args[2] != "") && !filepath.IsAbs(args[2]) || (!behavior || args[3] != "") && !filepath.IsAbs(args[3]) || (!behavior || args[4] != "") && !filepath.IsAbs(args[4]) {
			return errors.New("expected absolute paths for live workspace, captured claim request, claim response and system init")
		}
		binding.cwd = workspaceBinding{live: args[1], requestCWD: args[2], responseCWD: args[3], initCWD: args[4]}
		args = args[5:]
	}
	if behavior && len(args) >= 2 && args[0] == "--status-cwd" {
		if binding.cwd.live == "" || !filepath.IsAbs(args[1]) {
			return errors.New("expected absolute live and captured status workspaces")
		}
		binding.cwd.statusCWD = args[1]
		args = args[2:]
	}
	if len(args) >= 2 && args[0] == "--subscription-ready" {
		if !filepath.IsAbs(args[1]) {
			return errors.New("expected an absolute subscription readiness path")
		}
		binding.subscriptionReady = args[1]
		args = args[2:]
	}
	if len(args) < 3 {
		return errors.New("expected captured UUID, receipt path and Replay peer launcher")
	}
	binding.captured = []string{args[0]}
	if behavior {
		binding.captured = []string{}
		if args[0] != "" {
			binding.captured = strings.Split(args[0], ",")
		}
	}
	for _, id := range binding.captured {
		if (behavior || id != "") && !replay.ValidClaudeUserUUID(id) {
			return errors.New("capture requires a canonical v4 UUID")
		}
	}

	launcher := args[2:]
	if legacyPermissions {
		if err := testpeer.ValidateClaudePermissionArgs(launcher[1:], testpeer.ClaudeAutoReviewMode, testpeer.ClaudeAutoReviewSandbox); err != nil {
			return err
		}
		client := &serializedWriter{destination: stdout}
		stdout = client
		binding.settings = json.NewEncoder(client)
	}
	return replaybridge.Relay(launcher, args[1], stderr,
		func(destination io.Writer) error { return binding.forwardInput(stdin, destination) },
		func(source io.Reader) error { return binding.forwardOutput(source, stdout) },
	)
}

type serializedWriter struct {
	mu          sync.Mutex
	destination io.Writer
}

func (w *serializedWriter) Write(line []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.destination.Write(line)
}

type replayBinding struct {
	captured          []string
	live              sync.Map // captured UUID to live rawjson.Value
	inputCount        int
	settings          *json.Encoder
	cwd               workspaceBinding
	subscriptionReady string
	outputDelays      []time.Duration
	recordedVersion   string
	replayVersion     string
}

type workspaceBinding struct {
	live        string
	requestCWD  string
	responseCWD string
	initCWD     string
	requestID   atomic.Pointer[string]
	statusCWD   string
	statusID    atomic.Pointer[string]
	sessionID   string // Owned by the output relay.
}

func (b *workspaceBinding) bindRequest(frame, request rawjson.Value) (rawjson.Value, error) {
	id := memberString(frame, "request_id")
	if id == "" || memberString(request, "cwd") != b.live {
		return rawjson.Value{}, errors.New("claim_session request must name the live workspace and have a request ID")
	}
	mapped, err := replaceString(frame, []string{"request", "cwd"}, b.requestCWD)
	if err != nil {
		return rawjson.Value{}, err
	}
	// Publish the request ID before forwarding so the response relay can match it.
	if !b.requestID.CompareAndSwap(nil, &id) {
		return rawjson.Value{}, errors.New("consumer recording expects one Claude claim_session request")
	}
	return mapped, nil
}

func (b *workspaceBinding) bindResponse(frame rawjson.Value) (rawjson.Value, error) {
	id := b.requestID.Load()
	response, _ := frame.Member("response")
	if statusID := b.statusID.Load(); statusID != nil && memberString(response, "request_id") == *statusID {
		if memberString(response, "subtype") != "success" {
			return rawjson.Value{}, errors.New("captured Claude status probe must succeed")
		}
		return b.bindStatus(frame, response)
	}
	if id == nil || memberString(response, "request_id") != *id || memberString(response, "subtype") != "success" {
		return frame, nil
	}
	result, _ := response.Member("response")
	sessionID := memberString(result, "session_id")
	if sessionID == "" || memberString(result, "status") != "ok" || memberString(result, "cwd") != b.responseCWD {
		return rawjson.Value{}, errors.New("claim_session response must confirm the captured cwd")
	}
	b.sessionID = sessionID
	return replaceString(frame, []string{"response", "response", "cwd"}, b.live)
}

func (b *workspaceBinding) bindStatus(frame, response rawjson.Value) (rawjson.Value, error) {
	result, _ := response.Member("response")
	sectionData, _ := result.Member("sections")
	var sections []map[string]json.RawMessage
	if err := json.Unmarshal(sectionData.Raw(), &sections); err != nil {
		return rawjson.Value{}, errors.New("invalid captured Claude status sections")
	}
	liveCWD, err := json.Marshal(b.live)
	if err != nil {
		return rawjson.Value{}, err
	}
	matches := 0
	for _, section := range sections {
		var rows []map[string]json.RawMessage
		if err := json.Unmarshal(section["rows"], &rows); err != nil {
			return rawjson.Value{}, errors.New("invalid captured Claude status rows")
		}
		updated := false
		for _, row := range rows {
			var label string
			if err := json.Unmarshal(row["label"], &label); err != nil {
				return rawjson.Value{}, errors.New("invalid captured Claude status label")
			}
			if label != "cwd" {
				continue
			}
			var cwd string
			if err := json.Unmarshal(row["value"], &cwd); err != nil || cwd != b.statusCWD {
				return rawjson.Value{}, errors.New("captured Claude status reports a different cwd")
			}
			row["value"] = liveCWD
			matches++
			updated = true
		}
		if updated {
			section["rows"], err = json.Marshal(rows)
			if err != nil {
				return rawjson.Value{}, err
			}
		}
	}
	if matches != 1 {
		return rawjson.Value{}, errors.New("expected one captured Claude status cwd")
	}
	data, err := json.Marshal(sections)
	if err != nil {
		return rawjson.Value{}, err
	}
	value, err := rawjson.Parse(data)
	if err != nil {
		return rawjson.Value{}, err
	}
	return frame.Replace([]string{"response", "response", "sections"}, value)
}

func (b *workspaceBinding) bindInit(frame rawjson.Value) (rawjson.Value, error) {
	if b.initCWD == "" || b.sessionID != "" && memberString(frame, "session_id") != b.sessionID || memberString(frame, "subtype") != "init" {
		return frame, nil
	}
	if memberString(frame, "cwd") != b.initCWD {
		return rawjson.Value{}, errors.New("system init must confirm the captured cwd")
	}
	return replaceString(frame, []string{"cwd"}, b.live)
}

func (b *replayBinding) forwardInput(source io.Reader, destination io.Writer) error {
	expected := len(b.captured)
	if b.captured == nil {
		// A zero-value adapter accepts one pre-UUID legacy input.
		expected = 1
	}
	input := replaybridge.ProtocolLines(source)
	settingsPending := b.settings != nil
	for input.Scan() {
		frame, err := parseFrame(input.Bytes())
		if err != nil {
			return err
		}
		line := input.Bytes()
		if memberString(frame, "type") == "control_request" {
			request, _ := frame.Member("request")
			subtype := memberString(request, "subtype")
			if b.cwd.statusCWD != "" && subtype == "get_status" {
				id := memberString(frame, "request_id")
				if id == "" || !b.cwd.statusID.CompareAndSwap(nil, &id) {
					return errors.New("expected one Claude get_status request with an ID")
				}
			}
			if b.cwd.requestCWD != "" && subtype == "claim_session" {
				mapped, err := b.cwd.bindRequest(frame, request)
				if err != nil {
					return err
				}
				line = mapped.Raw()
			}
			if b.settings != nil && subtype == "get_settings" {
				id := memberString(frame, "request_id")
				if !settingsPending || id == "" || len(frame.Keys()) != 3 || len(request.Keys()) != 1 {
					return errors.New("expected one legacy Claude startup settings request")
				}
				if err := b.settings.Encode(map[string]any{
					"type":     "control_response",
					"response": map[string]any{"subtype": "success", "request_id": id, "response": testpeer.ClaudeSettings(testpeer.ClaudeAutoReviewSandbox)},
				}); err != nil {
					return err
				}
				settingsPending = false
				continue
			}
		}
		if memberString(frame, "type") == "user" {
			if settingsPending {
				return errors.New("missing Claude startup settings request before user input")
			}
			if b.inputCount >= expected {
				return errors.New("unexpected Claude user input")
			}
			if b.subscriptionReady != "" && b.inputCount == 0 {
				// massd can acknowledge the write while the test adapter holds
				// the input. Replay may start the turn once Subscribe is ready.
				if err := waitForSubscription(b.subscriptionReady); err != nil {
					return err
				}
			}
			line, err = b.bindUser(frame)
			if err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintf(destination, "%s\n", line); err != nil {
			return err
		}
	}
	if err := input.Err(); err != nil {
		return err
	}
	if b.inputCount != expected {
		return fmt.Errorf("observed %d Claude user inputs, want %d", b.inputCount, expected)
	}
	return nil
}

func waitForSubscription(path string) error {
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			return err
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			return errors.New("timed out waiting for the replay subscription")
		}
	}
}

func (b *replayBinding) bindUser(frame rawjson.Value) ([]byte, error) {
	live, _ := frame.Member("uuid")
	value, _ := live.String()
	if !replay.ValidClaudeUserUUID(value) {
		return nil, errors.New("user input requires a canonical v4 UUID")
	}

	var captured string
	if b.captured != nil {
		captured = b.captured[b.inputCount]
	}
	b.inputCount++
	var line []byte
	var err error
	if captured == "" {
		line, err = withoutUUID(frame)
	} else {
		var mapped rawjson.Value
		mapped, err = replaceString(frame, []string{"uuid"}, captured)
		line = mapped.Raw()
	}
	if err != nil {
		return nil, err
	}
	// Publish the binding before the child can receive and answer the user frame.
	if captured != "" {
		b.live.Store(captured, live)
	}
	return line, nil
}

func withoutUUID(frame rawjson.Value) ([]byte, error) {
	fields := make(map[string]json.RawMessage, len(frame.Keys())-1)
	for _, key := range frame.Keys() {
		if key != "uuid" {
			member, _ := frame.Member(key)
			fields[key] = member.Raw()
		}
	}
	return json.Marshal(fields)
}

func recordedPermissionDelays(source io.Reader) ([]time.Duration, error) {
	recording, err := scenario.Read(source, "claude", scenario.Limits{})
	if err != nil {
		return nil, err
	}
	var delays []time.Duration
	var previous int64
	var streaming, permissionRequested bool
	for _, frame := range recording.Frames {
		if frame.Channel != "protocol" {
			continue
		}
		if frame.ElapsedMS < previous || frame.ElapsedMS > math.MaxInt64/int64(time.Millisecond) {
			return nil, fmt.Errorf("invalid elapsed time at recorded frame %d", frame.Ordinal)
		}
		if frame.Direction == scenario.ServerToClient {
			var delay time.Duration
			if streaming {
				delay = time.Duration(frame.ElapsedMS-previous) * time.Millisecond
			}
			delays = append(delays, delay)
			// Pace the burst from the first stream event through the request.
			// Startup and the response tail keep the strict peer's usual speed.
			switch memberString(frame.Wire, "type") {
			case "stream_event":
				streaming = !permissionRequested
			case "control_request":
				request, _ := frame.Wire.Member("request")
				if streaming && memberString(request, "subtype") == "can_use_tool" {
					streaming = false
					permissionRequested = true
				}
			}
		}
		// The strict peer waits for inputs itself. Exclude recorded client delays.
		previous = frame.ElapsedMS
	}
	if !permissionRequested {
		return nil, errors.New("recording has no streamed Claude permission request to pace")
	}
	return delays, nil
}

func (b *replayBinding) forwardOutput(source io.Reader, destination io.Writer) error {
	if b.outputDelays == nil && (len(b.captured) == 0 || len(b.captured) == 1 && b.captured[0] == "") && b.settings == nil && b.cwd.live == "" && b.replayVersion == "" {
		_, err := io.Copy(destination, source)
		return err
	}
	delays := b.outputDelays
	output := replaybridge.ProtocolLines(source)
	for output.Scan() {
		frame, err := parseFrame(output.Bytes())
		if err != nil {
			return err
		}
		if b.replayVersion != "" && memberString(frame, "type") == "system" && memberString(frame, "subtype") == "init" {
			if memberString(frame, "claude_code_version") != b.recordedVersion {
				return errors.New("system init version does not match the captured profile")
			}
			frame, err = replaceString(frame, []string{"claude_code_version"}, b.replayVersion)
			if err != nil {
				return err
			}
		}
		if b.cwd.live != "" {
			switch memberString(frame, "type") {
			case "control_response":
				frame, err = b.cwd.bindResponse(frame)
			case "system":
				frame, err = b.cwd.bindInit(frame)
			}
			if err != nil {
				return err
			}
		}
		if len(b.captured) > 0 {
			frame, err = b.mapServerUUID(frame, "user_message_uuid")
			if err != nil {
				return err
			}
			// Claude may echo the submitted user message with the same envelope UUID.
			// Assistant and result envelope UUIDs identify their own native events.
			if memberString(frame, "type") == "user" {
				frame, err = b.mapServerUUID(frame, "uuid")
				if err != nil {
					return err
				}
			}
		}
		if b.outputDelays != nil {
			if len(delays) == 0 {
				return errors.New("replay produced more output than the recording timing covers")
			}
			time.Sleep(delays[0])
			delays = delays[1:]
		}
		if _, err := fmt.Fprintf(destination, "%s\n", frame.Raw()); err != nil {
			return err
		}
	}
	if err := output.Err(); err != nil {
		return err
	}
	if len(delays) != 0 {
		return errors.New("replay ended before all recorded output timing was consumed")
	}
	return nil
}

func (b *replayBinding) mapServerUUID(frame rawjson.Value, field string) (rawjson.Value, error) {
	id := memberString(frame, field)
	if id == "" {
		return frame, nil
	}
	for _, captured := range b.captured {
		if id != captured {
			continue
		}
		live, ok := b.live.Load(id)
		if !ok {
			return rawjson.Value{}, errors.New("server refers to captured user UUID before user input")
		}
		return frame.Replace([]string{field}, live.(rawjson.Value))
	}
	return frame, nil
}

func memberString(frame rawjson.Value, field string) string {
	member, _ := frame.Member(field)
	value, _ := member.String()
	return value
}

func replaceString(frame rawjson.Value, path []string, text string) (rawjson.Value, error) {
	encoded, err := json.Marshal(text)
	if err != nil {
		return rawjson.Value{}, err
	}
	value, err := rawjson.Parse(encoded)
	if err != nil {
		return rawjson.Value{}, err
	}
	return frame.Replace(path, value)
}

func parseFrame(line []byte) (rawjson.Value, error) {
	frame, err := rawjson.Parse(line)
	if err != nil || frame.Kind() != rawjson.Object {
		return rawjson.Value{}, errors.New("expected a Claude JSON object")
	}
	return frame, nil
}
