package testpeer

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

func CodexSocket(test *testing.T, id string) string {
	test.Helper()
	dir, err := ShortFixtureRoot("/tmp", "mass-peer-")
	require.NoError(test, err)
	test.Cleanup(func() { require.NoError(test, os.RemoveAll(dir)) })
	path := filepath.Join(dir, "peer.sock")
	listener, err := (&net.ListenConfig{}).Listen(test.Context(), "unix", path)
	require.NoError(test, err)
	test.Cleanup(func() {
		_ = listener.Close()
		_, err := os.Lstat(path)
		require.ErrorIs(test, err, os.ErrNotExist)
	})
	ctx, cancel := context.WithCancel(context.Background())
	var admission sync.Mutex
	var active sync.WaitGroup
	server := &http.Server{
		ReadHeaderTimeout: time.Second,
		Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			admission.Lock()
			if ctx.Err() != nil {
				admission.Unlock()
				return
			}
			active.Add(1)
			admission.Unlock()
			defer active.Done()
			conn, err := (&websocket.Upgrader{}).Upgrade(writer, request, nil)
			if err != nil {
				test.Errorf("upgrade offline Codex socket: %v", err)
				return
			}
			defer conn.Close()
			stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
			defer stop()
			serveCodexSocket(test, conn, dir, id)
		}),
	}
	done := make(chan error, 1)
	test.Cleanup(func() {
		admission.Lock()
		cancel()
		admission.Unlock()
		_ = server.Close()
		select {
		case err := <-done:
			if !errors.Is(err, http.ErrServerClosed) {
				test.Errorf("offline Codex socket: %v", err)
			}
		case <-time.After(time.Second):
			test.Error("offline Codex socket did not stop")
		}
		drained := make(chan struct{})
		go func() {
			active.Wait()
			close(drained)
		}()
		select {
		case <-drained:
		case <-time.After(time.Second):
			test.Error("offline Codex socket connections did not close")
		}
	})
	go func() { done <- server.Serve(listener) }()
	return path
}

func serveCodexSocket(test *testing.T, conn *websocket.Conn, dir, id string) {
	type object = map[string]any
	for {
		var frame struct {
			ID     json.RawMessage
			Method string
			Params struct{ Cwd string }
		}
		if conn.ReadJSON(&frame) != nil {
			return
		}
		var result object
		switch frame.Method {
		case "initialize":
			result = object{"userAgent": id, "codexHome": dir, "platformFamily": "unix", "platformOs": "linux"}
		case "initialized":
			continue
		case "config/read":
			result = CodexConfigReadResult()
		case "thread/start":
			result = object{
				"thread": object{
					"id": id, "sessionId": id, "cliVersion": "0.162.1", "createdAt": 1, "updatedAt": 1,
					"cwd": frame.Params.Cwd, "ephemeral": false, "modelProvider": "test", "preview": "", "projectId": nil,
					"source": "appServer", "status": object{"type": "idle"}, "turns": []any{},
				},
				"approvalPolicy": "never", "approvalsReviewer": "user", "cwd": frame.Params.Cwd,
				"model": "test", "modelProvider": "test", "sandbox": object{"type": "dangerFullAccess"},
			}
		case "thread/unsubscribe":
			result = object{"status": "unsubscribed"}
		default:
			test.Errorf("unexpected offline Codex request: %s", frame.Method)
			return
		}
		if conn.WriteJSON(object{"id": frame.ID, "result": result}) != nil {
			return
		}
	}
}
