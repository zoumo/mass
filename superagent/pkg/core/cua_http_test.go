package core

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

const cuaInitializeRequest = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`

func startCUATestHTTP(t *testing.T, idle time.Duration, register func(*mcp.Server) func() error) (string, *cuaHTTP, *Store) {
	t.Helper()
	store, err := OpenStore(Config{DataDir: t.TempDir()}, TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	seedCUABindings(t, store)
	cua := newCUAHTTP(store, idle, register)
	s := &Server{store: store, cua: cua}
	s.admitting.Store(true)
	server := httptest.NewServer(s.newHTTPAPI().router)
	t.Cleanup(server.Close)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		require.NoError(t, cua.shutdown(ctx))
	})
	return server.URL, cua, store
}

func seedCUABindings(t *testing.T, store *Store) {
	t.Helper()
	for _, role := range []string{"router", "topic", "issue"} {
		binding := SessionBinding{ID: role, Role: role, State: "ready"}
		body, err := json.Marshal(binding)
		require.NoError(t, err)
		require.NoError(t, store.entities.SessionBinding.Create().SetBusinessID(role).
			SetRole(role).SetOwnerID(role).SetState(binding.State).SetGeneration(1).SetCreatedAt(now()).
			SetToken(role+"-fixture-token").SetBody(body).SetSpec([]byte("{}")).Exec(t.Context()))
	}
}

func sendCUA(t *testing.T, endpoint, method, role, session, payload string) (int, string, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, endpoint+cuaMCPPath, strings.NewReader(payload))
	require.NoError(t, err)
	if role != "" {
		req.Header.Set("Authorization", "Bearer "+role+"-fixture-token")
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("MCP-Protocol-Version", "2025-11-25")
	if session != "" {
		req.Header.Set(cuaSessionHeader, session)
	}
	response, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response.StatusCode, response.Header.Get(cuaSessionHeader), body
}

func initializeCUA(t *testing.T, endpoint, role string) string {
	t.Helper()
	status, session, body := sendCUA(t, endpoint, http.MethodPost, role, "", cuaInitializeRequest)
	require.Equal(t, http.StatusOK, status, "%s", body)
	require.NotEmpty(t, session)
	require.Contains(t, string(body), `"name":"cua-mcp"`)
	status, _, body = sendCUA(t, endpoint, http.MethodPost, role, session, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	require.Equal(t, http.StatusAccepted, status, "%s", body)
	return session
}

func TestCUAHTTPSessionOwnershipAndCleanup(t *testing.T) {
	cleanups := make(chan int32, 5)
	callStarted := make(chan struct{}, 1)
	callReturned := make(chan struct{}, 1)
	var registrations atomic.Int32
	endpoint, handler, store := startCUATestHTTP(t, time.Minute, func(server *mcp.Server) func() error {
		id := registrations.Add(1)
		mcp.AddTool(server, &mcp.Tool{Name: "wait_for_close"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			callStarted <- struct{}{}
			<-ctx.Done()
			callReturned <- struct{}{}
			return nil, nil, ctx.Err()
		})
		return func() error { cleanups <- id; return nil }
	})
	for _, tc := range []struct {
		role string
		code int
	}{{"", http.StatusUnauthorized}, {"absent", http.StatusUnauthorized}, {"router", http.StatusForbidden}} {
		status, session, _ := sendCUA(t, endpoint, http.MethodPost, tc.role, "", cuaInitializeRequest)
		require.Equal(t, tc.code, status)
		require.Empty(t, session)
	}
	topic := initializeCUA(t, endpoint, "topic")
	secondTopic := initializeCUA(t, endpoint, "topic")
	issue := initializeCUA(t, endpoint, "issue")
	require.NotEqual(t, topic, secondTopic)
	require.NotEqual(t, secondTopic, issue)
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
		status, _, _ := sendCUA(t, endpoint, method, "issue", topic, `{"jsonrpc":"2.0","id":2,"method":"ping"}`)
		require.Equal(t, http.StatusForbidden, status, "%s", method)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	tool := `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"wait_for_close","arguments":{}}}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+cuaMCPPath, strings.NewReader(tool))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Session-Id", topic)
	req.Header.Set("Authorization", "Bearer topic-fixture-token")
	httpFinished := make(chan error, 1)
	go func() {
		response, err := http.DefaultClient.Do(req)
		if err == nil {
			err = response.Body.Close()
		}
		httpFinished <- err
	}()
	select {
	case <-callStarted:
	case <-ctx.Done():
		t.Fatal("CUA tool call did not reach the server")
	}
	status, _, body := sendCUA(t, endpoint, http.MethodDelete, "topic", topic, "")
	require.Equal(t, http.StatusNoContent, status, "%s", body)
	requireCUACleanup(t, cleanups, 1)
	require.Len(t, callReturned, 1)
	require.NoError(t, <-httpFinished)
	status, _, _ = sendCUA(t, endpoint, http.MethodPost, "topic", topic, `{"jsonrpc":"2.0","id":2,"method":"ping"}`)
	require.Equal(t, http.StatusNotFound, status)

	tx, err := store.db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	require.NoError(t, revokeBinding(t.Context(), tx, "topic"))
	require.NoError(t, tx.Commit())
	// No HTTP request is needed to trigger cleanup of the remaining Topic session.
	requireCUACleanup(t, cleanups, 2)
	for _, target := range []string{"", secondTopic, issue} {
		status, _, _ = sendCUA(t, endpoint, http.MethodPost, "topic", target, cuaInitializeRequest)
		require.Equal(t, http.StatusConflict, status)
	}
	status, _, _ = sendCUA(t, endpoint, http.MethodPost, "issue", issue, `{"jsonrpc":"2.0","id":2,"method":"ping"}`)
	require.Equal(t, http.StatusOK, status)

	streamCtx, cancelStream := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancelStream()
	get, err := http.NewRequestWithContext(streamCtx, http.MethodGet, endpoint+cuaMCPPath, http.NoBody)
	require.NoError(t, err)
	get.Header.Set("Accept", "text/event-stream")
	get.Header.Set("Mcp-Session-Id", issue)
	get.Header.Set("Authorization", "Bearer issue-fixture-token")
	stream, err := http.DefaultClient.Do(get)
	require.NoError(t, err)
	defer stream.Body.Close()
	require.Equal(t, http.StatusOK, stream.StatusCode)
	require.Equal(t, "text/event-stream", stream.Header.Get("Content-Type"))
	require.NoError(t, handler.shutdown(streamCtx))
	requireCUACleanup(t, cleanups, 3)
	_, err = io.ReadAll(stream.Body)
	require.NoError(t, err)
	require.Empty(t, cleanups)
	require.EqualValues(t, 3, registrations.Load())
}

func TestCUAHTTPIdleCleanup(t *testing.T) {
	closed := make(chan int32, 1)
	endpoint, _, _ := startCUATestHTTP(t, 250*time.Millisecond, func(*mcp.Server) func() error {
		return func() error { closed <- 1; return nil }
	})
	session := initializeCUA(t, endpoint, "topic")
	requireCUACleanup(t, closed, 1)
	status, _, _ := sendCUA(t, endpoint, http.MethodDelete, "topic", session, "")
	require.Equal(t, http.StatusNotFound, status)
}

func requireCUACleanup(t *testing.T, cleanups <-chan int32, id int32) {
	t.Helper()
	select {
	case value := <-cleanups:
		require.Equal(t, id, value)
	case <-time.After(3 * time.Second):
		t.Fatalf("CUA MCP session %d was not cleaned up", id)
	}
}
