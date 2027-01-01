package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
}

func newChatHandoff(t *testing.T, pause string, offline bool) (*Server, *chatPeer) {
	t.Helper()
	return newChatHandoffSession(t, pause, offline, func(*resource.Session) {})
}

func newChatHandoffSession(t *testing.T, pause string, offline bool, configure func(*resource.Session)) (*Server, *chatPeer) {
	t.Helper()
	peer := &chatPeer{paused: make(chan struct{}), resume: make(chan struct{})}
	ctx := t.Context()
	config := testStoreConfig(t)
	b := sessionpkg.SessionBinding{
		ID: "old", Role: "ticket", RuntimeType: "codex", State: "ready", Generation: 1,
		OwnerID: "mass-i1-t2", TicketID: "mass-i1-t2", IssueID: "mass-i1",
		Namespace: "ns", Name: "ticket", SessionID: "native", SessionUID: "ns/ticket", RuntimeRef: config.Sessions.Router.RuntimeRef,
	}
	var paused atomic.Bool
	session := resource.Session{
		Metadata: resource.Metadata{Namespace: "ns", Name: "ticket", UID: "uid"},
		Status:   resource.SessionStatus{SessionID: "internal-id", NativeID: "native", State: "running"},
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
			accepted := rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceYes, Accepted: rpcwire.EvidenceYes}
			switch req.Method {
			case "initialize":
				result = map[string]any{"protocolVersion": rpcwire.Version, "serverInfo": map[string]string{"name": rpcwire.ServerName, "version": "test"}}
			case "session/get":
				peer.reads.Add(1)
				result = rpcwire.NewSessionV7(session)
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
					PromptID string `json:"promptId"`
				}
				if json.Unmarshal(req.Params, &params) != nil || !runtime.ValidInputID(params.PromptID) {
					return
				}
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
