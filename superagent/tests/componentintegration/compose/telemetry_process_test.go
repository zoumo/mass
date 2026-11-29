package compose_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	tracespb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/resource"
)

type traceReceiver struct {
	tracespb.UnimplementedTraceServiceServer
	packets chan receivedTraces
}

type receivedTraces struct {
	request *tracespb.ExportTraceServiceRequest
	tenant  []string
}

func (r *traceReceiver) Export(ctx context.Context, request *tracespb.ExportTraceServiceRequest) (*tracespb.ExportTraceServiceResponse, error) {
	r.packets <- receivedTraces{request: request, tenant: metadata.ValueFromIncomingContext(ctx, "x-tenant")}
	return &tracespb.ExportTraceServiceResponse{}, nil
}

func TestCoreEntrypointsExportOTLP(t *testing.T) {
	binary := composeCoreExecutable(t)
	for _, mode := range []string{"compose", "serve"} {
		for _, tc := range []struct {
			name, traces, metrics string
		}{
			{"off", "none", ""},
			{"traces", "otlp", "none"},
			{"metrics", "", "otlp"},
			{"traces and metrics", "otlp", "otlp"},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				testCoreEntrypointOTLP(t, binary, mode, tc.traces, tc.metrics)
			})
		}
	}
}

func testCoreEntrypointOTLP(t *testing.T, binary, mode, traces, metrics string) {
	t.Helper()
	grpcReceiver := &traceReceiver{packets: make(chan receivedTraces, 16)}
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	grpcServer := grpc.NewServer()
	tracespb.RegisterTraceServiceServer(grpcServer, grpcReceiver)
	done := make(chan error, 1)
	go func() { done <- grpcServer.Serve(listener) }()
	t.Cleanup(func() {
		grpcServer.Stop()
		require.NoError(t, <-done)
	})

	httpPackets := make(chan *metricspb.ExportMetricsServiceRequest, 16)
	httpReceiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/otlp/v1/metrics" || req.Header.Get("Content-Type") != "application/x-protobuf" ||
			req.Header.Get("X-Tenant") != "metrics" {
			http.Error(w, "unexpected OTLP request", http.StatusBadRequest)
			return
		}
		var batch metricspb.ExportMetricsServiceRequest
		data, err := io.ReadAll(http.MaxBytesReader(w, req.Body, 1<<20))
		if err != nil || proto.Unmarshal(data, &batch) != nil {
			http.Error(w, "invalid OTLP request", http.StatusBadRequest)
			return
		}
		httpPackets <- &batch
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	t.Cleanup(httpReceiver.Close)

	dir := t.TempDir()
	yaml := composeFixtureConfig("127.0.0.1:0", false, false)
	if mode == "serve" {
		yaml = strings.ReplaceAll(strings.TrimPrefix(yaml, "core:\n"), "\n  ", "\n")
		yaml = strings.TrimPrefix(yaml, "  ")
	}
	p := startSuperagentProcess(t, binary, mode, dir, yaml,
		"OTEL_TRACES_EXPORTER="+traces,
		"OTEL_METRICS_EXPORTER="+metrics,
		"OTEL_EXPORTER_OTLP_ENDPOINT="+httpReceiver.URL+"/otlp/",
		"OTEL_EXPORTER_OTLP_PROTOCOL=",
		"OTEL_EXPORTER_OTLP_HEADERS=x-tenant=metrics",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=http://"+listener.Addr().String(),
		"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL=grpc",
		"OTEL_EXPORTER_OTLP_TRACES_HEADERS=x-tenant=traces",
		"OTEL_EXPORTER_OTLP_TRACES_COMPRESSION=none",
		"OTEL_EXPORTER_OTLP_TRACES_TIMEOUT=1000",
		"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT=",
		"OTEL_EXPORTER_OTLP_METRICS_PROTOCOL=",
		"OTEL_EXPORTER_OTLP_METRICS_HEADERS=",
		"OTEL_EXPORTER_OTLP_METRICS_COMPRESSION=none",
		"OTEL_EXPORTER_OTLP_METRICS_TIMEOUT=1000",
		"OTEL_TRACES_SAMPLER=always_on",
		"OTEL_METRIC_EXPORT_INTERVAL=60000",
	)
	startup := p.startup(t)
	composeHTTPBody(t, startup.Endpoint+"/apis/core/v1/topics")
	token := strings.TrimSpace(readComposeFile(t, composeTokenPath(dir, "admin.token")))
	c, err := client.New(startup.MassdEndpoint, token, client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: 8})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close()) })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var codex resource.Runtime
	require.NoError(t, c.GetRuntime(ctx, "codex", &codex))
	require.Equal(t, "codex", codex.Metadata.Name)
	require.NoError(t, c.Close())
	require.NoError(t, p.cmd.Process.Signal(syscall.SIGTERM))
	require.NoError(t, p.wait(t), readComposeFile(t, p.logs))
	assertCoreOTLPTraces(t, traces == "otlp", grpcReceiver.packets)
	assertCoreOTLPMetrics(t, metrics == "otlp", httpPackets)
}

func assertCoreOTLPTraces(t *testing.T, enabled bool, packets <-chan receivedTraces) {
	t.Helper()
	if !enabled {
		require.Empty(t, packets)
		return
	}
	var names []string
	for len(packets) > 0 {
		packet := <-packets
		require.Equal(t, []string{"traces"}, packet.tenant)
		for _, rs := range packet.request.GetResourceSpans() {
			requireCoreOTLPService(t, rs.GetResource().GetAttributes())
			for _, scope := range rs.GetScopeSpans() {
				for _, span := range scope.GetSpans() {
					names = append(names, span.GetName())
				}
			}
		}
	}
	require.Subset(t, names, []string{"GET /apis/core/v1/topics", "runtime.get"})
}

func assertCoreOTLPMetrics(t *testing.T, enabled bool, packets <-chan *metricspb.ExportMetricsServiceRequest) {
	t.Helper()
	if !enabled {
		require.Empty(t, packets)
		return
	}
	var names []string
	for len(packets) > 0 {
		packet := <-packets
		for _, rm := range packet.GetResourceMetrics() {
			requireCoreOTLPService(t, rm.GetResource().GetAttributes())
			for _, scope := range rm.GetScopeMetrics() {
				for _, metric := range scope.GetMetrics() {
					names = append(names, metric.GetName())
				}
			}
		}
	}
	require.Subset(t, names, []string{"http.server.request.duration", "mass.rpc.inflight"})
}

func requireCoreOTLPService(t *testing.T, attrs []*commonpb.KeyValue) {
	t.Helper()
	for _, kv := range attrs {
		if kv.GetKey() == "service.name" {
			require.Equal(t, "superagent-core", kv.GetValue().GetStringValue())
			return
		}
	}
	t.Fatal("OTLP resource is missing service.name")
}
