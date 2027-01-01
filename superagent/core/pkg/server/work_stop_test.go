package server

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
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

func TestDispatchStopCancelFailureReceiptAndStatus(t *testing.T) {
	spec := resource.SessionSpec{RuntimeRef: "agent", Cwd: t.TempDir()}
	session := resource.Session{
		Metadata: resource.Metadata{Namespace: "ns", Name: "ticket-1", UID: "uid-1"},
		Spec:     spec,
		Status:   resource.SessionStatus{NativeID: "sess-1", State: "running"},
	}
	binding := sessionpkg.SessionBinding{
		ID:         "binding-1",
		Role:       "ticket",
		Namespace:  "ns",
		Name:       "ticket-1",
		SessionID:  "sess-1",
		SessionUID: "ns/ticket-1",
		RuntimeRef: spec.RuntimeRef,
	}

	serviceError := func(code, reason string, receipt *runtime.CancelReceipt) map[string]any {
		data := map[string]any{
			"code":    code,
			"reason":  reason,
			"message": "cancel failed",
		}
		if receipt != nil {
			data["receipt"] = rpcwire.CancelReceipt{Evidence: rpcwire.NewDispatchEvidence(receipt.Acceptance), Result: receipt.Result}
		}
		return map[string]any{
			"error": map[string]any{
				"code":    rpcwire.CodeServiceError,
				"message": "cancel failed",
				"data":    data,
			},
		}
	}

	binding.IdentityDigest = sessionpkg.SpecDigest(session.Spec, true)
	for _, tc := range []struct {
		name        string
		cancelReply map[string]any
		dropCancel  bool
		wantStatus  string
		wantError   string
		wantReceipt *runtime.CancelReceipt
	}{
		{
			name:        "unsent receipt settles blocked and retains receipt",
			cancelReply: serviceError("conflict", "session_resume_required", &runtime.CancelReceipt{Acceptance: runtime.Acceptance{Sent: runtime.Bool(false)}}),
			wantStatus:  "blocked",
			wantError:   "conflict",
			wantReceipt: &runtime.CancelReceipt{Acceptance: runtime.Acceptance{Sent: runtime.Bool(false)}},
		},
		{
			name:        "sent true failure stays unknown and retains receipt",
			cancelReply: serviceError("outcome_unknown", "native_reply_lost", &runtime.CancelReceipt{Acceptance: runtime.Acceptance{Sent: runtime.Bool(true)}}),
			wantStatus:  "unknown",
			wantError:   "outcome_unknown",
			wantReceipt: &runtime.CancelReceipt{Acceptance: runtime.Acceptance{Sent: runtime.Bool(true)}},
		},
		{
			name:        "partial receipt without sent stays unknown and retains receipt",
			cancelReply: serviceError("unavailable", "upstream_failed", &runtime.CancelReceipt{Result: "controlAcknowledged", Acceptance: runtime.Acceptance{NativeAccepted: runtime.Bool(true)}}),
			wantStatus:  "unknown",
			wantError:   "unavailable",
			wantReceipt: &runtime.CancelReceipt{Result: "controlAcknowledged", Acceptance: runtime.Acceptance{NativeAccepted: runtime.Bool(true)}},
		},
		{
			name:        "failure without receipt stays unknown with nil receipt",
			cancelReply: serviceError("unavailable", "cancel_failed", nil),
			wantStatus:  "unknown",
			wantError:   "unavailable",
		},
		{
			name:       "unconfirmed response sets stop_response_unconfirmed",
			dropCancel: true,
			wantStatus: "unknown",
			wantError:  "stop_response_unconfirmed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upgrader := websocket.Upgrader{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
					if err := conn.ReadJSON(&req); err != nil {
						return
					}
					var reply map[string]any
					switch req.Method {
					case "initialize":
						reply = map[string]any{"result": map[string]any{
							"protocolVersion": rpcwire.Version,
							"serverInfo":      map[string]string{"name": rpcwire.ServerName, "version": "test"},
						}}
					case "session/get":
						reply = map[string]any{"result": rpcwire.NewSessionV7(session)}
					case "session/subscribe":
						reply = map[string]any{"error": map[string]any{
							"code":    rpcwire.CodeServiceError,
							"message": "no subscription in unit test",
							"data":    map[string]any{"code": "unavailable", "reason": "test", "message": "no subscription"},
						}}
					case "session/cancel":
						if tc.dropCancel {
							return
						}
						reply = tc.cancelReply
					default:
						return
					}
					msg := map[string]any{"jsonrpc": "2.0", "id": req.ID}
					maps.Copy(msg, reply)
					if err := conn.WriteJSON(msg); err != nil {
						return
					}
				}
			}))
			defer srv.Close()

			s := &Server{config: Config{Massd: &MassdConfig{Endpoint: "ws" + strings.TrimPrefix(srv.URL, "http") + "/jsonrpc"}}}
			stop := &sessionpkg.StopRequest{Status: "dispatching", RequestedAt: model.Now()}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			s.dispatchStop(ctx, binding, stop, func() bool { return true })

			require.Equal(t, tc.wantStatus, stop.Status)
			require.Equal(t, tc.wantError, stop.ErrorCode)
			require.Equal(t, tc.wantReceipt, stop.Receipt)
		})
	}
}
