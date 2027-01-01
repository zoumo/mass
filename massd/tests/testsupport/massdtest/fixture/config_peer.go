package fixture

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	nativeclaude "github.com/zoumo/agent-sdk-go/client/claude"

	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/tests/testdata/integration/clipeer"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

type ConfigNativeCall struct {
	Method            string
	Params            map[string]any
	Respond           func(any)
	Emit              func(any)
	Notify            func(method string, params any)
	Reject            func()
	RejectCode        func(int)
	RejectMessage     func(string)
	AwaitWriteBarrier func(*testing.T)
	Disconnect        func()
}

const configWriteBarrierPrefix = "config-fixture-write-barrier/"

type ConfigNativePeer struct {
	Archived      atomic.Bool
	RejectArchive atomic.Bool
	RejectOpen    atomic.Bool
	RejectClose   atomic.Bool
	HoldInterrupt atomic.Bool
	ExtraThreads  atomic.Bool
	FreshClaims   atomic.Bool
	FreshThreads  atomic.Bool
	threadAlloc   atomic.Int32
	ModelCatalog  atomic.Bool
	HoldModelList atomic.Bool
	EchoResumeCWD atomic.Bool
	Session       runtime.Session
	Kind, CWD, ID string
	Executable    string
	version       string
	contextUsage  bool
	Listener      net.Listener
	Calls         chan ConfigNativeCall
	Opened        chan []string
	done          chan struct{}
	mu            sync.Mutex
	conns         map[net.Conn]bool
	wg            sync.WaitGroup
	acceptWG      sync.WaitGroup
	trace         []string
	resumeTurns   []map[string]any
}

func NewConfigNativePeer(t *testing.T, bin, kind string, version ...string) *ConfigNativePeer {
	t.Helper()
	return NewConfigNativePeerAt(t, bin, kind, "", version...)
}

func NewConfigNativePeerAt(t *testing.T, bin, kind, cwd string, version ...string) *ConfigNativePeer {
	t.Helper()
	return newConfigNativePeer(t, bin, kind, cwd, "", false, version...)
}

func NewConfigNativePeerWithID(t *testing.T, bin, kind, cwd, id string) *ConfigNativePeer {
	t.Helper()
	return newConfigNativePeer(t, bin, kind, cwd, id, false)
}

func NewContextUsageNativePeer(t *testing.T, bin string) *ConfigNativePeer {
	t.Helper()
	return newConfigNativePeer(t, bin, "claude", "", "", true)
}

func newConfigNativePeer(t *testing.T, bin, kind, cwd, id string, contextUsage bool, version ...string) *ConfigNativePeer {
	t.Helper()
	if cwd == "" {
		cwd = t.TempDir()
	}
	cwd, err := filepath.EvalSymlinks(cwd)
	require.NoError(t, err)
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	if id == "" {
		id = "native-thread"
		if kind == "claude" {
			id = "33333333-3333-4333-8333-333333333333"
		}
	}
	p := &ConfigNativePeer{Kind: kind, CWD: cwd, ID: id, Executable: bin, Listener: listener, Calls: make(chan ConfigNativeCall, 64), Opened: make(chan []string, 8), done: make(chan struct{}), conns: map[net.Conn]bool{}, contextUsage: contextUsage}
	p.version = nativeclaude.MinimumCLIVersion
	if len(version) > 0 {
		p.version = version[0]
	}
	p.acceptWG.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			p.mu.Lock()
			p.conns[conn] = true
			p.mu.Unlock()
			p.wg.Go(func() { p.serve(conn) })
		}
	})
	t.Cleanup(func() {
		close(p.done)
		_ = listener.Close()
		p.acceptWG.Wait()
		p.mu.Lock()
		for c := range p.conns {
			_ = c.Close()
		}
		p.mu.Unlock()
		p.wg.Wait()
		readback, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		var dialer net.Dialer
		conn, err := dialer.DialContext(readback, "tcp", listener.Addr().String())
		if conn != nil {
			_ = conn.Close()
		}
		require.Error(t, err, "owned peer listener must be released")
	})
	return p
}

func (p *ConfigNativePeer) serve(conn net.Conn) {
	defer conn.Close()
	defer func() { p.mu.Lock(); delete(p.conns, conn); p.mu.Unlock() }()
	disconnected := make(chan struct{})
	defer close(disconnected)
	barrierReplies := make(chan map[string]any, 1)
	var writeMu sync.Mutex
	send := func(v any) {
		writeMu.Lock()
		defer writeMu.Unlock()
		if err := json.NewEncoder(conn).Encode(v); err != nil {
			p.mu.Lock()
			p.trace = append(p.trace, "write error: "+err.Error())
			p.mu.Unlock()
		}
	}
	thread := func(id string) map[string]any {
		dir := "sessions"
		if p.Archived.Load() {
			dir = "archived_sessions"
		}
		return map[string]any{"path": "/synthetic/" + dir + "/main.jsonl", "id": id, "sessionId": "native-session", "cliVersion": "synthetic", "createdAt": 1, "updatedAt": 2, "cwd": p.CWD, "ephemeral": false, "modelProvider": "synthetic", "preview": "", "projectId": nil, "source": "appServer", "status": map[string]any{"type": "idle"}, "turns": []any{}}
	}
	scan := bufio.NewScanner(conn)
	startupSettings := p.Kind == "claude"
	threadStarts := 0
	claudeID := p.ID
	for scan.Scan() {
		raw := append([]byte(nil), scan.Bytes()...)
		p.mu.Lock()
		p.trace = append(p.trace, string(raw))
		p.mu.Unlock()
		var v map[string]any
		if json.Unmarshal(raw, &v) != nil {
			return
		}
		if v["peerOpen"] == true {
			var args []string
			for _, a := range v["args"].([]any) {
				args = append(args, a.(string))
			}
			if p.Kind == "claude" {
				for _, arg := range args {
					if id, ok := strings.CutPrefix(arg, "--session-id="); ok {
						claudeID = id
						if !p.FreshClaims.Load() {
							p.ID = id
						}
					}
					if id, ok := strings.CutPrefix(arg, "--resume="); ok {
						claudeID = id
						if !p.FreshClaims.Load() {
							p.ID = id
						}
					}
					if arg == "--await-claim" && p.FreshClaims.Load() {
						claudeID = uuid.NewString()
					}
				}
			}
			select {
			case p.Opened <- args:
			case <-p.done:
				return
			}
			continue
		}
		method, _ := v["method"].(string)
		params, _ := v["params"].(map[string]any)
		if responseID, ok := v["id"].(string); p.Kind == "codex" && method == "" && ok {
			if strings.HasPrefix(responseID, configWriteBarrierPrefix) {
				select {
				case barrierReplies <- v:
				case <-p.done:
					return
				}
				continue
			}
			if _, result := v["result"]; result || v["error"] != nil {
				continue
			}
		}
		disconnect := func() { _ = conn.Close() }
		respond := func(result any) { send(map[string]any{"id": v["id"], "result": result}) }
		reject := func() {
			send(map[string]any{"id": v["id"], "error": map[string]any{"code": -32602, "message": "SECRET native rejection"}})
		}
		if p.Kind == "claude" {
			if reply, ok := clipeer.StatusReply(v, claudeID, p.CWD); ok {
				send(reply)
				continue
			}
			if v["type"] == "user" {
				select {
				case p.Calls <- ConfigNativeCall{Method: "user", Params: v, Emit: send, Disconnect: disconnect}:
				case <-p.done:
					return
				}
				continue
			}
			if v["type"] != "control_request" {
				continue
			}
			params = v["request"].(map[string]any)
			method = params["subtype"].(string)
			requestID := v["request_id"]
			respond = func(result any) {
				response := map[string]any{"subtype": "success", "request_id": requestID}
				if result != nil {
					response["response"] = result
				}
				send(map[string]any{"type": "control_response", "response": response})
			}
			reject = func() {
				send(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "error", "request_id": requestID, "error": "SECRET native rejection"}})
			}
		}
		switch method {
		case "initialize":
			if p.Kind == "codex" {
				respond(map[string]any{"userAgent": "synthetic", "codexHome": "/synthetic", "platformFamily": "unix", "platformOs": "linux"})
			} else {
				respond(map[string]any{"current_permission_mode": testpeer.ClaudeFullAccessMode})
				send(map[string]any{"type": "system", "subtype": "init", "session_id": claudeID, "cwd": p.CWD, "claude_code_version": p.version})
				send(map[string]any{"type": "system", "subtype": "session_state_changed", "session_id": claudeID, "state": "idle"})
			}
		case "claim_session":
			cwd, _ := params["cwd"].(string)
			if cwd == "" {
				cwd = p.CWD
			}
			respond(map[string]any{"status": "ok", "session_id": claudeID, "cwd": cwd})
		case "initialized":
		case "config/read":
			respond(testpeer.CodexConfigReadResult())
		case "model/list":
			if p.HoldModelList.Load() {
				continue
			}
			if !p.ModelCatalog.Load() {
				send(map[string]any{"id": v["id"], "error": map[string]any{"code": -32601, "message": "unknown method"}})
				continue
			}
			respond(map[string]any{"data": []any{
				map[string]any{"model": "codex-choice", "isDefault": true, "supportedReasoningEfforts": []any{
					map[string]any{"reasoningEffort": "medium"}, map[string]any{"reasoningEffort": "high"},
				}},
			}})
		case "list_models":
			if !p.ModelCatalog.Load() {
				send(map[string]any{"type": "control_response", "response": map[string]any{
					"subtype": "error", "request_id": v["request_id"], "error": "Unsupported control request subtype",
				}})
				continue
			}
			respond(map[string]any{"models": []any{
				map[string]any{"value": "claude-choice", "supportsEffort": true, "supportedEffortLevels": []string{"low", "high"}},
				map[string]any{"value": "default", "supportsEffort": true, "supportedEffortLevels": []string{"low"}},
				map[string]any{"value": "claude-no-effort", "supportsEffort": false},
				map[string]any{"value": "claude-unlisted-efforts", "supportsEffort": true},
			}})
		case "thread/start", "thread/resume":
			if p.RejectOpen.Load() {
				reject()
				continue
			}
			id := p.ID
			if method == "thread/start" {
				threadStarts++
				if p.FreshThreads.Load() {
					if sequence := p.threadAlloc.Add(1); sequence > 1 {
						id = fmt.Sprintf("%s-%d", p.ID, sequence)
					}
				} else if p.ExtraThreads.Load() && threadStarts > 1 {
					id = fmt.Sprintf("%s-%d", p.ID, threadStarts)
				}
			}
			cwd := any(p.CWD)
			if method == "thread/resume" && p.EchoResumeCWD.Load() {
				cwd = params["cwd"]
			}
			if method == "thread/resume" && p.FreshThreads.Load() {
				id, _ = params["threadId"].(string)
			}
			reply := map[string]any{"thread": thread(id), "approvalPolicy": "never", "approvalsReviewer": "user", "cwd": cwd, "model": "synthetic", "modelProvider": "synthetic", "sandbox": map[string]any{"type": "dangerFullAccess"}}
			if method == "thread/resume" && params["initialTurnsPage"] != nil {
				p.mu.Lock()
				turns := p.resumeTurns
				p.mu.Unlock()
				if turns != nil {
					reply["initialTurnsPage"] = map[string]any{"data": turns, "nextCursor": nil}
				}
			}
			respond(reply)
			send(map[string]any{"method": "thread/status/changed", "params": map[string]any{"threadId": id, "status": map[string]any{"type": "idle"}}})
		case "thread/read":
			id, _ := params["threadId"].(string)
			if (!p.ExtraThreads.Load() && !p.FreshThreads.Load()) || id == "" {
				id = p.ID
			}
			respond(map[string]any{"thread": thread(id)})
		case "thread/archive", "thread/unarchive":
			if p.RejectArchive.Load() || params["threadId"] != p.ID {
				reject()
				continue
			}
			p.Archived.Store(method == "thread/archive")
			if method == "thread/unarchive" {
				respond(map[string]any{"thread": thread(p.ID)})
			} else {
				respond(map[string]any{})
			}
		case "turn/interrupt", "interrupt":
			if !p.HoldInterrupt.Load() {
				respond(map[string]any{})
				continue
			}
			select {
			case p.Calls <- ConfigNativeCall{Method: method, Params: params, Respond: respond, Reject: reject}:
			case <-p.done:
				return
			}
		case "thread/unsubscribe":
			if p.RejectClose.Load() {
				reject()
				continue
			}
			respond(map[string]any{"status": "unsubscribed"})
		case "get_context_usage":
			if !p.contextUsage {
				reject()
				continue
			}
			select {
			case p.Calls <- ConfigNativeCall{Method: method, Params: params, Respond: respond, Emit: send, Reject: reject}:
			case <-p.done:
				return
			}
		case "thread/inject_items", "turn/start", "turn/steer", "thread/settings/update", "thread/name/set", "rename_session", "set_model", "get_settings", "apply_flag_settings":
			if method == "get_settings" && startupSettings {
				respond(testpeer.ClaudeSettings(testpeer.ClaudeFullAccessSandbox))
				startupSettings = false
				continue
			}
			var awaitWriteBarrier func(*testing.T)
			if p.Kind == "codex" {
				barrierID := fmt.Sprintf("%s%v", configWriteBarrierPrefix, v["id"])
				awaitWriteBarrier = func(t *testing.T) {
					t.Helper()
					send(map[string]any{"id": barrierID, "method": "fixture/write_barrier", "params": map[string]any{"threadId": p.ID}})
					select {
					case reply := <-barrierReplies:
						require.Equal(t, barrierID, reply["id"])
						problem, ok := reply["error"].(map[string]any)
						require.True(t, ok, "native writer barrier must return a separate rejection")
						require.EqualValues(t, -32602, problem["code"])
					case <-disconnected:
						t.Fatal("native peer disconnected before the writer barrier")
					case <-Context(t).Done():
						t.Fatal("native writer barrier did not reply")
					}
				}
			}
			select {
			case p.Calls <- ConfigNativeCall{Method: method, Params: params, Respond: respond, Emit: send, Notify: func(method string, params any) {
				send(map[string]any{"method": method, "params": params})
			}, Reject: reject, RejectCode: func(code int) {
				send(map[string]any{"id": v["id"], "error": map[string]any{"code": code, "message": "SECRET native rejection"}})
			}, RejectMessage: func(message string) {
				send(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "error", "request_id": v["request_id"], "error": message}})
			}, AwaitWriteBarrier: awaitWriteBarrier, Disconnect: disconnect}:
			case <-p.done:
				return
			}
		default:
			panic(fmt.Sprintf("unexpected %s method %s", p.Kind, method))
		}
	}
}

func (p *ConfigNativePeer) Next(t *testing.T) ConfigNativeCall {
	t.Helper()
	select {
	case call := <-p.Calls:
		return call
	case <-Context(t).Done():
		t.Fatal("native config request missing")
		return ConfigNativeCall{}
	}
}

func (p *ConfigNativePeer) Trace() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.trace)
}

func (p *ConfigNativePeer) SetCodexResumeTurns(turns ...map[string]any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.resumeTurns = turns
}
