package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg/triggeridentity"
)

func TestCoreSharedAdmission(t *testing.T) {
	server, _ := startCoreResourceFixture(t)
	server.observerLife = t.Context()
	api := server.newHTTPAPI()
	entered := make(chan struct{}, 256)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	api.registerRaw(huma.Operation{Method: "GET", Path: "/blocked", Responses: map[string]*huma.Response{}}, func(http.ResponseWriter, *http.Request) {
		entered <- struct{}{}
		<-release
	})
	request := func(method, path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		api.router.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), method, path, http.NoBody))
		return w
	}
	var active sync.WaitGroup
	for range 256 {
		active.Go(func() { request("GET", "/blocked") })
	}
	deadline := time.After(5 * time.Second)
	for range 256 {
		select {
		case <-entered:
		case <-deadline:
			t.Fatal("256 requests did not enter")
		}
	}
	const binding = coreResourcePrefix + "session-bindings/missing"
	for _, path := range []string{binding + "/chat/live", binding + "/live"} {
		w := request("GET", path)
		require.Equal(t, 404, w.Code, path)
		require.NotContains(t, w.Body.String(), "route not found")
	}
	for _, route := range []struct{ method, path string }{
		{"GET", binding + "/history"},
		{"HEAD", binding + "/history"},
		{"HEAD", binding + "/live"},
		{"GET", coreResourcePrefix + "threads"},
		{"HEAD", coreResourcePrefix + "threads"},
		{"POST", triggerMessagesPath},
		{"POST", "/apis/mcp/router"},
	} {
		w := request(route.method, route.path)
		require.Equal(t, 429, w.Code)
		require.Equal(t, "1", w.Header().Get("Retry-After"))
		if route.method == "HEAD" {
			require.Empty(t, w.Body.String())
		} else {
			require.JSONEq(t, `{"error":{"code":"too_many_requests","message":"Core request limit reached","retryable":true}}`, w.Body.String())
		}
	}
	require.Equal(t, 200, request("GET", "/livez").Code)
	require.Equal(t, 404, request("GET", MassdMountPath+"/livez").Code)
	unblock()
	active.Wait()
	require.Equal(t, 200, request("GET", coreResourcePrefix+"threads").Code)
	require.Equal(t, 401, request("POST", triggerMessagesPath).Code)
}

func TestCoreRequestBodyLimits(t *testing.T) {
	cfg := testStoreConfig(t)
	store, err := OpenStore(t.Context(), cfg, TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	credentials, err := cfg.loadCredentials(true)
	require.NoError(t, err)
	api := (&Server{store: store, credentials: credentials}).newHTTPAPI()
	const limit = 32 << 20
	padding := strings.Repeat(" ", limit)
	for _, tc := range []struct {
		path, body string
		status     int
	}{
		{triggerMessagesPath, `{"operationId":"first","message":{"sourceMessageId":"first","threadId":"issue","routingPolicy":"router","content":[{"type":"text","text":"hello"}]}}`, 200},
		{coreResourcePrefix + "session-bindings/missing/chat", `{"action":"cancel"}`, 404},
	} {
		for _, size := range []int{limit, limit + 1} {
			body := tc.body + padding[:size-len(tc.body)]
			req := httptest.NewRequestWithContext(t.Context(), "POST", tc.path, strings.NewReader(body))
			req.ContentLength = -1
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+credentials.triggerToken)
			req.Header.Set(triggeridentity.SourceHeader, "github")
			req.Header.Set(triggeridentity.AccountHeader, "1")
			w := httptest.NewRecorder()
			api.router.ServeHTTP(w, req)
			if size == limit {
				require.Equal(t, tc.status, w.Code, w.Body.String())
			} else {
				require.Equal(t, 413, w.Code, w.Body.String())
				require.Contains(t, w.Body.String(), "request_too_large")
			}
		}
	}
}
