package core_test

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

type nativeSubmitCall struct {
	method, session, text string
	answer                chan nativeSubmitAnswer
	blocks                []nativeSubmitBlock
	inputBytes            int
	notify                func(string, any)
}

type nativeSubmitAnswer struct {
	code           int
	message        string
	unknown        bool
	complete       bool
	final          string
	workID         string
	endBeforeReply bool
}

type nativeSubmitPeer struct {
	mass           *client.Client
	listener       net.Listener
	calls          chan nativeSubmitCall
	trace          chan string
	active         sync.Map
	done           <-chan struct{}
	released       chan struct{}
	threadIDs      atomic.Int64
	archived       sync.Map
	workspaces     sync.Map
	initialConfigs sync.Map
	initialPrompts sync.Map
	resumeConfigs  sync.Map
	resumePrompts  sync.Map
	nativeConfigs  sync.Map
	nativeAuth     sync.Map
	resumeGates    sync.Map
	resumeIdle     sync.Map
	rejectResume   sync.Map
	nextStartGate  atomic.Pointer[nativeOpenGate]
	interruptGate  atomic.Pointer[nativeOpenGate]
	interrupts     chan string

	autoCompleteInputs atomic.Bool
}

type nativeOpenGate struct {
	observed string
	drop     bool
	entered  chan struct{}
	release  chan struct{}
}

func newNativeSubmitPeer(t *testing.T) *nativeSubmitPeer {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	p := &nativeSubmitPeer{
		listener:   l,
		calls:      make(chan nativeSubmitCall, 32),
		trace:      make(chan string, 256),
		interrupts: make(chan string, 32),
		done:       t.Context().Done(),
		released:   make(chan struct{}, 16),
	}
	var accepting, serving sync.WaitGroup
	accepting.Go(func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			p.active.Store(conn, struct{}{})
			serving.Go(func() {
				defer p.active.Delete(conn)
				defer conn.Close()
				p.serve(conn)
				p.released <- struct{}{}
			})
		}
	})
	t.Cleanup(func() {
		require.NoError(t, l.Close())
		accepting.Wait()
		p.active.Range(func(key, _ any) bool {
			_ = key.(net.Conn).Close()
			return true
		})
		serving.Wait()
		// The port may already belong to another test. Check this listener.
		conn, err := l.Accept()
		if conn != nil {
			_ = conn.Close()
		}
		require.ErrorIs(t, err, net.ErrClosed)
		close(p.trace)
		var trace []string
		for method := range p.trace {
			trace = append(trace, method)
		}
		t.Logf("native CLI methods: %v", trace)
		t.Log("controlled native CLI listener and connections released")
	})
	return p
}

type nativeSubmitBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	URL      string `json:"url"`
	ImageURL string `json:"image_url,omitempty"`
}

type nativeSubmitConfig struct {
	MultiAgent      *bool  `json:"features.multi_agent"`
	MultiAgentV2    *bool  `json:"features.multi_agent_v2.enabled"`
	Effort          string `json:"model_reasoning_effort"`
	Elicitation     *bool  `json:"tools.experimental_request_user_input.enabled"`
	ShellTool       *bool  `json:"features.shell_tool"`
	ViewImage       *bool  `json:"features.view_image"`
	ImageGeneration *bool  `json:"features.image_generation"`
}

type nativeSubmitItem struct {
	Type    string              `json:"type"`
	Role    string              `json:"role"`
	Content []nativeSubmitBlock `json:"content"`
}

type nativeSubmitRequest struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params struct {
		ThreadID              string             `json:"threadId"`
		TurnID                string             `json:"turnId"`
		Cwd                   string             `json:"cwd"`
		Model                 string             `json:"model"`
		DeveloperInstructions string             `json:"developerInstructions"`
		ApprovalPolicy        string             `json:"approvalPolicy"`
		ApprovalsReviewer     string             `json:"approvalsReviewer"`
		Sandbox               string             `json:"sandbox"`
		Config                nativeSubmitConfig `json:"config"`
		Input                 json.RawMessage    `json:"input"`
		Items                 []nativeSubmitItem `json:"items"`
	} `json:"params"`
}

func (p *nativeSubmitPeer) serve(conn io.ReadWriteCloser) {
	enc := json.NewEncoder(conn)
	var writes sync.Mutex
	send := func(data any) {
		writes.Lock()
		defer writes.Unlock()
		if err := enc.Encode(data); err != nil {
			_ = conn.Close()
		}
	}
	idle := map[string]string{"type": "idle"}
	notify := func(method string, params any) {
		send(map[string]any{"method": method, "params": params})
	}
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 64*1024), 512*1024)
	pendingResumePrompts := make(map[string]string)
	for scanner.Scan() {
		var req nativeSubmitRequest
		if json.Unmarshal(scanner.Bytes(), &req) != nil {
			return
		}
		session := req.Params.ThreadID
		workspace := func() string {
			cwd, _ := p.workspaces.Load(session)
			value, _ := cwd.(string)
			return value
		}
		thread := func() map[string]any {
			dir := "sessions"
			if _, archived := p.archived.Load(session); archived {
				dir = "archived_sessions"
			}
			return map[string]any{
				"path": "/synthetic/" + dir + "/" + session + ".jsonl",
				"id":   session, "sessionId": session, "cliVersion": "synthetic", "createdAt": 1, "updatedAt": 2,
				"cwd": workspace(), "ephemeral": false, "modelProvider": "synthetic", "preview": "", "projectId": nil, "source": "appServer", "status": idle, "turns": []any{},
			}
		}
		respond := func(data any) { send(map[string]any{"id": req.ID, "result": data}) }
		reject := func(code int, message string) {
			send(map[string]any{"id": req.ID, "error": map[string]any{"code": code, "message": message}})
		}
		if req.Method != "" {
			p.trace <- req.Method
		}
		switch req.Method {
		case "", "initialized":
		case "initialize":
			respond(map[string]string{"userAgent": "synthetic", "codexHome": "/synthetic", "platformFamily": "unix", "platformOs": "linux"})
		case "thread/start", "thread/resume":
			if req.Method == "thread/resume" {
				if _, rejected := p.rejectResume.Load(session); rejected {
					reject(-32603, "synthetic native resume rejection")
					continue
				}
			}
			config := runtime.InitialSessionConfig{Model: req.Params.Model, Effort: req.Params.Config.Effort}
			reviewer := req.Params.ApprovalsReviewer
			var sandbox string
			switch {
			case req.Params.ApprovalPolicy == "never" && reviewer == "" && req.Params.Sandbox == "danger-full-access":
				reviewer, sandbox = "user", "dangerFullAccess"
				config.PermissionPreset = agent.PermissionPresetFullAccess
			case req.Params.ApprovalPolicy == "on-request" && reviewer == "user" && req.Params.Sandbox == "workspace-write":
				sandbox = "workspaceWrite"
				config.PermissionPreset = agent.PermissionPresetManualReview
			case req.Params.ApprovalPolicy == "on-request" && reviewer == "auto_review" && req.Params.Sandbox == "workspace-write":
				sandbox = "workspaceWrite"
				config.PermissionPreset = agent.PermissionPresetAutoReview
			default:
				send(map[string]any{"id": req.ID, "error": map[string]any{"code": -32602, "message": "unexpected synthetic permission preset"}})
				continue
			}
			if req.Method == "thread/start" {
				session = "native-event-dispatch-" + strconv.FormatInt(p.threadIDs.Add(1), 10)
				p.workspaces.Store(session, req.Params.Cwd)
				p.initialConfigs.Store(session, config)
				p.initialPrompts.Store(session, req.Params.DeveloperInstructions)
			} else {
				p.resumeConfigs.Store(session, config)
				if req.Params.DeveloperInstructions != "" {
					pendingResumePrompts[session] = req.Params.DeveloperInstructions
				}
			}
			var wire struct {
				Params struct {
					Config struct {
						Server struct {
							Headers map[string]string `json:"http_headers"`
						} `json:"mcp_servers.superagent-ticket"`
					} `json:"config"`
				} `json:"params"`
			}
			if json.Unmarshal(scanner.Bytes(), &wire) == nil {
				p.nativeAuth.Store(session, wire.Params.Config.Server.Headers["Authorization"])
			}
			p.nativeConfigs.Store(session, req.Params.Config)
			opened := func() {
				respond(map[string]any{
					"thread": thread(), "approvalPolicy": req.Params.ApprovalPolicy, "approvalsReviewer": reviewer, "cwd": workspace(),
					"model": "synthetic", "modelProvider": "synthetic", "sandbox": map[string]string{"type": sandbox},
				})
				publishIdle := func() {
					notify("thread/status/changed", map[string]any{"threadId": session, "status": idle})
				}
				if wait, found := p.resumeIdle.Load(session); found && req.Method == "thread/resume" {
					select {
					case wait.(chan func()) <- publishIdle:
					case <-p.done:
					}
					return
				}
				publishIdle()
			}
			var gate *nativeOpenGate
			if req.Method == "thread/start" {
				gate = p.nextStartGate.Swap(nil)
			} else if value, found := p.resumeGates.LoadAndDelete(session); found {
				gate = value.(*nativeOpenGate)
			}
			if gate == nil {
				opened()
				continue
			}
			go func() {
				close(gate.entered)
				select {
				case <-gate.release:
					opened()
				case <-p.done:
				}
			}()
		case "thread/unarchive":
			p.archived.Delete(session)
			respond(map[string]any{"thread": thread()})
		case "thread/read":
			respond(map[string]any{"thread": thread()})
		case "thread/unsubscribe":
			delete(pendingResumePrompts, session)
			respond(map[string]string{"status": "unsubscribed"})
		case "turn/interrupt":
			target := session + "/" + req.Params.TurnID
			select {
			case p.interrupts <- target:
			default:
			}
			if gate := p.interruptGate.Swap(nil); gate != nil {
				gate.observed = target
				close(gate.entered)
				if gate.drop {
					_ = conn.Close()
					return
				}
				select {
				case <-gate.release:
				case <-p.done:
					return
				}
			}
			respond(map[string]any{})
			notify("thread/status/changed", map[string]any{"threadId": session, "status": idle})
			notify("turn/completed", map[string]any{"threadId": session, "turn": map[string]any{"id": req.Params.TurnID, "status": "interrupted", "items": []any{}}})
		case "thread/inject_items", "turn/start":
			// The SDK applies resumed instructions to the active Codex context
			// before MASS can send any business input. Only that exact developer
			// message bypasses the test's controlled business-input queue.
			want, pending := pendingResumePrompts[session]
			items := req.Params.Items
			developer := slices.ContainsFunc(items, func(item nativeSubmitItem) bool {
				return item.Role == "developer"
			})
			if pending || developer {
				if !pending || req.Method != "thread/inject_items" || len(items) != 1 ||
					items[0].Type != "message" || items[0].Role != "developer" ||
					!slices.Equal(items[0].Content, []nativeSubmitBlock{{Type: "input_text", Text: want}}) {
					reject(-32602, "expected the resumed developer instructions before business input")
					continue
				}
				delete(pendingResumePrompts, session)
				p.resumePrompts.Store(session, items[0].Content[0].Text)
				respond(map[string]any{})
				continue
			}
			go p.input(req, respond, send, notify)
		default:
			reject(-32601, "unexpected synthetic request")
		}
	}
}

func (p *nativeSubmitPeer) input(req nativeSubmitRequest, respond, send func(any), notify func(string, any)) {
	call := nativeSubmitCall{method: req.Method, session: req.Params.ThreadID, answer: make(chan nativeSubmitAnswer, 1), notify: notify}
	switch {
	case req.Method == "thread/inject_items" && len(req.Params.Items) == 1:
		call.blocks = req.Params.Items[0].Content
	default:
		call.inputBytes = len(req.Params.Input)
		if err := json.Unmarshal(req.Params.Input, &call.blocks); err != nil {
			send(map[string]any{"id": req.ID, "error": map[string]any{"code": -32602, "message": "expected a native input array"}})
			return
		}
	}
	if len(call.blocks) != 0 {
		call.text = call.blocks[0].Text
	}
	result := p.awaitAnswer(call)
	switch {
	case result.code != 0:
		send(map[string]any{"id": req.ID, "error": map[string]any{"code": result.code, "message": result.message}})
	case call.method == "thread/inject_items":
		respond(map[string]any{})
	default:
		id := result.workID
		if id == "" {
			id = "turn-" + call.session
		}
		if result.unknown {
			id = ""
		}
		turn := map[string]any{"id": id, "status": "inProgress", "items": []any{}}
		if !result.unknown {
			call.active()
		}
		if result.endBeforeReply {
			notify("turn/started", map[string]any{"threadId": call.session, "turn": turn})
			call.end(id)
			respond(map[string]any{"turn": turn})
			return
		}
		respond(map[string]any{"turn": turn})
		if !result.unknown {
			notify("turn/started", map[string]any{"threadId": call.session, "turn": turn})
		}
		if result.complete {
			if result.final != "" {
				notify("item/completed", map[string]any{
					"threadId": call.session, "turnId": id, "completedAtMs": 1,
					"item": map[string]any{"id": "work-final", "type": "agentMessage", "text": result.final},
				})
			}
			call.end(id)
		}
	}
}

func (p *nativeSubmitPeer) awaitAnswer(call nativeSubmitCall) nativeSubmitAnswer {
	// Release unanswered RPCs before massd waits for the Runtime to stop.
	canceled := nativeSubmitAnswer{code: -32800, message: "test finished"}
	select {
	case p.calls <- call:
	case <-p.done:
		return canceled
	}
	if p.autoCompleteInputs.Load() {
		return nativeSubmitAnswer{complete: true}
	}
	select {
	case result := <-call.answer:
		return result
	case <-p.done:
		return canceled
	}
}

func (p *nativeSubmitPeer) next(t *testing.T, method string) nativeSubmitCall {
	t.Helper()
	select {
	case call := <-p.calls:
		if method != "" {
			require.Equal(t, method, call.method)
		}
		require.NotEmpty(t, call.text)
		return call
	case <-time.After(8 * time.Second):
		t.Fatalf("native call %s not observed", method)
		return nativeSubmitCall{}
	}
}

func (p *nativeSubmitPeer) quiet(t *testing.T, duration time.Duration) {
	t.Helper()
	select {
	case call := <-p.calls:
		t.Fatalf("unexpected native input %s on %s", call.method, call.session)
	case <-time.After(duration):
	}
}

func (call nativeSubmitCall) accept() { call.answer <- nativeSubmitAnswer{} }

func (call nativeSubmitCall) active() {
	call.notify("thread/status/changed", map[string]any{"threadId": call.session, "status": map[string]any{"type": "active", "activeFlags": []string{}}})
}

func (call nativeSubmitCall) end(workID string) {
	call.idle()
	call.completeTurn(workID)
}

func (call nativeSubmitCall) completeTurn(workID string) {
	call.notify("turn/completed", map[string]any{
		"threadId": call.session, "turn": map[string]any{"id": workID, "status": "completed", "items": []any{}},
	})
}

func (call nativeSubmitCall) idle() {
	call.notify("thread/status/changed", map[string]any{"threadId": call.session, "status": map[string]string{"type": "idle"}})
}

func startEventTestMassd(t *testing.T, peer *nativeSubmitPeer) (string, *client.Client) {
	t.Helper()
	endpoint, c, _ := startEventTestMassdWithData(t, peer)
	return endpoint, c
}

func startEventTestMassdWithData(t *testing.T, peer *nativeSubmitPeer) (string, *client.Client, string) {
	t.Helper()
	massd, relay := corefixture.BuildMASSD(t), corefixture.BuildCodexRelay(t)
	endpoint, rpc, data := corefixture.StartNativeMASSD(t, massd, nativeSubmitRuntimeSpec(relay, peer.listener.Addr().String()))
	peer.mass = rpc
	return endpoint, rpc, data
}

func (p *nativeSubmitPeer) nativeID(t *testing.T, sessionID string) string {
	t.Helper()
	return massNativeID(t, p.mass, sessionID)
}

func massNativeID(t *testing.T, mass *client.Client, sessionID string) string {
	t.Helper()
	return nativeSessionRef(t, mass, sessionID).NativeID
}

func nativeSessionRef(t *testing.T, mass *client.Client, sessionID string) resource.SessionRef {
	t.Helper()
	snapshot, err := mass.GetSessionV7(t.Context(), resource.SessionRef{NativeID: sessionID})
	require.NoError(t, err)
	require.Equal(t, sessionID, snapshot.Status.Agent.SessionID)
	return resource.SessionRef{Namespace: snapshot.Metadata.Namespace, Name: snapshot.Metadata.Name, NativeID: sessionID}
}

func nativeSubmitRuntimeSpec(relay, addr string) resource.RuntimeSpec {
	return resource.RuntimeSpec{
		Type:   "codex",
		Config: runtime.Config{"launch": map[string]any{"executable": relay, "env": testpeer.RuntimeEnv(map[string]string{"CONFIG_PEER_ADDR": addr})}},
		Tools:  &runtime.ToolOptions{Elicitation: new(true)},
	}
}
