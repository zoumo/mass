package server

import (
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
)

func startCoreResourceFixture(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	return startConfiguredCoreResourceFixture(t, Config{})
}

func startConfiguredCoreResourceFixture(t *testing.T, config Config) (*Server, *httptest.Server) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "core.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	db.SetMaxOpenConns(1)
	_, err = db.ExecContext(t.Context(), storage.Schema+";"+storage.TraceAssociationSchema)
	require.NoError(t, err)
	store := &Store{
		config:      config,
		persistence: storage.FromDB(db), telemetry: newCoreTelemetry(TelemetryOptions{}),
		bindingRedaction: bindingRedactionCache{readGate: make(chan struct{}, 1)},
	}
	store.issue = store.newIssueService()
	store.ticket = store.newTicketService()
	s := &Server{config: config, store: store}
	httpServer := httptest.NewUnstartedServer(nil)
	s.listener = httpServer.Listener
	httpServer.Config.Handler = s.guardHTTP(s.newHTTPAPI().router)
	httpServer.Start()
	t.Cleanup(httpServer.Close)
	return s, httpServer
}

func resourceRequest(t *testing.T, endpoint, method, path string) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, endpoint+path, http.NoBody)
	require.NoError(t, err)
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { require.NoError(t, res.Body.Close()) }()
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return res.StatusCode, res.Header, body
}

func TestThreadResourceEscapedID(t *testing.T) {
	s, server := startCoreResourceFixture(t)
	const threadID = "https://example.test/projects/a%2Fb/name?cursor=10%25&N=中文#marker"
	_, err := s.store.database().ExecContext(t.Context(), "INSERT INTO threads(id,source,native_id,created_at,last_message_at) VALUES(?,'fixture','native',?,'')", threadID, model.Now())
	require.NoError(t, err)
	backend, err := url.Parse(server.URL)
	require.NoError(t, err)
	proxy := httptest.NewServer(&httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(backend) }})
	t.Cleanup(proxy.Close)
	path := "/apis/core/v1/threads/" + url.PathEscape(threadID)
	for _, endpoint := range []string{server.URL, proxy.URL} {
		status, header, body := resourceRequest(t, endpoint, http.MethodGet, path)
		require.Equal(t, http.StatusOK, status, "%s", body)
		require.Equal(t, "application/json", header.Get("Content-Type"))
		var found model.Thread
		require.NoError(t, json.Unmarshal(body, &found))
		require.Equal(t, threadID, found.ID)
		status, _, body = resourceRequest(t, endpoint, http.MethodHead, path)
		require.Equal(t, http.StatusOK, status)
		require.Empty(t, body)
	}
	status, header, _ := resourceRequest(t, server.URL, http.MethodPost, path)
	require.Equal(t, http.StatusMethodNotAllowed, status)
	require.ElementsMatch(t, []string{http.MethodGet, http.MethodHead}, header.Values("Allow"))
}

func TestInternalEventResourceMessageFilter(t *testing.T) {
	s, server := startCoreResourceFixture(t)
	_, err := s.store.database().ExecContext(t.Context(), `
INSERT INTO work_items(type,title,workspace,status,revision,created_at,updated_at,creation_key) VALUES('issue','Saved Issue','','active',1,'2026-01-01','2026-01-01','fixture');
INSERT INTO internal_events(event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,requires_delivery,internal_info,refs,created_at,delivery_status) VALUES
 ('original','routed_message','router','router','issue','mass-i1',1,'{"text":"delivery"}',
 '[{"kind":"trigger_message","id":"message-1"}]','2026-01-02','sent'),
 ('returned','route_request','issue','mass-i1','router','router',1,'{"reason":"re-route"}',
 '[{"kind":"trigger_message","id":"message-1"},{"kind":"internal_event","id":"original"}]','2026-01-03','pending'),
 ('independent','context_supplement','core','core','router','router',1,NULL,'[]','2026-01-04','pending');
INSERT INTO trace_associations VALUES('internal-events','returned','enqueue',0,'00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01','','2026-01-03');`)
	require.NoError(t, err)
	const collection = "/apis/core/v1/internal-events"
	const filter = "?messageId=message-1&limit=1&order=newest&preview=true&trace=true"
	status, _, body := resourceRequest(t, server.URL, http.MethodGet, collection+filter)
	require.Equal(t, http.StatusOK, status, "%s", body)
	var first model.Page
	require.NoError(t, json.Unmarshal(body, &first))
	require.Len(t, first.Items, 1)
	require.NotEmpty(t, first.NextCursor)
	require.Contains(t, string(first.Items[0]), `"event_id":"returned"`)
	require.Contains(t, string(first.Items[0]), `"issueTitle":"Saved Issue"`)
	require.Contains(t, string(first.Items[0]), `"traceId":"4bf92f3577b34da6a3ce929d0e0e4736"`)

	status, _, body = resourceRequest(t, server.URL, http.MethodGet, collection+filter+"&cursor="+url.QueryEscape(first.NextCursor))
	require.Equal(t, http.StatusOK, status, "%s", body)
	var second model.Page
	require.NoError(t, json.Unmarshal(body, &second))
	require.Len(t, second.Items, 1)
	require.Empty(t, second.NextCursor)
	require.Contains(t, string(second.Items[0]), `"event_id":"original"`)

	status, _, body = resourceRequest(t, server.URL, http.MethodGet, collection+"/returned?trace=true")
	require.Equal(t, http.StatusOK, status, "%s", body)
	require.Contains(t, string(body), `"issueId":"mass-i1"`)
	require.Contains(t, string(body), `"returnedEventId":"original"`)
	require.Contains(t, string(body), `"traceId":"4bf92f3577b34da6a3ce929d0e0e4736"`)
	status, _, body = resourceRequest(t, server.URL, http.MethodGet, collection+"/original")
	require.Equal(t, http.StatusOK, status, "%s", body)
	require.Contains(t, string(body), `"returned":true`)
	status, _, body = resourceRequest(t, server.URL, http.MethodGet, collection)
	require.Equal(t, http.StatusOK, status, "%s", body)
	require.Contains(t, string(body), `"event_id":"independent"`)
	status, _, body = resourceRequest(t, server.URL, http.MethodGet, collection+strings.Replace(filter, "message-1", "message-2", 1)+"&cursor="+first.NextCursor)
	require.Equal(t, http.StatusBadRequest, status, "%s", body)
	status, _, body = resourceRequest(t, server.URL, http.MethodHead, collection+"?limit=bad")
	require.Equal(t, http.StatusBadRequest, status)
	require.Empty(t, body)
}
