package core

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const cuaInitializeRequest = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`

func seedCUABindings(t *testing.T, store *Store) {
	t.Helper()
	result, err := store.db.ExecContext(t.Context(), "UPDATE session_bindings SET token=? WHERE role=?",
		"router-fixture-token", "router")
	require.NoError(t, err)
	count, err := result.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
	for _, role := range []string{"issue", "ticket"} {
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
	callStarted := make(chan struct{}, 1)
	callCanceled := make(chan struct{}, 1)
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/relay-prefix/relay/v1/machines" {
			http.NotFound(w, r)
			return
		}
		callStarted <- struct{}{}
		<-r.Context().Done()
		callCanceled <- struct{}{}
	}))
	t.Cleanup(relay.Close)
	server, closeCore := startCUACoreWithRelay(t, relay.URL+"/relay-prefix", 0)
	endpoint := server.Endpoint()
	for _, tc := range []struct {
		role string
		code int
	}{{"", http.StatusUnauthorized}, {"absent", http.StatusUnauthorized}, {"router", http.StatusForbidden}} {
		status, session, _ := sendCUA(t, endpoint, http.MethodPost, tc.role, "", cuaInitializeRequest)
		require.Equal(t, tc.code, status)
		require.Empty(t, session)
	}
	issue := initializeCUA(t, endpoint, "issue")
	secondIssue := initializeCUA(t, endpoint, "issue")
	ticket := initializeCUA(t, endpoint, "ticket")
	require.NotEqual(t, issue, secondIssue)
	require.NotEqual(t, secondIssue, ticket)
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
		status, _, _ := sendCUA(t, endpoint, method, "ticket", issue, `{"jsonrpc":"2.0","id":2,"method":"ping"}`)
		require.Equal(t, http.StatusForbidden, status, "%s", method)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	tool := `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"list_computers","arguments":{}}}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+cuaMCPPath, strings.NewReader(tool))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(cuaSessionHeader, issue)
	req.Header.Set("Authorization", "Bearer issue-fixture-token")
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
		t.Fatal("CUA tool call did not reach the Relay")
	}
	status, _, body := sendCUA(t, endpoint, http.MethodDelete, "issue", issue, "")
	require.Equal(t, http.StatusNoContent, status, "%s", body)
	select {
	case <-callCanceled:
	case <-ctx.Done():
		t.Fatal("closing the MCP session did not cancel the Relay request")
	}
	require.NoError(t, <-httpFinished)
	status, _, _ = sendCUA(t, endpoint, http.MethodPost, "issue", issue, `{"jsonrpc":"2.0","id":2,"method":"ping"}`)
	require.Equal(t, http.StatusNotFound, status)

	streamCtx, cancelStream := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancelStream()
	get, err := http.NewRequestWithContext(streamCtx, http.MethodGet, endpoint+cuaMCPPath, http.NoBody)
	require.NoError(t, err)
	get.Header.Set("Accept", "text/event-stream")
	get.Header.Set(cuaSessionHeader, ticket)
	get.Header.Set("Authorization", "Bearer ticket-fixture-token")
	stream, err := http.DefaultClient.Do(get)
	require.NoError(t, err)
	defer stream.Body.Close()
	require.Equal(t, http.StatusOK, stream.StatusCode)
	require.Equal(t, "text/event-stream", stream.Header.Get("Content-Type"))
	require.NoError(t, closeCore())
	_, err = io.ReadAll(stream.Body)
	require.NoError(t, err)
}
