package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/resource"
)

func TestSessionBindingUsage(t *testing.T) {
	const identity = `"sessionId":"native","namespace":"ns","name":"ticket","bindingGeneration":1`
	for _, test := range []struct {
		name    string
		role    string
		context *resource.ContextUsage
		tokens  *resource.TokenUsage
		want    string
	}{
		{"control", "ticket", &resource.ContextUsage{State: "available", UsedTokens: new(int64(21)), WindowTokens: new(int64(100)), Model: new("private")}, &resource.TokenUsage{TotalTokens: 74, CacheReadTokens: new(int64(0)), CacheWriteTokens: new(int64(13))}, `,"contextUsage":{"usedTokens":21,"windowTokens":100},"tokenUsage":{"totalTokens":74,"cacheReadTokens":0,"cacheWriteTokens":13}`},
		{"observe", "router", &resource.ContextUsage{State: "unknown", UsedTokens: new(int64(1))}, &resource.TokenUsage{TotalTokens: 0}, `,"contextUsage":null,"tokenUsage":{"totalTokens":0}`},
		{"unknown", "ticket", &resource.ContextUsage{State: "unknown"}, nil, `,"contextUsage":null`},
		{"history", "ticket", nil, &resource.TokenUsage{TotalTokens: 35}, `,"tokenUsage":{"totalTokens":35}`},
		{"legacy", "ticket", &resource.ContextUsage{State: "available", UsedTokens: new(int64(0))}, nil, `,"contextUsage":{"usedTokens":0}`},
		{"empty", "ticket", nil, nil, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, peer := newChatHandoffSession(t, "", true, func(session *resource.Session) {
				session.Status.ContextUsage = test.context
				session.Status.TokenUsage = test.tokens
			})
			id := "old"
			if test.role == "router" {
				_, err := server.store.database().ExecContext(t.Context(), `DELETE FROM session_bindings WHERE id='old'`)
				require.NoError(t, err)
				require.NoError(t, server.store.database().QueryRowContext(t.Context(), `UPDATE session_bindings SET body=json_set(body,'$.namespace','ns','$.name','ticket','$.sessionId','native','$.sessionUid','ns/ticket') WHERE role='router' RETURNING id`).Scan(&id))
			}
			if test.name == "history" {
				_, err := server.store.database().ExecContext(t.Context(), `UPDATE session_bindings SET state='revoked',body=json_set(body,'$.state','revoked','$.retiredAt','now','$.retiredReason','replaced') WHERE id='old'`)
				require.NoError(t, err)
			}
			host := httptest.NewUnstartedServer(nil)
			defer host.Close()
			server.listener = host.Listener
			server.config.ReadAllowedHosts = []string{"workspace.test"}
			handler := server.guardHTTP(server.newHTTPAPI().router)
			read := func(query string) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://workspace.test"+coreResourcePrefix+"session-bindings/"+id+"/usage"+query, nil)
				handler.ServeHTTP(rec, req)
				require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
				return rec
			}
			require.Equal(t, 503, read("?sessionId=native&namespace=ns&name=ticket&bindingGeneration=2").Code)
			require.Zero(t, peer.reads.Load())
			rec := read("?sessionId=native&namespace=ns&name=ticket&bindingGeneration=1")
			require.Equal(t, 200, rec.Code, rec.Body.String())
			require.JSONEq(t, "{"+identity+test.want+"}", rec.Body.String())
			require.EqualValues(t, 1, peer.reads.Load())
			require.Zero(t, peer.controls.Load())
		})
	}
}

func TestSessionUsageBindingChanged(t *testing.T) {
	server, peer := newChatHandoff(t, "session/get", false)
	handler := server.newHTTPAPI().router
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, coreResourcePrefix+"session-bindings/old/usage?sessionId=native&namespace=ns&name=ticket&bindingGeneration=1", nil))
		done <- rec
	}()
	select {
	case <-peer.paused:
	case <-time.After(5 * time.Second):
		t.Fatal("no Session read")
	}
	_, err := server.store.database().ExecContext(t.Context(), `DELETE FROM session_bindings WHERE id='old'`)
	close(peer.resume)
	require.NoError(t, err)
	require.Equal(t, 503, (<-done).Code)
}

func TestSessionUsageUnconfirmed(t *testing.T) {
	server, peer := newChatHandoffSession(t, "", true, func(session *resource.Session) {
		session.Status.NativeID = "other"
		session.Status.TokenUsage = &resource.TokenUsage{TotalTokens: 42}
	})
	handler := server.newHTTPAPI().router
	check := func() {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, coreResourcePrefix+"session-bindings/old/usage?sessionId=native&namespace=ns&name=ticket&bindingGeneration=1", nil))
		require.Equal(t, 503, rec.Code)
		require.NotContains(t, rec.Body.String(), "tokenUsage")
	}
	check()
	require.EqualValues(t, 1, peer.reads.Load())
	server.config.Massd.Endpoint = "invalid"
	check()
	require.EqualValues(t, 1, peer.reads.Load())
}
