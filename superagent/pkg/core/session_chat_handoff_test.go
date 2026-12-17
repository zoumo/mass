package core

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

const (
	chatPrompt = `{"action":"prompt","text":"hello"}`
	chatCancel = `{"action":"cancel"}`
)

// Pause the first matching RPC before the peer applies it. Each request uses
// its own connection, so a concurrent handoff or Cancel can make progress.
type chatPeer struct {
	paused   chan struct{}
	resume   chan struct{}
	reads    atomic.Int32
	controls atomic.Int32
}

func newChatHandoff(t *testing.T, pause string, offline bool) (*Server, *chatPeer) {
	t.Helper()
	peer := &chatPeer{paused: make(chan struct{}), resume: make(chan struct{})}
	ctx := t.Context()
	var paused atomic.Bool
	session := resource.Session{
		Metadata: resource.Metadata{Namespace: "ns", Name: "ticket", UID: "uid"},
		Status:   resource.SessionStatus{SessionID: "native", State: "running"},
	}
	if offline {
		session.Status.State = "offline"
	}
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
			switch req.Method {
			case "initialize":
				result = map[string]any{"protocolVersion": rpcwire.Version, "serverInfo": map[string]string{"name": rpcwire.ServerName, "version": "test"}}
			case "session.get":
				peer.reads.Add(1)
				result = session
			case "session.resume":
				peer.controls.Add(1)
				result = resource.SessionResumed{
					Session:             session,
					InitialInputReceipt: &runtime.InputReceipt{Submission: "submission", Result: agent.InputAppliedNewWork},
				}
			case "session.prompt", "session.cancel", "session.answer":
				peer.controls.Add(1)
				result = struct{}{}
			default:
				return
			}
			if conn.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}) != nil {
				return
			}
		}
	}))
	t.Cleanup(endpoint.Close)
	config := testStoreConfig(t)
	store, err := OpenStore(t.Context(), config, TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	config.Massd = &MassdConfig{Endpoint: "ws" + strings.TrimPrefix(endpoint.URL, "http") + "/jsonrpc"}
	_, err = store.db.ExecContext(t.Context(), `
INSERT INTO issues(seq,created_at,updated_at,body,creation_key,creation_digest)
 VALUES(1,'a','a','{"id":"mass-i1"}','i','');
INSERT INTO tickets(issue_id,number,created_at,updated_at,body,creation_key,creation_digest)
 VALUES('mass-i1',1,'a','a','{"id":"mass-i1-t1","revision":1,"currentSessionBindingId":"old"}','t','');`)
	require.NoError(t, err)
	b := SessionBinding{
		ID: "old", Role: "ticket", State: "ready", Generation: 1,
		OwnerID: "mass-i1-t1", TicketID: "mass-i1-t1", IssueID: "mass-i1",
		Namespace: "ns", Name: "ticket", SessionID: "native", SessionUID: "uid",
	}
	body, err := json.Marshal(b)
	require.NoError(t, err)
	_, err = store.db.ExecContext(t.Context(), `INSERT INTO session_bindings
 (id,role,owner_id,state,body,generation,created_at,token,spec) VALUES(?,?,?,?,?,?,?,?,'{}')`,
		b.ID, b.Role, b.OwnerID, b.State, body, b.Generation, now(), b.ID)
	require.NoError(t, err)
	return &Server{config: config, store: store}, peer
}

func chatControl(t *testing.T, s *Server, id, body string) int {
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/chat", strings.NewReader(body))
	req.SetPathValue("bindingId", id)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.controlSessionChat(w, req)
	return w.Code
}

func reopenChatTicket(t *testing.T, s *Server) {
	t.Helper()
	_, err := s.store.db.ExecContext(t.Context(), `UPDATE session_bindings SET state='revoked', body=json_set(body,'$.state','revoked') WHERE id='old';
INSERT INTO session_bindings(id,role,owner_id,state,body,generation,created_at,token,spec)
 SELECT 'next',role,owner_id,'pending',json_set(body,'$.id','next','$.generation',2,'$.state','pending',
 '$.reusedSession',json('true'),'$.previousSessionBindingId','old'),2,created_at,'next',spec FROM session_bindings WHERE id='old';
UPDATE tickets SET body=json_set(body,'$.currentSessionBindingId','next','$.revision',2)`)
	require.NoError(t, err)
}

func TestSessionChatHandoff(t *testing.T) {
	for _, tc := range []struct{ method, body string }{
		{"session.prompt", chatPrompt},
		{"session.resume", chatPrompt},
		{"session.cancel", chatCancel},
		{"session.answer", `{"action":"answer","interaction":"permission","answer":true}`},
	} {
		for _, first := range []string{"control", "handoff"} {
			t.Run(tc.method+"/"+first, func(t *testing.T) {
				pause := tc.method
				if first == "handoff" {
					pause = "session.get"
				}
				s, peer := newChatHandoff(t, pause, tc.method == "session.resume")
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
					case "session.prompt", "session.answer":
						require.Equal(t, http.StatusOK, chatControl(t, s, "old", chatCancel))
					case "session.resume":
						require.Equal(t, http.StatusConflict, chatControl(t, s, "old", chatCancel))
					}
				}
				reopenChatTicket(t, s)
				before := peer.reads.Load()
				s.coordinateBinding(t.Context(), "next")
				if first == "control" {
					// A failed handoff must leave the in-flight control's reservation intact.
					s.coordinateBinding(t.Context(), "next")
					require.Equal(t, before, peer.reads.Load(), "handoff reached MASS while old control was paused")
					close(peer.resume)
					require.Equal(t, http.StatusOK, <-done)
					s.coordinateBinding(t.Context(), "next")
					require.Greater(t, peer.reads.Load(), before)
				} else {
					require.Greater(t, peer.reads.Load(), before)
					// Publish the new ready binding with the same native ID and UID.
					_, err := s.store.db.ExecContext(t.Context(), `UPDATE session_bindings SET state='ready',body=json_set(body,'$.state','ready') WHERE id='next'`)
					require.NoError(t, err)
					close(peer.resume)
					require.Equal(t, http.StatusNotFound, <-done)
					require.Zero(t, peer.controls.Load())
					require.Equal(t, http.StatusOK, chatControl(t, s, "next", tc.body))
					require.EqualValues(t, 1, peer.controls.Load())
				}
			})
		}
	}
}
