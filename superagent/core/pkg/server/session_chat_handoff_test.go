package server

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

const (
	chatFixtureTarget = `"target":{"namespace":"ns","name":"ticket","sessionId":"native","bindingGeneration":1}`
	chatPrompt        = `{"action":"prompt","text":"hello",` + chatFixtureTarget + `}`
	chatCancel        = `{"action":"cancel",` + chatFixtureTarget + `}`
	chatAnswer        = `{"action":"answer","interaction":"permission","answer":true,` + chatFixtureTarget + `}`
)

// Pause the first matching RPC before the peer applies it. Each request uses
// its own connection, so a concurrent handoff or Cancel can make progress.
type chatPeer struct {
	paused          chan struct{}
	resume          chan struct{}
	reads           atomic.Int32
	controls        atomic.Int32
	dropPromptReply atomic.Bool
	failure         atomic.Pointer[chatPeerFailure]
	observation     atomic.Pointer[[]map[string]any]
	promptTarget    atomic.Pointer[rpcwire.PromptPrecondition]
}

type chatPeerFailure struct {
	data     runtime.OperationError
	receipt  bool
	evidence rpcwire.DispatchEvidence
}

func newChatHandoff(t *testing.T, pause string, offline bool) (*Server, *chatPeer) {
	t.Helper()
	return newChatHandoffSession(t, pause, offline, func(*resource.Session) {})
}

func newChatHandoffSession(t *testing.T, pause string, offline bool, configure func(*resource.Session)) (*Server, *chatPeer) {
	t.Helper()
	return newChatHandoffStage(t, pause, offline, configure, "native", 1)
}

func newChatHandoffStage(t *testing.T, pause string, offline bool, configure func(*resource.Session), nativeID string, generation int) (*Server, *chatPeer) {
	t.Helper()
	peer := &chatPeer{paused: make(chan struct{}), resume: make(chan struct{})}
	ctx := t.Context()
	config := testStoreConfig(t)
	b := sessionpkg.SessionBinding{
		ID: "old", Role: "ticket", RuntimeType: "codex", State: "ready", Generation: generation,
		OwnerID: "mass-i1-t2", TicketID: "mass-i1-t2", IssueID: "mass-i1",
		Namespace: "ns", Name: "ticket", SessionID: nativeID, SessionUID: "ns/ticket", RuntimeRef: config.Sessions.Router.RuntimeRef,
	}
	var paused atomic.Bool
	session := resource.Session{
		Metadata: resource.Metadata{Namespace: "ns", Name: "ticket", UID: "uid"},
		Status:   resource.SessionStatus{SessionID: "internal-id", NativeID: nativeID, State: "running"},
		Spec:     resource.SessionSpec{RuntimeRef: b.RuntimeRef},
	}
	require.NoError(t, config.applySessionTools(b, &session.Spec))
	if offline {
		session.Status.State = "offline"
	}
	configure(&session)
	upgrader := websocket.Upgrader{}
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if conn.ReadJSON(&req) != nil {
				return
			}
			if req.Method == pause && paused.CompareAndSwap(false, true) {
				close(peer.paused)
				select {
				case <-peer.resume:
				case <-ctx.Done():
					return
				}
			}
			var result any
			failure := peer.failure.Load()
			accepted := rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceYes, Accepted: rpcwire.EvidenceYes}
			if failure != nil {
				accepted = failure.evidence
			}
			switch req.Method {
			case "initialize":
				result = map[string]any{"protocolVersion": rpcwire.Version, "serverInfo": map[string]string{"name": rpcwire.ServerName, "version": "test"}}
			case "session/get":
				peer.reads.Add(1)
				result = rpcwire.NewSessionV7(session)
			case "session/history":
				rows := peer.observation.Load()
				if rows == nil {
					return
				}
				result = map[string]any{"events": *rows, "syncedEventId": nil}
			case "session/subscribe":
				rows := peer.observation.Load()
				if rows == nil {
					return
				}
				if conn.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]string{"subscriptionId": "chat-test"}}) != nil {
					return
				}
				for _, event := range *rows {
					if conn.WriteJSON(map[string]any{"jsonrpc": "2.0", "method": "session/event", "params": map[string]any{"subscriptionId": "chat-test", "event": event}}) != nil {
						return
					}
				}
				continue
			case "session/resume":
				var params struct {
					SessionRef rpcwire.SessionRefV7 `json:"sessionRef"`
				}
				decoder := json.NewDecoder(strings.NewReader(string(req.Params)))
				decoder.DisallowUnknownFields()
				if decoder.Decode(&params) != nil || params.SessionRef != (rpcwire.SessionRefV7{Namespace: "ns", Name: "ticket"}) {
					return
				}
				resumed := session
				resumed.Status.State = "idle"
				resumed.Metadata.Generation = 1
				resumed.Status.AppliedGeneration = 1
				result = rpcwire.NewSessionV7(resumed)
			case "session/prompt":
				peer.controls.Add(1)
				var params struct {
					PromptID     string                      `json:"promptId"`
					Precondition *rpcwire.PromptPrecondition `json:"precondition"`
				}
				if json.Unmarshal(req.Params, &params) != nil || !runtime.ValidInputID(params.PromptID) {
					return
				}
				peer.promptTarget.Store(params.Precondition)
				result = rpcwire.PromptReceipt{PromptID: params.PromptID, Evidence: accepted}
			case "session/cancel":
				peer.controls.Add(1)
				result = rpcwire.CancelReceipt{Evidence: accepted, Result: "controlAcknowledged"}
			case "session/answer":
				peer.controls.Add(1)
				result = rpcwire.AnswerReceipt{Interaction: "permission", Evidence: accepted}
			default:
				return
			}
			if req.Method == "session/prompt" && peer.dropPromptReply.Swap(false) {
				return
			}
			if failure != nil && (req.Method == "session/prompt" || req.Method == "session/cancel" || req.Method == "session/answer") {
				data := map[string]any{"code": failure.data.Code, "reason": failure.data.Reason, "message": failure.data.Message}
				if failure.receipt {
					data["receipt"] = result
				}
				if conn.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{
					"code": rpcwire.CodeServiceError, "message": failure.data.Message, "data": data,
				}}) != nil {
					return
				}
				continue
			}
			if conn.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}) != nil {
				return
			}
		}
	}))
	t.Cleanup(endpoint.Close)
	store, err := OpenStore(t.Context(), config, TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	config.Massd = &MassdConfig{Endpoint: "ws" + strings.TrimPrefix(endpoint.URL, "http") + "/jsonrpc"}
	_, err = store.database().ExecContext(t.Context(), `
INSERT INTO work_items(type,parent_id,title,workspace,status,revision,created_at,updated_at,creation_key) VALUES('issue',NULL,'','','active',1,'a','a','i'),
 ('ticket','mass-i1','','','pending',1,'a','a','t');`)
	require.NoError(t, err)
	b.IdentityDigest = sessionpkg.SpecDigest(session.Spec, true)
	body, err := json.Marshal(b)
	require.NoError(t, err)
	_, err = store.database().ExecContext(t.Context(), `INSERT INTO session_bindings
 (id,role,owner_id,state,body,generation,created_at,token) VALUES(?,?,?,?,?,?,?,?)`,
		b.ID, b.Role, b.OwnerID, b.State, body, b.Generation, model.Now(), b.ID)
	require.NoError(t, err)
	return &Server{config: config, store: store, observerLife: ctx}, peer
}

func TestChatV7ObservesPermanentRefAndOriginalAgent(t *testing.T) {
	event := func(runtimeName, nativeID string) map[string]any {
		result := map[string]any{
			"namespace": "ns", "sessionName": "ticket", "type": "agent.message",
			"eventId": uuid.NewString(), "itemId": uuid.NewString(), "time": time.Now().UTC(),
			"payload": map[string]any{"messageId": uuid.NewString(), "content": []map[string]string{{"type": "text", "text": "observed"}}},
		}
		if nativeID != "" {
			result["agent"] = rpcwire.SessionAgentV7{RuntimeRef: rpcwire.RuntimeRef{Name: runtimeName}, SessionID: nativeID}
		}
		return result
	}
	original := event("first-runtime", "native")
	for _, stage := range []struct {
		name, nativeID string
		generation     int
		events         []map[string]any
	}{
		{"before handoff", "native", 1, []map[string]any{original}},
		{"after handoff", "next-native", 2, []map[string]any{original, event("second-runtime", "next-native"), event("", "")}},
	} {
		t.Run(stage.name, func(t *testing.T) {
			s, peer := newChatHandoffStage(t, "", false, func(*resource.Session) {}, stage.nativeID, stage.generation)
			peer.observation.Store(&stage.events)
			mux := http.NewServeMux()
			mux.HandleFunc("GET /{bindingId}/chat/history", s.readSessionChatHistory)
			mux.HandleFunc("GET /{bindingId}/chat/live", s.streamSessionChat)
			httpPeer := httptest.NewServer(mux)
			t.Cleanup(httpPeer.Close)
			read := func(suffix string) io.Reader {
				t.Helper()
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				t.Cleanup(cancel)
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, httpPeer.URL+"/old/chat/"+suffix, http.NoBody)
				require.NoError(t, err)
				response, err := httpPeer.Client().Do(req)
				require.NoError(t, err)
				t.Cleanup(func() { _ = response.Body.Close() })
				require.Equal(t, http.StatusOK, response.StatusCode)
				return response.Body
			}
			check := func(events []map[string]any) {
				t.Helper()
				require.Len(t, events, len(stage.events))
				for index, observed := range events {
					require.Equal(t, stage.events[index]["eventId"], observed["eventId"])
					require.Equal(t, map[string]any{"namespace": "ns", "name": "ticket"}, observed["sessionRef"])
					for _, legacy := range []string{"namespace", "sessionName", "sessionId", "uid", "sessionUid"} {
						require.NotContains(t, observed, legacy)
					}
					if source, ok := stage.events[index]["agent"].(rpcwire.SessionAgentV7); ok {
						require.Equal(t, map[string]any{"runtimeName": source.RuntimeRef.Name, "sessionId": source.SessionID}, observed["agent"])
					} else {
						require.NotContains(t, observed, "agent")
					}
				}
			}
			var page struct{ Events []map[string]any }
			require.NoError(t, json.NewDecoder(read("history")).Decode(&page))
			check(page.Events)
			scanner := bufio.NewScanner(read("live"))
			require.True(t, scanner.Scan())
			require.Contains(t, scanner.Text(), `"kind":"connected"`)
			var records []map[string]any
			for range stage.events {
				require.True(t, scanner.Scan())
				var frame struct {
					Kind  string
					Event map[string]any
				}
				require.NoError(t, json.Unmarshal(scanner.Bytes(), &frame))
				require.Equal(t, "event", frame.Kind)
				records = append(records, frame.Event)
			}
			check(records)
			if stage.generation == 2 {
				require.Equal(t, http.StatusConflict, chatControl(t, s, "old", chatPrompt))
				require.Zero(t, peer.controls.Load())
				body := strings.ReplaceAll(strings.ReplaceAll(chatPrompt, `"sessionId":"native"`, `"sessionId":"next-native"`), `"bindingGeneration":1`, `"bindingGeneration":2`)
				require.Equal(t, http.StatusOK, chatControl(t, s, "old", body))
				require.EqualValues(t, 1, peer.controls.Load())
				target := peer.promptTarget.Load()
				require.NotNil(t, target)
				require.Equal(t, "ns", target.Namespace)
				require.Equal(t, "ticket", target.Name)
				require.Equal(t, stage.nativeID, target.Agent.SessionID)
			}
		})
	}
}

func TestChatV7FailurePreservesOnlyReceivedReceipts(t *testing.T) {
	for _, action := range []struct{ name, command, receiptKey, receiptValue string }{
		{"prompt", strings.Replace(chatPrompt, `"action":"prompt"`, `"action":"prompt","promptId":"fixed-prompt"`, 1), "promptId", "fixed-prompt"},
		{"cancel", chatCancel, "result", "controlAcknowledged"},
		{"answer", chatAnswer, "interaction", "permission"},
	} {
		t.Run(action.name, func(t *testing.T) {
			s, peer := newChatHandoff(t, "", false)
			for _, state := range []struct {
				code     string
				status   int
				evidence rpcwire.DispatchEvidence
				receipt  bool
			}{
				{"outcome_unknown", 503, rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceYes, Accepted: rpcwire.EvidenceUnknown}, true},
				{"conflict", 409, rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceNo, Accepted: rpcwire.EvidenceNo}, true},
				{"outcome_unknown", 503, rpcwire.DispatchEvidence{}, false},
			} {
				peer.failure.Store(&chatPeerFailure{data: runtime.OperationError{Code: state.code, Message: "native operation did not complete"}, evidence: state.evidence, receipt: state.receipt})
				response := chatControlWithContext(t.Context(), s, "old", action.command)
				require.Equal(t, state.status, response.Code, response.Body.String())
				var body map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
				require.Contains(t, string(body["error"]), "native operation did not complete")
				if !state.receipt {
					require.NotContains(t, body, "receipt")
					continue
				}
				var receipt map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(body["receipt"], &receipt))
				require.JSONEq(t, `"`+action.receiptValue+`"`, string(receipt[action.receiptKey]))
				var evidence rpcwire.DispatchEvidence
				require.NoError(t, json.Unmarshal(receipt["evidence"], &evidence))
				require.Equal(t, state.evidence, evidence)
			}
		})
	}
}

func chatControl(t *testing.T, s *Server, id, body string) int {
	return chatControlWithContext(t.Context(), s, id, body).Code
}

func chatControlWithContext(ctx context.Context, s *Server, id, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/chat", strings.NewReader(body))
	req.SetPathValue("bindingId", id)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.controlSessionChat(w, req)
	return w
}

func reopenChatTicket(t *testing.T, s *Server) {
	t.Helper()
	_, err := s.store.database().ExecContext(t.Context(), `UPDATE session_bindings SET state='pending',body=json_set(body,'$.state','pending','$.handoffPending',json('true'),'$.startEventId','new') WHERE id='old';
UPDATE work_items SET revision=2 WHERE type='ticket'`)
	require.NoError(t, err)
}

var chatControls = []struct{ method, body string }{
	{"session/prompt", chatPrompt},
	{"session/resume", chatPrompt},
	{"session/cancel", chatCancel},
	{"session/answer", chatAnswer},
}

func TestSessionChatHandoff(t *testing.T) {
	for _, tc := range chatControls {
		for _, first := range []string{"control", "handoff"} {
			t.Run(tc.method+"/"+first, func(t *testing.T) {
				pause := tc.method
				if first == "handoff" {
					pause = "session/get"
				}
				s, peer := newChatHandoff(t, pause, tc.method == "session/resume")
				done := make(chan int, 1)
				go func() { done <- chatControl(t, s, "old", tc.body) }()
				select {
				case <-peer.paused:
				case code := <-done:
					t.Fatalf("control returned %d before %s", code, pause)
				case <-time.After(3 * time.Second):
					t.Fatal("RPC did not reach peer")
				}
				if first == "control" {
					require.Equal(t, http.StatusConflict, chatControl(t, s, "old", tc.body))
					switch tc.method {
					case "session/prompt", "session/answer":
						require.Equal(t, http.StatusOK, chatControl(t, s, "old", chatCancel))
					case "session/resume":
						require.Equal(t, http.StatusConflict, chatControl(t, s, "old", chatCancel))
					}
				}
				reopenChatTicket(t, s)
				before := peer.reads.Load()
				s.coordinateBinding(t.Context(), bindingAttempt{id: "old"}, allEventSequences)
				if first == "control" {
					// A failed handoff must leave the in-flight control's reservation intact.
					s.coordinateBinding(t.Context(), bindingAttempt{id: "old"}, allEventSequences)
					require.Equal(t, before, peer.reads.Load(), "handoff reached MASS while old control was paused")
					close(peer.resume)
					if tc.method == "session/resume" {
						require.Equal(t, http.StatusConflict, <-done)
						require.Zero(t, peer.controls.Load())
					} else {
						require.Equal(t, http.StatusOK, <-done)
					}
					s.coordinateBinding(t.Context(), bindingAttempt{id: "old"}, allEventSequences)
					require.Greater(t, peer.reads.Load(), before)
				} else {
					require.Greater(t, peer.reads.Load(), before)
					// Publish the new ready binding with the same native ID and UID.
					_, err := s.store.database().ExecContext(t.Context(), `UPDATE session_bindings SET state='ready',body=json_set(body,'$.state','ready','$.handoffPending',json('false')) WHERE id='old'`)
					require.NoError(t, err)
					close(peer.resume)
					require.Equal(t, http.StatusConflict, <-done)
					require.Zero(t, peer.controls.Load())
					require.Equal(t, http.StatusOK, chatControl(t, s, "old", tc.body))
					require.EqualValues(t, 1, peer.controls.Load())
				}
			})
		}
	}
}

func disconnectChatControl(t *testing.T, s *Server, peer *chatPeer, body string) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- chatControlWithContext(ctx, s, "old", body) }()
	select {
	case <-peer.paused:
	case response := <-done:
		t.Fatalf("control returned %d before reaching peer", response.Code)
	case <-time.After(3 * time.Second):
		t.Fatal("control did not reach peer")
	}
	cancel()
	select {
	case response := <-done:
		require.Equal(t, http.StatusServiceUnavailable, response.Code)
		require.Contains(t, response.Body.String(), "outcome_unknown")
	case <-time.After(3 * time.Second):
		t.Fatal("HTTP handler still waiting after disconnect")
	}
}

func TestSessionChatHandoffAfterDisconnect(t *testing.T) {
	for _, tc := range chatControls {
		t.Run(tc.method, func(t *testing.T) {
			s, peer := newChatHandoff(t, tc.method, tc.method == "session/resume")
			disconnectChatControl(t, s, peer, tc.body)
			reopenChatTicket(t, s)
			before := peer.reads.Load()
			s.coordinateBinding(t.Context(), bindingAttempt{id: "old"}, allEventSequences)
			require.Equal(t, before, peer.reads.Load(), "handoff overtook disconnected control before execution")
			close(peer.resume)
			require.Eventually(t, func() bool {
				s.coordinateBinding(t.Context(), bindingAttempt{id: "old"}, allEventSequences)
				return peer.reads.Load() > before
			}, 3*time.Second, 10*time.Millisecond)
			if tc.method == "session/resume" {
				require.Zero(t, peer.controls.Load())
			} else {
				require.EqualValues(t, 1, peer.controls.Load())
			}
		})
	}
}

func TestSessionChatUnknownAllowsIndependentInput(t *testing.T) {
	s, peer := newChatHandoff(t, "session/prompt", false)
	disconnectChatControl(t, s, peer, chatPrompt)
	require.Equal(t, http.StatusOK, chatControl(t, s, "old", chatCancel))
	require.Equal(t, http.StatusConflict, chatControl(t, s, "old", chatPrompt))
	peer.dropPromptReply.Store(true)
	close(peer.resume)
	require.Eventually(t, func() bool {
		return chatControl(t, s, "old", `{"action":"prompt","text":"independent",`+chatFixtureTarget+`}`) == http.StatusOK
	}, 3*time.Second, 10*time.Millisecond)
	require.EqualValues(t, 3, peer.controls.Load())
}

func TestSessionChatRejectsReplacedTarget(t *testing.T) {
	s, peer := newChatHandoff(t, "", false)
	for _, old := range []string{
		strings.Replace(chatPrompt, `"bindingGeneration":1`, `"bindingGeneration":2`, 1),
		strings.Replace(chatPrompt, `"sessionId":"native"`, `"sessionId":"other"`, 1),
		strings.Replace(chatPrompt, `"name":"ticket"`, `"name":"other"`, 1),
	} {
		require.Equal(t, http.StatusConflict, chatControl(t, s, "old", old))
	}
	require.Zero(t, peer.controls.Load())
	require.Zero(t, peer.reads.Load())
}
