package telemetryquery_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/internal/telemetryquery"
)

const traceID = "db64663e60fb444b8a93ea9c06c24413"

func TestOpenObserveTraceQueriesProjectSpans(t *testing.T) {
	const root, child, third = "0000000000000001", "0000000000000002", "0000000000000003"
	start := time.Unix(1000, 0).UTC()
	end := start.Add(10 * time.Second)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/proxy/api/review/_search?type=traces", r.URL.String())
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		user, pass, ok := r.BasicAuth()
		assert.True(t, ok)
		assert.Equal(t, "trace-user", user)
		assert.Equal(t, "fixture", pass)
		var body struct {
			Query struct {
				SQL   string
				Start int64 `json:"start_time"`
				End   int64 `json:"end_time"`
				Size  int
			}
		}
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, `SELECT * FROM "trace_fixture" WHERE trace_id = '`+traceID+`' ORDER BY start_time,span_id`, body.Query.SQL)
		assert.Equal(t, start.UnixMicro(), body.Query.Start)
		assert.Equal(t, end.UnixMicro(), body.Query.End)
		assert.Equal(t, 3, body.Query.Size)
		fmt.Fprintf(w, `{"total":7,"hits":[
{"span_id":%q,"trace_id":%q,"start_time":%d},
{"span_id":%q,"trace_id":%q,"start_time":%d,"reference_parent_span_id":%q,"operation_name":"tool","service_name":"superagent-core","status_code":2,"duration":123,"superagent_role":"issue","superagent_tool":"private-for-this-query"},
{"span_id":%q,"trace_id":%q,"start_time":%d},
{"span_id":%q,"trace_id":%q,"start_time":%d},
{"span_id":%q,"trace_id":%q,"start_time":%d},
{"span_id":"invalid","trace_id":%q,"start_time":%d},
{"span_id":"0000000000000005","trace_id":"ffffffffffffffffffffffffffffffff","start_time":%d}
]}`,
			third, traceID, end.UnixNano(), child, traceID, start.UnixNano(), root,
			root, traceID, start.UnixNano(), child, traceID, end.UnixNano(),
			"0000000000000004", traceID, start.Add(-time.Second).UnixNano(), traceID, start.UnixNano(), start.UnixNano())
	}))
	defer upstream.Close()
	endpoint, err := url.Parse(upstream.URL + "/proxy/api/review/")
	require.NoError(t, err)
	client, err := telemetryquery.NewOpenObserveTraceClient(endpoint, "trace_fixture", telemetryquery.BasicAuth{Username: "trace-user", Password: "fixture"})
	require.NoError(t, err)
	defer client.Close()

	result, err := client.Query(t.Context(), telemetryquery.TraceQuery{
		ID: traceID, Start: start, End: end, Limit: 2, AttributeKeys: []string{"superagent.role"},
	})
	require.NoError(t, err)
	require.True(t, result.Partial)
	require.Equal(t, []telemetryquery.Span{
		{ID: root, TraceID: traceID, Start: start},
		{
			ID: child, TraceID: traceID, Start: start, Duration: 123 * time.Microsecond,
			ParentID: root, Name: "tool", Service: "superagent-core", Status: 2, Attributes: map[string]string{"superagent.role": "issue"},
		},
	}, result.Spans)
}

func TestOpenObserveTraceQueryEmptyAndUpstreamFailure(t *testing.T) {
	query := telemetryquery.TraceQuery{ID: traceID, Start: time.Unix(1000, 0), End: time.Unix(2000, 0), Limit: 1000}
	var requests atomic.Int32
	const span = `{"span_id":"0000000000000001","trace_id":"` + traceID + `","start_time":1500000000000}`
	for _, test := range []struct {
		name, body string
		status     int
		err        string
	}{
		{name: "partial", status: 200, body: `{"hits":[` + span + `],"is_partial":true}`},
		{name: "empty", status: 200, body: `{"hits":[]}`, err: telemetryquery.ErrTraceNotFound.Error()},
		{name: "failed", status: 503, err: telemetryquery.ErrTraceRejected.Error()},
		{name: "malformed", status: 200, body: `{"hits":null}`, err: "invalid or oversized Trace search response"},
		{name: "oversized", status: 200, body: strings.Repeat(" ", (8<<20)+1), err: "invalid or oversized Trace search response"},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				var body struct{ Query struct{ SQL string } }
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				assert.Contains(t, body.Query.SQL, `FROM "default"`)
				w.WriteHeader(test.status)
				fmt.Fprint(w, test.body)
			}))
			defer upstream.Close()
			endpoint, err := url.Parse(upstream.URL + "/api/default")
			require.NoError(t, err)
			client, err := telemetryquery.NewOpenObserveTraceClient(endpoint, "", telemetryquery.BasicAuth{})
			require.NoError(t, err)
			defer client.Close()
			before := requests.Load()
			invalid := query
			invalid.ID = "invalid"
			_, err = client.Query(t.Context(), invalid)
			require.ErrorContains(t, err, "invalid Trace query")
			invalid = query
			invalid.End = invalid.Start
			_, err = client.Query(t.Context(), invalid)
			require.ErrorContains(t, err, "invalid Trace query")
			require.Equal(t, before, requests.Load())
			result, err := client.Query(t.Context(), query)
			if test.err != "" {
				require.ErrorContains(t, err, test.err)
				return
			}
			require.NoError(t, err)
			require.True(t, result.Partial)
		})
	}
}
