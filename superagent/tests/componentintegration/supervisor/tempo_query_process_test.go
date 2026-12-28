package supervisor_test

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func TestTempoTraceQueryAcrossProcessEntrypoints(t *testing.T) {
	binary := corefixture.PrebuiltCore(t)
	at := time.Date(2025, 4, 9, 12, 0, 0, 500_000_000, time.UTC)
	const window = 7 * 24 * time.Hour
	start := at.Add(-window)
	end := at.Add(window)
	const (
		largeTraceID     = "00000000000000000000000000000001"
		missingTraceID   = "00000000000000000000000000000002"
		emptyTraceID     = "00000000000000000000000000000003"
		oversizedTraceID = "00000000000000000000000000000004"
		rejectedTraceID  = "00000000000000000000000000000005"
		malformedTraceID = "00000000000000000000000000000006"
	)
	partialTrace := tempoFixtureTrace(t, at, start, end)
	var manySpans strings.Builder
	manySpans.WriteString(`{"trace":{"resourceSpans":[{"scopeSpans":[{"spans":[`)
	for id := 1001; id > 0; id-- {
		if id != 1001 {
			manySpans.WriteByte(',')
		}
		fmt.Fprintf(&manySpans, `{"traceId":%q,"spanId":"%016x","startTimeUnixNano":%d,"endTimeUnixNano":%d}`,
			largeTraceID, id, at.UnixNano(), at.UnixNano())
	}
	manySpans.WriteString(`]}]}]}}`)
	oversized := `{"trace":{},"message":"` + strings.Repeat("x", 8<<20) + `"}`
	for _, mode := range []string{"standalone", "supervised"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "tempo.txt"), []byte("tempo-reader\nquery-fixture\n"), 0o600))
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				const prefix = "/trace-proxy/api/v2/traces/"
				assert.Equal(t, http.MethodGet, r.Method)
				assert.True(t, strings.HasPrefix(r.URL.Path, prefix), r.URL.Path)
				fixtureQueryAuth(t, r, "tempo-reader")
				assert.Equal(t, strconv.FormatInt(start.Unix(), 10), r.URL.Query().Get("start"))
				assert.Equal(t, strconv.FormatInt(end.Unix()+1, 10), r.URL.Query().Get("end"))
				assert.Equal(t, "false", r.URL.Query().Get("span_pruning"))
				switch strings.TrimPrefix(r.URL.Path, prefix) {
				case fixtureTraceID:
					io.WriteString(w, partialTrace)
				case largeTraceID:
					io.WriteString(w, manySpans.String())
				case missingTraceID:
					w.WriteHeader(http.StatusNotFound)
				case emptyTraceID:
					io.WriteString(w, `{"trace":{}}`)
				case oversizedTraceID:
					io.WriteString(w, oversized)
				case rejectedTraceID:
					http.Error(w, "upstream failure details", http.StatusBadGateway)
				case malformedTraceID:
					io.WriteString(w, `{"unexpected":"upstream failure details"}`)
				default:
					t.Error("unexpected Tempo query path:", r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			t.Cleanup(upstream.Close)
			queries := fmt.Sprintf("traceQuery:\n  backend: tempo\n  endpoint: %s/trace-proxy/\n  credentialFile: ./tempo.txt\n", upstream.URL)
			process := startCoreEntrypoint(t, binary, mode, dir, queries, "PATH="+dir)
			lookup := process.startup(t).Endpoint + "/apis/core/v1/telemetry/traces/"
			query := "?at=" + url.QueryEscape(at.Format(time.RFC3339Nano))

			status, body := queryCore(t, lookup+fixtureTraceID+query)
			require.Equal(t, http.StatusOK, status, body)
			require.JSONEq(t, `{
				"traceId":"db64663e60fb444b8a93ea9c06c24413",
				"startedAt":"2025-04-09T12:00:00.5Z",
				"truncated":true,
				"spans":[
					{"id":"0000000000000001","name":"root","service":"core","offsetUs":0,"durationUs":950,"status":0},
					{"id":"0000000000000002","parentId":"0000000000000001","name":"child","service":"core","offsetUs":10.25,"durationUs":6,"status":2,
					 "role":"router","tool":"status","action":"read","outcome":"error","callerId":"caller-1","eventId":"event-1"},
					{"id":"0000000000000003","parentId":"0000000000000001","name":"sibling","service":"mass","offsetUs":10.25,"durationUs":1,"status":1}
				]
			}`, body)

			status, body = queryCore(t, lookup+largeTraceID+query)
			require.Equal(t, http.StatusOK, status, body)
			var limited struct {
				Truncated bool
				Spans     []struct{ ID string }
			}
			require.NoError(t, json.Unmarshal([]byte(body), &limited))
			require.True(t, limited.Truncated)
			require.Len(t, limited.Spans, 1000)
			assert.Equal(t, "0000000000000001", limited.Spans[0].ID)
			assert.Equal(t, "00000000000003e8", limited.Spans[999].ID)

			for _, tc := range []struct {
				id, message string
				status      int
			}{
				{missingTraceID, "Trace has no spans in the search window", http.StatusNotFound},
				{emptyTraceID, "Trace has no spans in the search window", http.StatusNotFound},
				{rejectedTraceID, "Trace query source rejected the search", http.StatusServiceUnavailable},
				{oversizedTraceID, "invalid or oversized Trace search response", http.StatusServiceUnavailable},
				{malformedTraceID, "invalid or oversized Trace search response", http.StatusServiceUnavailable},
			} {
				status, body := queryCore(t, lookup+tc.id+query)
				assert.Equal(t, tc.status, status, body)
				assert.Contains(t, body, tc.message)
				assert.NotContains(t, body, "upstream failure details")
			}
			require.NoError(t, process.cmd.Process.Signal(syscall.SIGTERM))
			require.NoError(t, process.wait(t), readFixtureFile(t, process.logs))
		})
	}
}

func tempoFixtureTrace(t *testing.T, at, start, end time.Time) string {
	t.Helper()
	traceID, err := hex.DecodeString(fixtureTraceID)
	require.NoError(t, err)
	return fmt.Sprintf(`{
		"status":"PARTIAL",
		"trace":{"resourceSpans":[
			{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"mass"}}]},"scopeSpans":[
				{"spans":[{"traceId":%[1]q,"spanId":"AAAAAAAAAAM=","parentSpanId":"AAAAAAAAAAE=","name":"sibling",
				 "startTimeUnixNano":"%[3]d","endTimeUnixNano":%[5]d,"status":{"code":1}}]}
			]},
			{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"core"}}]},"scopeSpans":[
				{"spans":[
					{"traceId":%[1]q,"spanId":"AAAAAAAAAAI=","parentSpanId":"AAAAAAAAAAE=","name":"child",
					 "startTimeUnixNano":"%[3]d","endTimeUnixNano":"%[4]d","status":{"code":"STATUS_CODE_ERROR"},
					 "attributes":[{"key":"superagent.role","value":{"stringValue":"router"}},
					 {"key":"superagent.tool","value":{"stringValue":"status"}},
					 {"key":"superagent.action","value":{"stringValue":"read"}},
					 {"key":"superagent.outcome","value":{"stringValue":"error"}},
					 {"key":"superagent.caller.id","value":{"stringValue":"caller-1"}},
					 {"key":"superagent.event.id","value":{"stringValue":"event-1"}},
					 {"key":"unrequested","value":{"stringValue":"unrequested value"}}]},
					{"traceId":%[1]q,"spanId":"AAAAAAAAAAI=","name":"duplicate",
					 "startTimeUnixNano":"%[3]d","endTimeUnixNano":"%[4]d"},
					{"traceId":%[1]q,"spanId":"AAAAAAAAAAQ=","name":"before window",
					 "startTimeUnixNano":"%[7]d","endTimeUnixNano":"%[7]d"},
					{"traceId":%[1]q,"spanId":"AAAAAAAAAAU=","name":"after window",
					 "startTimeUnixNano":"%[8]d","endTimeUnixNano":"%[8]d"},
					{"traceId":"AAAAAAAAAAAAAAAAAAAAAQ==","spanId":"AAAAAAAAAAY=","name":"other trace",
					 "startTimeUnixNano":"%[3]d","endTimeUnixNano":"%[4]d"},
					{"traceId":%[1]q,"spanId":"AAAAAAAAAAc=","name":"invalid duration",
					 "startTimeUnixNano":"%[4]d","endTimeUnixNano":"%[3]d"},
					{"traceId":%[1]q,"spanId":"bad ID","name":"invalid ID",
					 "startTimeUnixNano":"%[3]d","endTimeUnixNano":"%[4]d"}
				]},
				{"spans":[{"traceId":%[1]q,"spanId":"AAAAAAAAAAE=","name":"root",
				 "startTimeUnixNano":"%[2]d","endTimeUnixNano":"%[6]d"}]}
			]}
		]}
	}`, base64.StdEncoding.EncodeToString(traceID), at.UnixNano(), at.Add(10250*time.Nanosecond).UnixNano(),
		at.Add(16750*time.Nanosecond).UnixNano(), at.Add(11500*time.Nanosecond).UnixNano(), at.Add(950*time.Microsecond).UnixNano(),
		start.Add(-time.Nanosecond).UnixNano(), end.Add(time.Nanosecond).UnixNano(),
	)
}
