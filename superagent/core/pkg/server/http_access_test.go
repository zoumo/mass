package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAccessLogHTTPRecordsImplicitStatusAndBytes(t *testing.T) {
	logs, serve := accessLogTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte("ok"))
	})
	serve(httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/resource?secret=query", http.NoBody))

	finished := requireAccessLogPhase(t, logs(), "finished")
	require.Equal(t, http.StatusCreated, int(accessLogNumber(finished, "status")))
	require.Equal(t, 2, int(accessLogNumber(finished, "responseBytes")))
	require.Equal(t, "/resource", accessLogString(finished, "path"))
	require.Equal(t, "completed", accessLogString(finished, "outcome"))

	logs, serve = accessLogTestServer(t, func(http.ResponseWriter, *http.Request) {})
	serve(httptest.NewRequestWithContext(t.Context(), http.MethodHead, "/empty", http.NoBody))
	finished = requireAccessLogPhase(t, logs(), "finished")
	require.Equal(t, http.StatusOK, int(accessLogNumber(finished, "status")))
	require.Equal(t, 0, int(accessLogNumber(finished, "responseBytes")))
}

func TestAccessLogHTTPRecordsWriteError(t *testing.T) {
	logs, serve := accessLogTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("discarded"))
		w.(*accessResponseWriter).ResponseWriter = writeErrorResponseWriter{}
		_, _ = w.Write([]byte("failed"))
	})
	serve(httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/write-error", http.NoBody))

	finished := requireAccessLogPhase(t, logs(), "finished")
	require.Equal(t, "write_error", accessLogString(finished, "outcome"))
	require.Equal(t, "synthetic write failure", accessLogString(finished, "writeError"))
}

func TestAccessLogHTTPRecordsPanic(t *testing.T) {
	logs, serve := accessLogTestServer(t, func(http.ResponseWriter, *http.Request) {
		panic("synthetic panic")
	})
	require.Panics(t, func() {
		serve(httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/panic", http.NoBody))
	})

	finished := requireAccessLogPhase(t, logs(), "finished")
	require.Equal(t, http.StatusInternalServerError, int(accessLogNumber(finished, "status")))
	require.Equal(t, "panic", accessLogString(finished, "outcome"))
}

func accessLogTestServer(t *testing.T, handler http.HandlerFunc) (func() []map[string]any, func(*http.Request)) {
	t.Helper()
	var output bytes.Buffer
	server := &Server{httpLogger: slog.New(slog.NewJSONHandler(&output, nil))}
	access := server.accessLogHTTP(handler)
	return func() []map[string]any {
			var logs []map[string]any
			for line := range strings.SplitSeq(output.String(), "\n") {
				if len(line) == 0 {
					continue
				}
				var entry map[string]any
				require.NoError(t, json.Unmarshal([]byte(line), &entry))
				logs = append(logs, entry)
			}
			return logs
		}, func(request *http.Request) {
			access.ServeHTTP(httptest.NewRecorder(), request)
		}
}

func requireAccessLogPhase(t *testing.T, logs []map[string]any, phase string) map[string]any {
	t.Helper()
	for _, entry := range logs {
		if entry["msg"] == "Core HTTP request" && entry["phase"] == phase {
			return entry
		}
	}
	require.FailNow(t, "missing HTTP access log phase", phase)
	return nil
}

func accessLogString(entry map[string]any, key string) string {
	value, _ := entry[key].(string)
	return value
}

func accessLogNumber(entry map[string]any, key string) float64 {
	value, _ := entry[key].(float64)
	return value
}

type writeErrorResponseWriter struct{}

func (writeErrorResponseWriter) Header() http.Header { return http.Header{} }
func (writeErrorResponseWriter) WriteHeader(int)     {}
func (writeErrorResponseWriter) Write([]byte) (int, error) {
	return 0, errors.New("synthetic write failure")
}
