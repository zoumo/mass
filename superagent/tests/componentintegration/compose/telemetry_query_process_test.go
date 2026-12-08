package compose_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const fixtureTraceID = "db64663e60fb444b8a93ea9c06c24413"

func TestTelemetryQueriesAcrossProcessEntrypoints(t *testing.T) {
	binary := composeCoreExecutable(t)
	for _, mode := range []string{"serve", "compose"} {
		t.Run(mode, func(t *testing.T) {
			for _, tc := range []struct {
				name                             string
				metrics, trace, shared, redirect bool
			}{
				{name: "metrics only", metrics: true},
				{name: "trace only", trace: true},
				{name: "independent credentials", metrics: true, trace: true},
				{name: "shared credentials", metrics: true, trace: true, shared: true},
				{name: "redirects rejected", metrics: true, trace: true, redirect: true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					dir := t.TempDir()
					metricsUser, traceUser := "metrics-reader", "trace-reader"
					metricsFile, traceFile := "metrics.txt", "traces.txt"
					if tc.shared {
						traceUser, traceFile = metricsUser, metricsFile
					}
					for name, user := range map[string]string{metricsFile: metricsUser, traceFile: traceUser} {
						require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(user+"\r\nquery-fixture\r\n"), 0o600))
					}
					var redirects atomic.Int32
					upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						switch r.URL.Path {
						case "/metrics-prefix/api/fixture_org/prometheus/api/v1/query_range":
							assert.Equal(t, http.MethodGet, r.Method)
							fixtureQueryAuth(t, r, metricsUser)
							if tc.redirect {
								http.Redirect(w, r, "/redirect-target", http.StatusTemporaryRedirect)
								return
							}
							params := r.URL.Query()
							assert.Contains(t, params.Get("query"), `process_memory_usage{service_name="superagent-core"`)
							assert.Equal(t, "15", params.Get("step"))
							start, err := strconv.ParseInt(params.Get("start"), 10, 64)
							assert.NoError(t, err)
							fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"service_name":"superagent-core","service_instance_id":"fixture"},"values":[[%d,"4200"]]}]}}`, start)
						case "/trace-prefix/api/fixture_org/_search":
							assert.Equal(t, http.MethodPost, r.Method)
							assert.Equal(t, "type=traces", r.URL.RawQuery)
							fixtureQueryAuth(t, r, traceUser)
							if tc.redirect {
								http.Redirect(w, r, "/redirect-target", http.StatusTemporaryRedirect)
								return
							}
							var search struct{ Query struct{ SQL string } }
							assert.NoError(t, json.NewDecoder(r.Body).Decode(&search))
							stream := "custom_traces"
							if tc.shared {
								stream = "default"
							}
							assert.Contains(t, search.Query.SQL, `FROM "`+stream+`" WHERE trace_id = '`+fixtureTraceID+`'`)
							fmt.Fprintf(w, `{"hits":[{"trace_id":%q,"span_id":"0000000000000001","operation_name":"fixture-span","start_time":%d,"duration":1000}]}`, fixtureTraceID, time.Now().Add(-time.Second).UnixNano())
						case "/redirect-target":
							redirects.Add(1)
							w.WriteHeader(http.StatusOK)
						default:
							t.Error("unexpected upstream query path:", r.URL.Path)
							w.WriteHeader(http.StatusNotFound)
						}
					}))
					t.Cleanup(upstream.Close)

					var queries strings.Builder
					if tc.metrics {
						fmt.Fprintf(&queries, "metricsQuery:\n  endpoint: %s/metrics-prefix/api/fixture_org/prometheus/api/v1/query_range\n  credentialFile: ./%s\n", upstream.URL, metricsFile)
					}
					if tc.trace {
						fmt.Fprintf(&queries, "traceQuery:\n  backend: openobserve\n  endpoint: %s/trace-prefix/api/fixture_org/\n  credentialFile: ./%s\n", upstream.URL, traceFile)
						if !tc.shared {
							queries.WriteString("  stream: custom_traces\n")
						}
					}
					process := startSuperagentProcess(t, binary, mode, dir, telemetryProcessConfig(mode, queries.String()), "PATH="+dir)
					endpoint := process.startup(t).Endpoint

					status, body := queryCore(t, endpoint+"/apis/core/v1/telemetry/performance?window=15m&metric=rss&service=superagent-core")
					switch {
					case !tc.metrics:
						require.Equal(t, http.StatusConflict, status)
						require.Contains(t, body, "Performance query source is not configured")
					case tc.redirect:
						require.Equal(t, http.StatusOK, status, body)
						require.Contains(t, body, `"unavailable":true`)
					default:
						require.Equal(t, http.StatusOK, status, body)
						require.Contains(t, body, `"instance":"fixture"`)
						require.Contains(t, body, ",4200]")
					}
					status, body = queryCore(t, endpoint+"/apis/core/v1/telemetry/traces/"+fixtureTraceID)
					switch {
					case !tc.trace:
						require.Equal(t, http.StatusConflict, status)
						require.Contains(t, body, "Trace query source is not configured")
					case tc.redirect:
						require.Equal(t, http.StatusServiceUnavailable, status)
						require.Contains(t, body, "Trace query source rejected the search")
					default:
						require.Equal(t, http.StatusOK, status, body)
						require.Contains(t, body, `"name":"fixture-span"`)
					}
					require.Zero(t, redirects.Load())
					require.NoError(t, process.cmd.Process.Signal(syscall.SIGTERM))
					require.NoError(t, process.wait(t), readComposeFile(t, process.logs))
					require.NotContains(t, readComposeFile(t, process.logs), "query-fixture")
				})
			}
		})
	}
}

func TestTelemetryQueryConfigurationRejectedBeforeStartup(t *testing.T) {
	binary := composeCoreExecutable(t)
	for _, mode := range []string{"serve", "compose"} {
		t.Run(mode, func(t *testing.T) {
			for _, tc := range []struct {
				name, config, errorField string
			}{
				{"legacy mapping", "openobserve: {endpoint: http://127.0.0.1:1}", "openobserve was replaced by metricsQuery and traceQuery"},
				{"legacy null", "openobserve:", "openobserve was replaced by metricsQuery and traceQuery"},
				{"legacy with new keys", "openobserve: {}\nmetricsQuery: {endpoint: http://127.0.0.1:1/api/v1/query_range}\ntraceQuery: {backend: openobserve, endpoint: http://127.0.0.1:1/api/default}", "openobserve was replaced by metricsQuery and traceQuery"},
				{"empty section", "metricsQuery: {}", "metricsQuery"},
				{"null section", "traceQuery:", "traceQuery"},
				{"wrong type", "metricsQuery: {endpoint: 1}", "metricsQuery.endpoint"},
				{"invalid address", "metricsQuery: {endpoint: ftp://127.0.0.1:1}", "metricsQuery.endpoint"},
				{"Prometheus base URL", "metricsQuery: {endpoint: http://127.0.0.1:1}", "metricsQuery.endpoint must be the full range query URL ending in /api/v1/query_range"},
				{"OpenObserve base URL", "metricsQuery: {endpoint: http://127.0.0.1:1/metrics-prefix/api/fixture_org/prometheus}", "metricsQuery.endpoint must be the full range query URL ending in /api/v1/query_range"},
				{"unknown backend", "traceQuery: {backend: other, endpoint: http://127.0.0.1:1}", "traceQuery.backend"},
				{"missing backend", "traceQuery: {endpoint: http://127.0.0.1:1/api/default}", "traceQuery.backend"},
				{"missing organization path", "traceQuery: {backend: openobserve, endpoint: http://127.0.0.1:1/proxy}", "traceQuery.endpoint"},
				{"legacy organization field", "traceQuery: {backend: openobserve, endpoint: http://127.0.0.1:1/api/default, organization: default}", "traceQuery.organization"},
				{"invalid stream", "traceQuery: {backend: openobserve, endpoint: http://127.0.0.1:1/api/default, stream: invalid-name}", "traceQuery.stream"},
				{"Tempo stream", "traceQuery: {backend: tempo, endpoint: http://127.0.0.1:1, stream: traces}", "traceQuery.stream"},
				{"Tempo empty stream", "traceQuery: {backend: tempo, endpoint: http://127.0.0.1:1, stream: ''}", "traceQuery.stream"},
				{"Tempo organization", "traceQuery: {backend: tempo, endpoint: http://127.0.0.1:1, organization: default}", "traceQuery.organization"},
				{"missing credentials", "metricsQuery: {endpoint: http://127.0.0.1:1/api/v1/query_range, credentialFile: ./missing.txt}", "metricsQuery.credentialFile"},
				{"non-private credentials", "traceQuery: {backend: openobserve, endpoint: http://127.0.0.1:1/api/default, credentialFile: ./public.txt}", "traceQuery.credentialFile"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					dir := t.TempDir()
					public := filepath.Join(dir, "public.txt")
					require.NoError(t, os.WriteFile(public, []byte("user\nfixture\n"), 0o600))
					require.NoError(t, os.Chmod(public, 0o644))
					process := startSuperagentProcess(t, binary, mode, dir, telemetryProcessConfig(mode, tc.config), "PATH="+dir)
					require.Error(t, process.wait(t))
					logs := readComposeFile(t, process.logs)
					require.Contains(t, logs, tc.errorField)
					if strings.HasPrefix(tc.name, "legacy ") && tc.name != "legacy organization field" {
						require.Contains(t, logs, "superagent/telemetry/README.md#migrate-openobserve-query-configuration")
					}
					require.Empty(t, readComposeFile(t, process.stdout))
					require.NoDirExists(t, filepath.Join(dir, "core-state"))
				})
			}
		})
	}
}

func fixtureQueryAuth(t *testing.T, r *http.Request, wantUser string) {
	t.Helper()
	user, pass, ok := r.BasicAuth()
	assert.True(t, ok)
	assert.Equal(t, wantUser, user)
	assert.Equal(t, "query-fixture", pass)
}

func telemetryProcessConfig(mode, queries string) string {
	config := composeFixtureConfig("127.0.0.1:0", false, false)
	var indented strings.Builder
	for line := range strings.SplitSeq(strings.TrimSuffix(queries, "\n"), "\n") {
		indented.WriteString("  " + line + "\n")
	}
	config += indented.String()
	if mode == "serve" {
		return strings.ReplaceAll(strings.TrimPrefix(config, "core:\n  "), "\n  ", "\n")
	}
	return config
}

func queryCore(t *testing.T, endpoint string) (int, string) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, endpoint, http.NoBody)
	require.NoError(t, err)
	response, err := (&http.Client{Timeout: 3 * time.Second}).Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response.StatusCode, string(body)
}
