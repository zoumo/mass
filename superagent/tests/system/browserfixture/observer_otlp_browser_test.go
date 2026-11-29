package browserfixture

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	metricexport "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	traceexport "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const browserOTLPHeader = "web-collector-fixture"

type browserOTLP struct {
	metricURL string
	traceURL  string
}

func (o browserOTLP) env(traces, metrics bool) []string {
	traceExporter, metricExporter := "none", "none"
	if traces {
		traceExporter = "otlp"
	}
	if metrics {
		metricExporter = "otlp"
	}
	return []string{
		"OTEL_TRACES_EXPORTER=" + traceExporter, "OTEL_METRICS_EXPORTER=" + metricExporter,
		"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL=grpc", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=" + o.traceURL,
		"OTEL_EXPORTER_OTLP_METRICS_PROTOCOL=http/protobuf", "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT=" + o.metricURL,
		"OTEL_EXPORTER_OTLP_HEADERS=x-tenant=" + browserOTLPHeader,
	}
}

func (a *observerBrowserAudit) startWebOTLPReceivers(t *testing.T) browserOTLP {
	t.Helper()
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/metrics" || r.Header.Get("X-Tenant") != browserOTLPHeader {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		var request metricexport.ExportMetricsServiceRequest
		if err != nil || proto.Unmarshal(data, &request) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for _, resource := range request.GetResourceMetrics() {
			if fromBrowser(resource.GetResource().GetAttributes()) {
				a.liveActive.Store(activeConnections(resource))
				a.webMetrics.Add(1)
				break
			}
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(receiver.Close)

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer()
	traceexport.RegisterTraceServiceServer(server, &browserTraceReceiver{audit: a})
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		require.NoError(t, <-done)
	})
	return browserOTLP{metricURL: receiver.URL + "/v1/metrics", traceURL: "http://" + listener.Addr().String()}
}

func activeConnections(resource *metricspb.ResourceMetrics) *float64 {
	for _, scope := range resource.GetScopeMetrics() {
		for _, metric := range scope.GetMetrics() {
			if metric.GetName() == "superagent.observer.live.active" {
				for _, point := range metric.GetSum().GetDataPoints() {
					active := float64(point.GetAsInt()) + point.GetAsDouble()
					return &active
				}
			}
		}
	}
	return nil
}

type browserTraceReceiver struct {
	traceexport.UnimplementedTraceServiceServer
	audit *observerBrowserAudit
}

func (r *browserTraceReceiver) Export(ctx context.Context, input *traceexport.ExportTraceServiceRequest) (*traceexport.ExportTraceServiceResponse, error) {
	tenant := metadata.ValueFromIncomingContext(ctx, "x-tenant")
	if len(tenant) != 1 || tenant[0] != browserOTLPHeader {
		return nil, status.Error(codes.PermissionDenied, "expected fixture tenant")
	}
	for _, resource := range input.GetResourceSpans() {
		if fromBrowser(resource.GetResource().GetAttributes()) {
			r.audit.webTraces.Add(1)
			break
		}
	}
	return &traceexport.ExportTraceServiceResponse{}, nil
}

func fromBrowser(attributes []*commonpb.KeyValue) bool {
	for _, attribute := range attributes {
		if attribute.GetKey() == "service.name" && attribute.GetValue().GetStringValue() == "superagent-web" {
			return true
		}
	}
	return false
}
