package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg/model"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
)

func TestResourceMetaSurvivesRestart(t *testing.T) {
	ctx := t.Context()
	config := testStoreConfig(t)
	config.Listen = "127.0.0.1:0"
	// Use an isolated MASS endpoint. The fixture has no Agent work to dispatch.
	peer := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(peer.Close)
	config.Massd = &MassdConfig{Endpoint: "ws" + strings.TrimPrefix(peer.URL, "http")}

	require.NoError(t, os.MkdirAll(config.DataDir, 0o700))
	seed, err := sql.Open("sqlite", filepath.Join(config.DataDir, "core.sqlite"))
	require.NoError(t, err)
	const stamp = "2026-01-01T00:00:00.000000000Z"
	_, err = seed.ExecContext(ctx, storage.Schema+`
PRAGMA application_id=1398096210;
PRAGMA user_version=41;
INSERT INTO issues(seq,created_at,body,creation_key,creation_digest) VALUES
 (1,'`+stamp+`','{"id":"mass-i1","revision":7,"updatedAt":"`+stamp+`"}','t1',''),
 (2,'`+stamp+`','{"id":"mass-i2","revision":3,"updatedAt":"`+stamp+`"}','t2','');
INSERT INTO tickets(issue_id,number,created_at,body,creation_key,creation_digest) VALUES
 ('mass-i1',1,'`+stamp+`','{"id":"mass-i1-t1","issueId":"mass-i1","revision":8,"updatedAt":"`+stamp+`"}','i1',''),
 ('mass-i1',2,'`+stamp+`','{"id":"mass-i1-t2","issueId":"mass-i1","revision":4,"updatedAt":"`+stamp+`"}','i2','');
UPDATE issues SET updated_at=created_at;
UPDATE tickets SET updated_at=created_at;
`)
	require.NoError(t, err)
	require.NoError(t, seed.Close())

	startCore := func() (*Server, func()) {
		server, startErr := StartWithContext(ctx, config, coreserver.TelemetryOptions{})
		require.NoError(t, startErr)
		done := make(chan error, 1)
		go func() { done <- server.Serve() }()
		stop := sync.OnceFunc(func() {
			require.NoError(t, server.Shutdown(context.WithoutCancel(ctx)))
			require.NoError(t, <-done)
		})
		t.Cleanup(stop)
		return server, stop
	}
	server, stop := startCore()
	token, err := ReadOperatorToken(config.AdminTokenPath())
	require.NoError(t, err)

	resources := []struct{ collection, id, sibling string }{
		{"issues", "mass-i1", "mass-i2"}, {"tickets", "mass-i1-t1", "mass-i1-t2"},
	}
	for _, resource := range resources {
		t.Run(resource.collection, func(t *testing.T) {
			endpoint := server.Endpoint()
			collection := APIPrefix + "/" + resource.collection
			object := collection + "/" + resource.id
			meta := object + "/meta/"
			query := collection + "?limit=1&updatedSince=2025-12-31T00:00:00Z"
			status, _, first := resourceRequest(t, endpoint, http.MethodGet, query)
			require.Equal(t, http.StatusOK, status, "%s", first)
			var page model.Page
			require.NoError(t, json.Unmarshal(first, &page))
			require.NotEmpty(t, page.NextCursor)
			next := query + "&cursor=" + url.QueryEscape(page.NextCursor)
			status, _, second := resourceRequest(t, endpoint, http.MethodGet, next)
			require.Equal(t, http.StatusOK, status, "%s", second)
			status, _, detail := resourceRequest(t, endpoint, http.MethodGet, object)
			require.Equal(t, http.StatusOK, status, "%s", detail)

			status, body := requestResourceMeta(t, endpoint, http.MethodGet, meta+"missing", token, "")
			require.Equal(t, http.StatusOK, status)
			require.JSONEq(t, "{}", body)

			const firstValue = `{"reference":"record-12","details":{"flags":[true,null,3]}}`
			const nextValue = `{"state":"confirmed"}`
			start := make(chan struct{})
			var writes sync.WaitGroup
			for namespace, value := range map[string]string{"workflow-a": firstValue, "workflow_b": nextValue} {
				writes.Go(func() {
					<-start
					code, response, sendErr := sendResourceMeta(t.Context(), endpoint, http.MethodPut, meta+namespace, token, value)
					if sendErr != nil {
						t.Error(sendErr)
						return
					}
					assert.Equal(t, http.StatusNoContent, code, "%s", response)
					assert.Empty(t, response)
				})
			}
			close(start)
			writes.Wait()
			status, body = requestResourceMeta(t, endpoint, http.MethodGet, meta+"workflow-a", token, "")
			require.Equal(t, http.StatusOK, status)
			require.JSONEq(t, firstValue, body)
			status, body = requestResourceMeta(t, endpoint, http.MethodPut, meta+"workflow-a", token, `{"replacement":42}`)
			require.Equal(t, http.StatusNoContent, status, "%s", body)
			status, body = requestResourceMeta(t, endpoint, http.MethodGet, meta+"workflow-a", token, "")
			require.Equal(t, http.StatusOK, status)
			require.JSONEq(t, `{"replacement":42}`, body)
			status, body = requestResourceMeta(t, endpoint, http.MethodGet, meta+"workflow_b", token, "")
			require.Equal(t, http.StatusOK, status)
			require.JSONEq(t, nextValue, body)

			status, body = requestResourceMeta(t, endpoint, http.MethodGet, collection+"/"+resource.sibling+"/meta/workflow-a", token, "")
			require.Equal(t, http.StatusOK, status)
			require.JSONEq(t, "{}", body)
			for path, before := range map[string][]byte{query: first, next: second, object: detail} {
				status, _, after := resourceRequest(t, endpoint, http.MethodGet, path)
				require.Equal(t, http.StatusOK, status, "%s", after)
				require.JSONEq(t, string(before), string(after), "core facts and pagination for %s", path)
			}
		})
	}

	stop()
	server, _ = startCore()
	for _, resource := range resources {
		meta := APIPrefix + "/" + resource.collection + "/" + resource.id + "/meta/"
		for namespace, expected := range map[string]string{"workflow-a": `{"replacement":42}`, "workflow_b": `{"state":"confirmed"}`} {
			status, body := requestResourceMeta(t, server.Endpoint(), http.MethodGet, meta+namespace, token, "")
			require.Equal(t, http.StatusOK, status, "%s", body)
			require.JSONEq(t, expected, body)
		}
	}
}

func TestResourceMetaRejectsUnauthorizedAndInvalidRequests(t *testing.T) {
	ctx := t.Context()
	config := testStoreConfig(t)
	store, err := OpenStore(ctx, config, coreserver.TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	const token = "test-operator"
	s := &Server{store: store, credentials: instanceCredentials{adminToken: token, triggerToken: "test-trigger"}}
	server := httptest.NewServer(s.newHTTPAPI().router)
	t.Cleanup(server.Close)
	const object = APIPrefix + "/issues/mass-i1/meta/"
	const metadata = object + "workflow"
	_, err = store.database().ExecContext(ctx, `INSERT INTO issues(created_at,body,creation_key,creation_digest) VALUES(?, '{}','issue','')`, model.Now())
	require.NoError(t, err)

	for _, tc := range []struct {
		name, method, path, token, body string
		code                            int
	}{
		{"unauthenticated_read", http.MethodGet, metadata, "", "", 401},
		{"unauthenticated_write", http.MethodPut, metadata, "", "{}", 401},
		{"trigger_credential", http.MethodPut, metadata, "test-trigger", "{}", 401},
		{"missing_record_read", http.MethodGet, APIPrefix + "/tickets/mass-i1-t1/meta/workflow", token, "", 404},
		{"missing_record_write", http.MethodPut, APIPrefix + "/issues/mass-i99/meta/workflow", token, "{}", 404},
		{"invalid_namespace", http.MethodPut, object + "a.b", token, "{}", 400},
		{"namespace_too_long", http.MethodGet, object + strings.Repeat("a", 65), token, "", 400},
		{"json_null", http.MethodPut, metadata, token, "null", 400},
		{"json_array", http.MethodPut, metadata, token, "[]", 400},
		{"json_trailing_value", http.MethodPut, metadata, token, "{} {}", 400},
		{"body_too_large", http.MethodPut, metadata, token, "{}" + strings.Repeat(" ", resourceMetaLimit-1), 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, body := requestResourceMeta(t, server.URL, tc.method, tc.path, tc.token, tc.body)
			require.Equal(t, tc.code, status, "%s", body)
		})
	}
	status, body := requestResourceMeta(t, server.URL, http.MethodPut, metadata, token, "{}"+strings.Repeat(" ", resourceMetaLimit-2))
	require.Equal(t, http.StatusNoContent, status, "%s", body)
	require.False(t, isTrustedResourceRead(metadata))
}

func requestResourceMeta(t *testing.T, endpoint, method, path, token, body string) (int, string) {
	t.Helper()
	status, raw, err := sendResourceMeta(t.Context(), endpoint, method, path, token, body)
	require.NoError(t, err)
	return status, raw
}

func sendResourceMeta(ctx context.Context, endpoint, method, path, token, body string) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint+path, strings.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	raw, err := io.ReadAll(response.Body)
	return response.StatusCode, string(raw), errors.Join(err, response.Body.Close())
}
