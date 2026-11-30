package core

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestObserverTraceReadProjectsKnownFields(t *testing.T) {
	id := "db64663e60fb444b8a93ea9c06c24413"
	spanID, childID := "5b147a1058d5e09f", "6a147a1058d5e09f"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.String() != "/api/default/_search?type=traces" {
			t.Error("unexpected trace query route")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var request struct{ Query struct{ SQL string } }
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Query.SQL != fmt.Sprintf(`SELECT * FROM "default" WHERE trace_id = '%s' ORDER BY start_time,span_id`, id) {
			t.Error("unexpected trace search query")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = fmt.Fprintf(w, `{"hits":[
 {"trace_id":%q,"span_id":%q,"operation_name":"request","start_time":1795196579345675000,"duration":1000},
 {"trace_id":%q,"span_id":%q,"reference_parent_span_id":%q,"operation_name":"update_issue","start_time":1795196579345812000,"duration":42,"superagent_role":"issue","private_input":"secret"},
 {"trace_id":"ffffffffffffffffffffffffffffffff","span_id":%q,"start_time":1795196579345812000,"duration":10}
 ]}`, id, spanID, id, childID, spanID, childID)
	}))
	t.Cleanup(server.Close)
	dir := t.TempDir()
	configPath := filepath.Join(dir, "core.yaml")
	data := fmt.Sprintf(`openobserve:
  endpoint: %q
`, server.URL)
	require.NoError(t, os.WriteFile(configPath, []byte(data), 0o600))
	config, err := LoadConfig(configPath)
	require.NoError(t, err)
	reader, err := newObserverTraceReader(config.OpenObserve)
	require.NoError(t, err)
	require.NotNil(t, reader)
	t.Cleanup(reader.client.CloseIdleConnections)
	s, httpServer := startCoreResourceFixture(t)
	s.observerTraces = reader
	path := telemetryTracePath + "/" + id
	status, _, body := resourceRequest(t, httpServer.URL, http.MethodGet, path)
	require.Equal(t, http.StatusOK, status, "%s", body)
	var result telemetryTrace
	require.NoError(t, json.Unmarshal(body, &result))
	require.Len(t, result.Spans, 2)
	require.Equal(t, spanID, result.Spans[1].ParentID)
	require.InDelta(t, 137, result.Spans[1].OffsetUS, 0)
	require.EqualValues(t, 42, result.Spans[1].DurationUS)
	require.NotContains(t, string(body), "secret")
	status, _, body = resourceRequest(t, httpServer.URL, http.MethodHead, path)
	require.Equal(t, http.StatusOK, status)
	require.Empty(t, body)
	status, _, body = resourceRequest(t, httpServer.URL, http.MethodGet, path+"?at=invalid")
	require.Equal(t, http.StatusBadRequest, status)
	require.Contains(t, string(body), "invalid Trace time anchor")
}

func TestObserverIssueReportReads(t *testing.T) {
	s, server := startCoreResourceFixture(t)
	db, ctx := s.store.db, t.Context()
	_, err := db.ExecContext(ctx, `
INSERT INTO topics(created_at,body,creation_key,creation_digest) VALUES('2026-01-01','{}','topic','');
INSERT INTO issues(topic_id,number,created_at,body,creation_key,creation_digest) VALUES
 ('mass-t1',1,'2026-01-02','{"goalRevision":2,"currentSessionBindingId":"binding","reports":[
 {"id":"mass-t1-i1-r1","eventId":"report-event","sessionBindingId":"binding","goalRevision":2,"summary":"Report evidence","historical":false,"sequence":17},
 {"id":"mass-t1-i1-r2","sessionBindingId":"earlier","goalRevision":2,"historical":false},
 {"id":"mass-t1-i1-r3","sessionBindingId":"binding","goalRevision":1,"historical":false},
 {"id":"mass-t1-i1-r4","sessionBindingId":"binding","goalRevision":2,"historical":true}
 ]}','first',''),
 ('mass-t1',2,'2026-01-02','{"reports":[{"id":"mass-t1-i2-r1","summary":"Other evidence"}]}','second','');`)
	require.NoError(t, err)
	const traceID = "db64663e60fb444b8a93ea9c06c24413"
	_, err = db.ExecContext(ctx, `INSERT INTO trace_associations VALUES('internal-events','report-event','enqueue',0,?,'',?)`, "00-"+traceID+"-5b147a1058d5e09f-01", now())
	require.NoError(t, err)
	_, err = s.store.List(ctx, "reports", "", "", 1)
	require.Equal(t, "not_found", errorCode(err))
	_, err = s.store.Get(ctx, "reports", "mass-t1-i1-r1")
	require.Equal(t, "not_found", errorCode(err))
	const issuePath = APIPrefix + "/issues/mass-t1-i1"
	const reportPath = issuePath + "/reports/mass-t1-i1-r1"
	for _, trace := range []string{"", "?trace=true"} {
		status, _, body := resourceRequest(t, server.URL, http.MethodGet, issuePath+trace)
		require.Equal(t, http.StatusOK, status, "%s", body)
		var issue struct{ Reports []map[string]any }
		require.NoError(t, json.Unmarshal(body, &issue))
		require.Len(t, issue.Reports, 4)
		for i, r := range issue.Reports {
			require.Equal(t, fmt.Sprintf("mass-t1-i1-r%d", i+1), r["id"])
			require.Equal(t, i == 0, r["current"])
			require.Equal(t, i == 3, r["historical"])
			require.NotContains(t, r, "sequence")
		}
		status, _, body = resourceRequest(t, server.URL, http.MethodGet, reportPath+trace)
		require.Equal(t, http.StatusOK, status, "%s", body)
		var report map[string]any
		require.NoError(t, json.Unmarshal(body, &report))
		require.Equal(t, issue.Reports[0], report)
		require.Equal(t, "Report evidence", report["summary"])
		require.Equal(t, "binding", report["sessionBindingId"])
		if trace == "" {
			require.NotContains(t, report, "traceAssociations")
		} else {
			require.Equal(t, []any{map[string]any{"phase": "enqueue", "traceId": traceID}}, report["traceAssociations"])
		}
		status, _, body = resourceRequest(t, server.URL, http.MethodHead, reportPath+trace)
		require.Equal(t, http.StatusOK, status)
		require.Empty(t, body)
	}
	for _, path := range []string{issuePath + "/reports/mass-t1-i2-r1", issuePath + "/reports/absent", APIPrefix + "/issues/absent/reports/mass-t1-i1-r1"} {
		status, _, body := resourceRequest(t, server.URL, http.MethodGet, path)
		require.Equal(t, http.StatusNotFound, status)
		require.Contains(t, string(body), "not_found")
	}
	for _, q := range []string{"", "?trace=true", "?preview=true", "?preview=true&trace=true"} {
		status, _, body := resourceRequest(t, server.URL, http.MethodGet, APIPrefix+"/issues"+q)
		require.Equal(t, http.StatusOK, status)
		require.NotContains(t, string(body), `"reports"`)
		require.NotContains(t, string(body), "Report evidence")
	}
}
