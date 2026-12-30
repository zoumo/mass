package entrypoints_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	metricsvc "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	tracesvc "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricpb "go.opentelemetry.io/proto/otlp/metrics/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"

	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer/replay"
)

func withPromptTraceScenario(t *testing.T, path, provider string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	var scenario map[string]any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	require.NoError(t, dec.Decode(&scenario))
	if provider == "claude" {
		scenario["expectPromptTrace"] = true
	} else {
		for _, raw := range scenario["frames"].([]any) {
			frame := raw.(map[string]any)
			data, _ := frame["wire"].(map[string]any)
			if frame["direction"] == "c2s" && (data["method"] == "turn/start" || data["method"] == "turn/steer") {
				data["trace"] = map[string]any{"traceparent": replay.GeneratedTraceparent}
			}
		}
	}
	body, err = json.Marshal(scenario)
	require.NoError(t, err)
	result := filepath.Join(t.TempDir(), provider+"-trace.json")
	require.NoError(t, os.WriteFile(result, body, 0o600))
	return result
}

type telemetryReceiver struct {
	mu            sync.Mutex
	traces        []*tracesvc.ExportTraceServiceRequest
	metrics       []*metricsvc.ExportMetricsServiceRequest
	traceTenants  []string
	metricTenants []string
}

func (r *telemetryReceiver) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	body, err := io.ReadAll(req.Body)
	if err != nil || req.Header.Get("Content-Type") != "application/x-protobuf" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	switch req.URL.Path {
	case "/ingest/v1/traces":
		data := new(tracesvc.ExportTraceServiceRequest)
		if err := proto.Unmarshal(body, data); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		r.traces = append(r.traces, data)
		r.traceTenants = append(r.traceTenants, req.Header.Get("X-Test-Tenant"))
	case "/ingest/v1/metrics":
		data := new(metricsvc.ExportMetricsServiceRequest)
		if err := proto.Unmarshal(body, data); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		r.metrics = append(r.metrics, data)
		r.metricTenants = append(r.metricTenants, req.Header.Get("X-Test-Tenant"))
	default:
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/x-protobuf")
}

type grpcTraceReceiver struct {
	tracesvc.UnimplementedTraceServiceServer
	receiver *telemetryReceiver
}

func (r grpcTraceReceiver) Export(ctx context.Context, req *tracesvc.ExportTraceServiceRequest) (*tracesvc.ExportTraceServiceResponse, error) {
	r.receiver.mu.Lock()
	defer r.receiver.mu.Unlock()
	r.receiver.traces = append(r.receiver.traces, req)
	r.receiver.traceTenants = append(r.receiver.traceTenants, metadata.ValueFromIncomingContext(ctx, "x-test-tenant")...)
	return &tracesvc.ExportTraceServiceResponse{}, nil
}

type grpcMetricReceiver struct {
	metricsvc.UnimplementedMetricsServiceServer
	receiver *telemetryReceiver
}

func (r grpcMetricReceiver) Export(ctx context.Context, req *metricsvc.ExportMetricsServiceRequest) (*metricsvc.ExportMetricsServiceResponse, error) {
	r.receiver.mu.Lock()
	defer r.receiver.mu.Unlock()
	r.receiver.metrics = append(r.receiver.metrics, req)
	r.receiver.metricTenants = append(r.receiver.metricTenants, metadata.ValueFromIncomingContext(ctx, "x-test-tenant")...)
	return &metricsvc.ExportMetricsServiceResponse{}, nil
}

func startGRPCReceiver(t *testing.T, data *telemetryReceiver, certificate tls.Certificate) string {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{
		MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{certificate},
	})))
	tracesvc.RegisterTraceServiceServer(server, grpcTraceReceiver{receiver: data})
	metricsvc.RegisterMetricsServiceServer(server, grpcMetricReceiver{receiver: data})
	done := make(chan error, 1)
	go func() {
		done <- server.Serve(listener)
	}()
	t.Cleanup(func() {
		server.Stop()
		require.NoError(t, <-done)
	})
	return "https://" + listener.Addr().String() + "/"
}

func otlpAttribute(attrs []*commonpb.KeyValue, key string) string {
	for _, attr := range attrs {
		if attr.GetKey() == key {
			return attr.GetValue().GetStringValue()
		}
	}
	return ""
}

func TestMassdOpenTelemetry(t *testing.T) {
	for _, tc := range []struct{ provider, grpcSignal string }{
		{provider: "codex", grpcSignal: "TRACES"},
		{provider: "claude", grpcSignal: "METRICS"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			data := &telemetryReceiver{}
			collector := httptest.NewTLSServer(data)
			t.Cleanup(collector.Close)
			grpcEndpoint := startGRPCReceiver(t, data, collector.TLS.Certificates[0])
			caFile := filepath.Join(t.TempDir(), "collector.pem")
			caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: collector.Certificate().Raw})
			require.NoError(t, os.WriteFile(caFile, caPEM, 0o600))

			t.Setenv("OTEL_TRACES_EXPORTER", "otlp")
			t.Setenv("OTEL_METRICS_EXPORTER", "otlp")
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", collector.URL+"/ingest")
			t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")
			t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "X-Test-Tenant=global%20tenant")
			t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", caFile)
			t.Setenv("OTEL_EXPORTER_OTLP_INSECURE", "true")
			for _, signal := range []string{"TRACES", "METRICS"} {
				for _, setting := range []string{"ENDPOINT", "PROTOCOL", "HEADERS", "CERTIFICATE", "INSECURE"} {
					t.Setenv("OTEL_EXPORTER_OTLP_"+signal+"_"+setting, "")
				}
			}
			override := "OTEL_EXPORTER_OTLP_" + tc.grpcSignal + "_"
			t.Setenv(override+"PROTOCOL", "grpc")
			t.Setenv(override+"ENDPOINT", grpcEndpoint)
			t.Setenv(override+"HEADERS", "X-Test-Tenant=signal%20tenant")
			t.Setenv("OTEL_TRACES_SAMPLER", "always_on")
			t.Setenv("OTEL_METRIC_EXPORT_INTERVAL", "100")
			t.Cleanup(func() {
				if !t.Failed() {
					data.checkLifecycle(t, tc.provider, tc.grpcSignal)
				}
			})
			s := &entrypointSuite{coldRuntime: true}
			s.SetT(t)
			s.SetupTest()
			s.basic(tc.provider, fixture.CodexFullCatchUp, nil)
		})
	}
}

func (r *telemetryReceiver) checkLifecycle(t *testing.T, provider, grpcSignal string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for signal, tenants := range map[string][]string{"traces": r.traceTenants, "metrics": r.metricTenants} {
		want := "global tenant"
		if strings.EqualFold(signal, grpcSignal) {
			want = "signal tenant"
		}
		require.NotEmpty(t, tenants, signal)
		for _, tenant := range tenants {
			require.Equal(t, want, tenant, signal)
		}
	}

	var spans []*tracepb.Span
	for _, batch := range r.traces {
		for _, resource := range batch.GetResourceSpans() {
			require.Equal(t, "massd", otlpAttribute(resource.GetResource().GetAttributes(), "service.name"))
			for _, scope := range resource.GetScopeSpans() {
				spans = append(spans, scope.GetSpans()...)
			}
		}
		require.NotContains(t, batch.String(), `"hello"`, "prompt text must stay out of trace payloads")
	}
	parent := func(child *tracepb.Span, name string) *tracepb.Span {
		for _, span := range spans {
			if span.GetName() == name && bytes.Equal(span.GetTraceId(), child.GetTraceId()) &&
				bytes.Equal(span.GetSpanId(), child.GetParentSpanId()) {
				return span
			}
		}
		t.Fatalf("%s is missing parent %s", child.GetName(), name)
		return nil
	}
	serviceName := func(rpc string) string {
		return "mass." + strings.ReplaceAll(rpc, "/", ".")
	}
	coverage := map[string]string{
		"agent.core.open":      "session/create",
		"agent.core.resume":    "session/resume",
		"agent.session.close":  "session/close",
		"agent.start_or_steer": "session/prompt",
		"agent.core.stop":      "runtime/stop",
	}
	counts := map[string]int{}
	for _, span := range spans {
		rpc := coverage[span.GetName()]
		if rpc == "" {
			continue
		}
		counts[span.GetName()]++
		require.Equal(t, provider, otlpAttribute(span.GetAttributes(), "provider"))
		require.GreaterOrEqual(t, span.GetEndTimeUnixNano(), span.GetStartTimeUnixNano())
		root := parent(parent(span, serviceName(rpc)), rpc)
		require.Empty(t, root.GetParentSpanId())
	}
	for name := range coverage {
		require.Positive(t, counts[name], name)
	}
	require.GreaterOrEqual(t, counts["agent.start_or_steer"], 2)
	for _, rpc := range []string{"session/create", "session/resume"} {
		require.Condition(t, func() bool {
			for _, span := range spans {
				if span.GetName() != "agent.core.start" {
					continue
				}
				for _, serviceSpan := range spans {
					if serviceSpan.GetName() == serviceName(rpc) && bytes.Equal(span.GetTraceId(), serviceSpan.GetTraceId()) {
						start := parent(span, "mass.runtime.start")
						require.Equal(t, serviceSpan.GetSpanId(), start.GetParentSpanId())
						parent(serviceSpan, rpc)
						return true
					}
				}
			}
			return false
		}, "cold path for %s", rpc)
	}

	latest := map[string]*metricpb.Metric{}
	seen := map[string]bool{}
	for _, batch := range r.metrics {
		for _, resource := range batch.GetResourceMetrics() {
			require.Equal(t, "massd", otlpAttribute(resource.GetResource().GetAttributes(), "service.name"))
			for _, scope := range resource.GetScopeMetrics() {
				for _, metric := range scope.GetMetrics() {
					latest[metric.GetName()] = metric
					seen[metric.GetName()] = true
				}
			}
		}
	}
	require.Contains(t, seen, "mass.session.count")
	for _, name := range []string{"mass.rpc.inflight", "mass.session.subscription.active"} {
		points := latest[name].GetSum().GetDataPoints()
		require.NotEmpty(t, points, name)
		for _, point := range points {
			require.Zero(t, point.GetAsInt(), name)
		}
	}
	for _, name := range []string{"rpc.server.call.duration", "agent.sdk.operation.duration"} {
		points := latest[name].GetHistogram().GetDataPoints()
		require.NotEmpty(t, points, name)
		for _, point := range points {
			require.Positive(t, point.GetCount(), name)
		}
	}
}
