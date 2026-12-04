package core

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestObserverTraceReadProjectsKnownFields(t *testing.T) {
	id := "db64663e60fb444b8a93ea9c06c24413"
	emptyID := "ffffffffffffffffffffffffffffffff"
	spanID, childID := "5b147a1058d5e09f", "6a147a1058d5e09f"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.String() != "/api/default/_search?type=traces" {
			t.Error("unexpected trace query route")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var request struct {
			Query struct {
				SQL     string
				EndTime int64 `json:"end_time"`
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error("unexpected trace search query")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		const query = `SELECT * FROM "default" WHERE trace_id = '%s' ORDER BY start_time,span_id`
		if request.Query.SQL == fmt.Sprintf(query, emptyID) {
			_, _ = fmt.Fprint(w, `{"hits":[]}`)
			return
		}
		if request.Query.SQL != fmt.Sprintf(query, id) {
			t.Error("unexpected trace search query")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		start := time.UnixMicro(request.Query.EndTime).Add(-time.Second).UnixNano()
		_, _ = fmt.Fprintf(w, `{"hits":[
 {"trace_id":%q,"span_id":%q,"operation_name":"request","start_time":%d,"duration":1000},
 {"trace_id":%q,"span_id":%q,"reference_parent_span_id":%q,"operation_name":"update_ticket","start_time":%d,"duration":42,"status_code":2,"service_name":"superagent-core","superagent_role":"ticket","superagent_tool":"update_ticket","superagent_action":"edit","superagent_outcome":"error","superagent_caller_id":"fixture-caller","superagent_event_id":"fixture-event","private_input":"secret"},
 {"trace_id":"ffffffffffffffffffffffffffffffff","span_id":%q,"start_time":%d,"duration":10}
 ]}`, id, spanID, start, id, childID, spanID, start+137000, childID, start+137000)
	}))
	t.Cleanup(server.Close)
	dir := t.TempDir()
	configPath := filepath.Join(dir, "core.yaml")
	data := fmt.Sprintf(`traceQuery:
  backend: openobserve
  endpoint: %q
`, server.URL+"/api/default")
	require.NoError(t, os.WriteFile(configPath, []byte(data), 0o600))
	config, err := LoadConfig(configPath)
	require.NoError(t, err)
	reader, err := openTraceQuery(config.TraceQuery)
	require.NoError(t, err)
	require.NotNil(t, reader)
	t.Cleanup(reader.Close)
	s, httpServer := startCoreResourceFixture(t)
	s.traceQuery = reader
	path := telemetryTracePath + "/" + id
	status, _, body := resourceRequest(t, httpServer.URL, http.MethodGet, path)
	require.Equal(t, http.StatusOK, status, "%s", body)
	var result telemetryTrace
	require.NoError(t, json.Unmarshal(body, &result))
	require.Len(t, result.Spans, 2)
	require.Equal(t, spanID, result.Spans[1].ParentID)
	require.InDelta(t, 137, result.Spans[1].OffsetUS, 0)
	require.Equal(t, telemetrySpan{
		ID: childID, ParentID: spanID, Name: "update_ticket", Service: "superagent-core",
		OffsetUS: 137, DurationUS: 42, Status: 2, Role: "ticket", Tool: "update_ticket",
		Action: "edit", Outcome: "error", CallerID: "fixture-caller", EventID: "fixture-event",
	}, result.Spans[1])
	require.NotContains(t, string(body), "secret")
	status, _, body = resourceRequest(t, httpServer.URL, http.MethodHead, path)
	require.Equal(t, http.StatusOK, status)
	require.Empty(t, body)
	status, _, body = resourceRequest(t, httpServer.URL, http.MethodGet, path+"?at=invalid")
	require.Equal(t, http.StatusBadRequest, status)
	require.Contains(t, string(body), "invalid Trace time anchor")
	status, _, body = resourceRequest(t, httpServer.URL, http.MethodGet, telemetryTracePath+"/"+emptyID)
	require.Equal(t, http.StatusNotFound, status)
	require.Contains(t, string(body), "Trace has no spans in the search window")
}

func TestObserverTicketReportReads(t *testing.T) {
	s, server := startCoreResourceFixture(t)
	db, ctx := s.store.db, t.Context()
	_, err := db.ExecContext(ctx, `
INSERT INTO topics(created_at,body,creation_key,creation_digest) VALUES('2026-01-01','{}','topic','');
INSERT INTO tickets(topic_id,number,created_at,body,creation_key,creation_digest) VALUES
 ('mass-t1',1,'2026-01-02','{"goalRevision":2,"currentSessionBindingId":"binding","reports":[
 {"id":"mass-t1-t1-r1","eventId":"report-event","sessionBindingId":"binding","goalRevision":2,"summary":"Report evidence","historical":false,"sequence":17},
 {"id":"mass-t1-t1-r2","sessionBindingId":"earlier","goalRevision":2,"historical":false},
 {"id":"mass-t1-t1-r3","sessionBindingId":"binding","goalRevision":1,"historical":false},
 {"id":"mass-t1-t1-r4","sessionBindingId":"binding","goalRevision":2,"historical":true}
 ]}','first',''),
 ('mass-t1',2,'2026-01-02','{"reports":[{"id":"mass-t1-t2-r1","summary":"Other evidence"}]}','second','');`)
	require.NoError(t, err)
	const traceID = "db64663e60fb444b8a93ea9c06c24413"
	_, err = db.ExecContext(ctx, `INSERT INTO trace_associations VALUES('internal-events','report-event','enqueue',0,?,'',?)`, "00-"+traceID+"-5b147a1058d5e09f-01", now())
	require.NoError(t, err)
	_, err = s.store.List(ctx, "reports", "", "", 1)
	require.Equal(t, "not_found", errorCode(err))
	_, err = s.store.Get(ctx, "reports", "mass-t1-t1-r1")
	require.Equal(t, "not_found", errorCode(err))
	const ticketPath = APIPrefix + "/tickets/mass-t1-t1"
	const reportPath = ticketPath + "/reports/mass-t1-t1-r1"
	for _, trace := range []string{"", "?trace=true"} {
		status, _, body := resourceRequest(t, server.URL, http.MethodGet, ticketPath+trace)
		require.Equal(t, http.StatusOK, status, "%s", body)
		var ticket struct{ Reports []map[string]any }
		require.NoError(t, json.Unmarshal(body, &ticket))
		require.Len(t, ticket.Reports, 4)
		for i, r := range ticket.Reports {
			require.Equal(t, fmt.Sprintf("mass-t1-t1-r%d", i+1), r["id"])
			require.Equal(t, i == 0, r["current"])
			require.Equal(t, i == 3, r["historical"])
			require.NotContains(t, r, "sequence")
		}
		status, _, body = resourceRequest(t, server.URL, http.MethodGet, reportPath+trace)
		require.Equal(t, http.StatusOK, status, "%s", body)
		var report map[string]any
		require.NoError(t, json.Unmarshal(body, &report))
		require.Equal(t, ticket.Reports[0], report)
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
	for _, path := range []string{ticketPath + "/reports/mass-t1-t2-r1", ticketPath + "/reports/absent", APIPrefix + "/tickets/absent/reports/mass-t1-t1-r1"} {
		status, _, body := resourceRequest(t, server.URL, http.MethodGet, path)
		require.Equal(t, http.StatusNotFound, status)
		require.Contains(t, string(body), "not_found")
	}
	for _, q := range []string{"", "?trace=true", "?preview=true", "?preview=true&trace=true"} {
		status, _, body := resourceRequest(t, server.URL, http.MethodGet, APIPrefix+"/tickets"+q)
		require.Equal(t, http.StatusOK, status)
		require.NotContains(t, string(body), `"reports"`)
		require.NotContains(t, string(body), "Report evidence")
	}
}
