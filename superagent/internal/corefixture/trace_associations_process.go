package corefixture

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	traceexport "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

func TraceTestEnv(endpoint string) []string {
	return []string{"OTEL_TRACES_EXPORTER=otlp", "OTEL_EXPORTER_OTLP_ENDPOINT=" + endpoint, "OTEL_BSP_SCHEDULE_DELAY=50"}
}

func OTLPReceiver(t *testing.T, endpoint string) (*httptest.Server, func() []*tracepb.Span) {
	t.Helper()
	mirror := strings.TrimRight(endpoint, "/")
	client := &http.Client{Timeout: 3 * time.Second}
	var mu sync.Mutex
	var seen []*tracepb.Span
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
		if err != nil {
			t.Errorf("read local OTLP payload: %v", err)
			http.Error(w, "invalid payload", http.StatusBadRequest)
			return
		}
		if r.URL.Path == "/v1/traces" {
			var data traceexport.ExportTraceServiceRequest
			if err := proto.Unmarshal(payload, &data); err != nil {
				t.Errorf("decode local span payload: %v", err)
				http.Error(w, "invalid spans", http.StatusBadRequest)
				return
			}
			mu.Lock()
			for _, resource := range data.GetResourceSpans() {
				for _, instrumentation := range resource.GetScopeSpans() {
					seen = append(seen, instrumentation.GetSpans()...)
				}
			}
			mu.Unlock()
		}
		if mirror != "" {
			req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, mirror+r.URL.Path, bytes.NewReader(payload))
			if err != nil {
				t.Errorf("build mirrored OTLP request: %v", err)
				http.Error(w, "mirror unavailable", http.StatusBadGateway)
				return
			}
			req.Header.Set("Content-Type", r.Header.Get("Content-Type"))
			resp, err := client.Do(req)
			if err != nil {
				t.Errorf("export mirrored OTLP payload: %v", err)
				http.Error(w, "mirror unavailable", http.StatusBadGateway)
				return
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode/100 != 2 {
				t.Errorf("mirrored OTLP %s: %d", r.URL.Path, resp.StatusCode)
			}
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(receiver.Close)
	return receiver, func() []*tracepb.Span {
		mu.Lock()
		defer mu.Unlock()
		return append([]*tracepb.Span(nil), seen...)
	}
}
