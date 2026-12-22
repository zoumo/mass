package core_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	metricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	tracespb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricdata "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracedata "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/zoumo/mass/internal/otlpexport"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

const (
	observerContentType = "application/x-protobuf"
	observerAPI         = "/apis/core/v1/telemetry/"
)

func startObserverTelemetryCore(t *testing.T, options coreserver.TelemetryOptions) string {
	t.Helper()
	f := corefixture.New(t)
	f.ExecutionWithUnavailableMassd()
	cfg, err := coreserver.LoadConfig(f.Config)
	require.NoError(t, err)
	server, err := coreserver.StartWithContext(t.Context(), cfg, options)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- server.Serve() }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, server.Shutdown(ctx))
		require.NoError(t, <-done)
	})
	return server.Endpoint()
}

func observerSignal(t *testing.T, endpoint, protocol string, timeout time.Duration) *otlpexport.SignalConfig {
	t.Helper()
	parsed, err := url.Parse(endpoint)
	require.NoError(t, err)
	return &otlpexport.SignalConfig{
		Endpoint: parsed, Protocol: protocol, Timeout: timeout,
		Headers: map[string]string{"authorization": "Bearer fixture"},
	}
}

func observerString(key, value string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: key, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: value}}}
}

type observerReply struct {
	status int
	header http.Header
	body   []byte
}

func observerRequest(t *testing.T, endpoint, method, path, mediaType string, body io.Reader, headers ...[2]string) observerReply {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, endpoint+path, body)
	require.NoError(t, err)
	req.Header.Set("Content-Type", mediaType)
	for _, header := range headers {
		req.Header.Set(header[0], header[1])
		if header[0] == "Host" {
			req.Host = header[1]
		}
	}
	client := &http.Client{Timeout: 4 * time.Second}
	res, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	data, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return observerReply{res.StatusCode, res.Header, data}
}

func requireObserverCapabilities(t *testing.T, endpoint string, traces, metrics bool) {
	t.Helper()
	res := observerRequest(t, endpoint, http.MethodGet, observerAPI+"capabilities", "", nil)
	require.Equal(t, http.StatusOK, res.status)
	require.Equal(t, "no-store", res.header.Get("Cache-Control"))
	var body map[string]bool
	require.NoError(t, json.Unmarshal(res.body, &body))
	require.Equal(t, map[string]bool{"traces": traces, "metrics": metrics}, body)
}

type observerTraceBatch struct {
	path          string
	protocolMajor int
	header        http.Header
	input         *tracespb.ExportTraceServiceRequest
}

func observerHTTPTraces(t *testing.T) (*httptest.Server, <-chan observerTraceBatch) {
	t.Helper()
	forwarded := make(chan observerTraceBatch, 8)
	receiver := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		input := new(tracespb.ExportTraceServiceRequest)
		if err != nil || proto.Unmarshal(body, input) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		forwarded <- observerTraceBatch{r.URL.Path, r.ProtoMajor, r.Header.Clone(), input}
		span := input.GetResourceSpans()[0].GetScopeSpans()[0].GetSpans()[0]
		switch span.GetStartTimeUnixNano() {
		case 2:
			http.Redirect(w, r, "/unexpected", http.StatusTemporaryRedirect)
			return
		case 3:
			_, _ = io.WriteString(w, strings.Repeat("a", 32769))
			return
		case 4:
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", observerContentType)
		w.Header().Set("Set-Cookie", "receiver=fixture")
		reply, _ := proto.Marshal(&tracespb.ExportTraceServiceResponse{
			PartialSuccess: &tracespb.ExportTracePartialSuccess{RejectedSpans: 1},
		})
		_, _ = w.Write(reply)
	}))
	receiver.EnableHTTP2 = true
	receiver.StartTLS()
	t.Cleanup(receiver.Close)
	return receiver, forwarded
}

func browserTracePayload(t *testing.T, timeStamp uint64) *bytes.Reader {
	t.Helper()
	input := &tracespb.ExportTraceServiceRequest{ResourceSpans: []*tracedata.ResourceSpans{{
		Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{
			observerString("service.name", "forged"), observerString("service.instance.id", "fixture-browser"), observerString("secret", "discard"),
		}},
		ScopeSpans: []*tracedata.ScopeSpans{{Spans: []*tracedata.Span{
			{
				Name: "observer.http", TraceId: bytes.Repeat([]byte{7}, 16), StartTimeUnixNano: timeStamp,
				Attributes: []*commonpb.KeyValue{observerString("http.request.method", "GET"), observerString("secret", "discard")},
				Events:     []*tracedata.Span_Event{{Name: "discard"}},
				Status:     &tracedata.Status{Code: tracedata.Status_STATUS_CODE_ERROR, Message: "discard"},
			},
			{Name: "forged"},
		}}},
	}}}
	data, err := proto.Marshal(input)
	require.NoError(t, err)
	return bytes.NewReader(data)
}

func TestObserverTelemetryGateway(t *testing.T) {
	upstream, forwarded := observerHTTPTraces(t)
	recorder := tracetest.NewSpanRecorder()
	traces := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() { require.NoError(t, traces.Shutdown(context.Background())) })
	signal := observerSignal(t, upstream.URL+"/collector/v1/traces", otlpexport.HTTPProtobuf, time.Second)
	signal.TLS = upstream.Client().Transport.(*http.Transport).TLSClientConfig
	endpoint := startObserverTelemetryCore(t, coreserver.TelemetryOptions{Traces: traces, OTLP: otlpexport.Config{Traces: signal}})
	disabled := startObserverTelemetryCore(t, coreserver.TelemetryOptions{})
	requireObserverCapabilities(t, disabled, false, false)
	requireObserverCapabilities(t, endpoint, true, false)
	path := observerAPI + "traces"
	require.Equal(t, http.StatusNotFound, observerRequest(t, disabled, http.MethodPost, path, observerContentType, nil).status)
	require.Equal(t, http.StatusNotFound, observerRequest(t, endpoint, http.MethodPost, observerAPI+"metrics", observerContentType, nil).status)
	require.Equal(t, http.StatusNotFound, observerRequest(t, endpoint, http.MethodPost, observerAPI+"logs", observerContentType, nil).status)
	require.Equal(t, http.StatusNotFound, observerRequest(t, endpoint, http.MethodPost, path+"?destination=override", observerContentType, nil).status)
	require.Equal(t, http.StatusMethodNotAllowed, observerRequest(t, endpoint, http.MethodGet, path, observerContentType, nil).status)
	require.Equal(t, http.StatusUnsupportedMediaType, observerRequest(t, endpoint, http.MethodPost, path, "application/json", nil).status)
	require.Equal(t, http.StatusUnsupportedMediaType, observerRequest(t, endpoint, http.MethodPost, path, observerContentType, nil, [2]string{"Content-Encoding", "gzip"}).status)
	for _, header := range [][2]string{{"Origin", "http://foreign.invalid"}, {"Sec-Fetch-Site", "cross-site"}, {"Host", "foreign.invalid"}} {
		require.Equal(t, http.StatusForbidden, observerRequest(t, endpoint, http.MethodPost, path, observerContentType, nil, header).status)
		require.Equal(t, http.StatusForbidden, observerRequest(t, endpoint, http.MethodGet, observerAPI+"capabilities", "", nil, header).status)
	}
	const limit = 32 << 20
	// Pad a valid export with an unknown field, discarded by the gateway.
	payload, err := io.ReadAll(browserTracePayload(t, 1))
	require.NoError(t, err)
	payload = protowire.AppendTag(payload, 100, protowire.BytesType)
	remaining := limit - len(payload)
	payload = protowire.AppendBytes(payload, make([]byte, remaining-protowire.SizeVarint(uint64(remaining))))
	require.Len(t, payload, limit)
	payload = append(payload, 0)
	require.Equal(t, http.StatusRequestEntityTooLarge,
		observerRequest(t, endpoint, http.MethodPost, path, observerContentType, bytes.NewReader(payload)).status)
	require.Equal(t, http.StatusRequestEntityTooLarge,
		observerRequest(t, endpoint, http.MethodPost, path, observerContentType, io.LimitReader(bytes.NewReader(payload), int64(len(payload)))).status)
	require.Equal(t, http.StatusBadRequest,
		observerRequest(t, endpoint, http.MethodPost, path, observerContentType, strings.NewReader("malformed")).status)
	require.Empty(t, forwarded)

	res := observerRequest(t, endpoint, http.MethodPost, path, observerContentType, bytes.NewReader(payload[:limit]),
		[2]string{"Authorization", "browser-auth"}, [2]string{"Cookie", "session=private"}, [2]string{"Origin", endpoint},
		[2]string{"Traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"}, [2]string{"X-Private", "discard"})
	require.Equal(t, http.StatusOK, res.status)
	require.Empty(t, res.header.Get("Set-Cookie"))
	var response tracespb.ExportTraceServiceResponse
	require.NoError(t, proto.Unmarshal(res.body, &response))
	require.EqualValues(t, 1, response.GetPartialSuccess().GetRejectedSpans())
	got := <-forwarded
	require.Equal(t, "/collector/v1/traces", got.path)
	require.Equal(t, 2, got.protocolMajor)
	require.Equal(t, observerContentType, got.header.Get("Content-Type"))
	require.Equal(t, "Bearer fixture", got.header.Get("Authorization"))
	for _, header := range []string{"Cookie", "Origin", "Traceparent", "X-Private"} {
		require.Empty(t, got.header.Get(header), header)
	}
	resource := got.input.GetResourceSpans()[0]
	attrs := resource.GetResource().GetAttributes()
	require.Len(t, attrs, 2)
	require.Equal(t, "superagent-web", attrs[0].GetValue().GetStringValue())
	require.Equal(t, "fixture-browser", attrs[1].GetValue().GetStringValue())
	spans := resource.GetScopeSpans()[0].GetSpans()
	require.Len(t, spans, 1)
	require.Equal(t, "observer.http", spans[0].GetName())
	require.Equal(t, bytes.Repeat([]byte{7}, 16), spans[0].GetTraceId())
	require.Len(t, spans[0].GetAttributes(), 1)
	require.Empty(t, spans[0].GetEvents())
	require.Empty(t, spans[0].GetStatus().GetMessage())
	for _, tc := range []struct {
		timeStamp uint64
		want      int
	}{{2, 502}, {3, 502}, {4, 503}} {
		failed := observerRequest(t, endpoint, http.MethodPost, path, observerContentType, browserTracePayload(t, tc.timeStamp))
		require.Equal(t, tc.want, failed.status)
		require.Empty(t, failed.header.Get("Location"))
		require.Empty(t, failed.body)
	}
	require.Len(t, forwarded, 3)
	for _, span := range recorder.Ended() {
		require.NotContains(t, span.Name(), "POST "+observerAPI, "the gateway bypasses ordinary Core telemetry")
	}
	require.Equal(t, http.StatusMethodNotAllowed, observerRequest(t, endpoint, http.MethodPost, "/status", observerContentType, nil).status)
}

type observerMetricBatch struct {
	metadata metadata.MD
	input    *metricspb.ExportMetricsServiceRequest
}

type observerMetricsReceiver struct {
	metricspb.UnimplementedMetricsServiceServer
	batches chan observerMetricBatch
}

func (s *observerMetricsReceiver) Export(ctx context.Context, input *metricspb.ExportMetricsServiceRequest) (*metricspb.ExportMetricsServiceResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	s.batches <- observerMetricBatch{md, input}
	return &metricspb.ExportMetricsServiceResponse{
		PartialSuccess: &metricspb.ExportMetricsPartialSuccess{RejectedDataPoints: 2},
	}, nil
}

func TestObserverMetricsThroughGRPC(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	receiver := &observerMetricsReceiver{batches: make(chan observerMetricBatch, 1)}
	server := grpc.NewServer()
	metricspb.RegisterMetricsServiceServer(server, receiver)
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		require.NoError(t, <-done)
	})
	endpoint := startObserverTelemetryCore(t, coreserver.TelemetryOptions{OTLP: otlpexport.Config{
		Metrics: observerSignal(t, "http://"+listener.Addr().String(), otlpexport.GRPC, time.Second),
	}})
	requireObserverCapabilities(t, endpoint, false, true)
	require.Equal(t, http.StatusNotFound,
		observerRequest(t, endpoint, http.MethodPost, observerAPI+"traces", observerContentType, nil).status)

	metrics := &metricspb.ExportMetricsServiceRequest{ResourceMetrics: []*metricdata.ResourceMetrics{{
		Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{observerString("service.name", "forged")}},
		ScopeMetrics: []*metricdata.ScopeMetrics{{Metrics: []*metricdata.Metric{
			{Name: "forged"},
			{
				Name: "superagent.observer.live.ended", Description: "discard",
				Data: &metricdata.Metric_Sum{Sum: &metricdata.Sum{DataPoints: []*metricdata.NumberDataPoint{{
					Attributes: []*commonpb.KeyValue{observerString("superagent.outcome", "ok"), observerString("secret", "discard")},
					Value:      &metricdata.NumberDataPoint_AsInt{AsInt: 1},
				}}}},
			},
		}}},
	}}}
	data, err := proto.Marshal(metrics)
	require.NoError(t, err)
	res := observerRequest(t, endpoint, http.MethodPost, observerAPI+"metrics", observerContentType, bytes.NewReader(data),
		[2]string{"Authorization", "browser-auth"}, [2]string{"Cookie", "browser-cookie"})
	require.Equal(t, http.StatusOK, res.status)
	var response metricspb.ExportMetricsServiceResponse
	require.NoError(t, proto.Unmarshal(res.body, &response))
	require.EqualValues(t, 2, response.GetPartialSuccess().GetRejectedDataPoints())
	got := <-receiver.batches
	require.Equal(t, []string{"Bearer fixture"}, got.metadata.Get("authorization"))
	require.Empty(t, got.metadata.Get("cookie"))
	resource := got.input.GetResourceMetrics()[0]
	require.Equal(t, "superagent-web", resource.GetResource().GetAttributes()[0].GetValue().GetStringValue())
	series := resource.GetScopeMetrics()[0].GetMetrics()
	require.Len(t, series, 1)
	require.Empty(t, series[0].GetDescription())
	require.Len(t, series[0].GetSum().GetDataPoints()[0].GetAttributes(), 1)
}

func TestTelemetryGatewayBoundsConcurrencyAndTime(t *testing.T) {
	entered := make(chan struct{}, 8)
	exited := make(chan struct{}, 8)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		entered <- struct{}{}
		<-r.Context().Done()
		exited <- struct{}{}
	}))
	t.Cleanup(upstream.Close)
	endpoint := startObserverTelemetryCore(t, coreserver.TelemetryOptions{OTLP: otlpexport.Config{
		Traces: observerSignal(t, upstream.URL, otlpexport.HTTPProtobuf, 2*time.Second),
	}})
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	results := make(chan int, cap(entered))
	for range cap(entered) {
		go func() {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+observerAPI+"traces", http.NoBody)
			if err != nil {
				results <- -1
				return
			}
			req.Header.Set("Content-Type", observerContentType)
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				results <- -1
				return
			}
			_ = res.Body.Close()
			results <- res.StatusCode
		}()
	}
	for range cap(entered) {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("all eight exports did not reach the receiver")
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+observerAPI+"traces", http.NoBody)
	require.NoError(t, err)
	req.Header.Set("Content-Type", observerContentType)
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.NoError(t, res.Body.Close())
	require.Equal(t, http.StatusTooManyRequests, res.StatusCode)
	for range cap(exited) {
		select {
		case <-exited:
		case <-ctx.Done():
			t.Fatal("the gateway did not cancel the upstream requests on deadline")
		}
	}
	for range cap(results) {
		select {
		case status := <-results:
			require.Equal(t, http.StatusBadGateway, status)
		case <-ctx.Done():
			t.Fatal("the gateway did not finish the client requests on deadline")
		}
	}
}
