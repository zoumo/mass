package core

import (
	"bytes"
	"context"
	"errors"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"io"
	"net/http"
	"time"

	metricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	tracespb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"golang.org/x/time/rate"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/zoumo/mass/internal/otlpexport"
)

const (
	observerOTLPContentType = "application/x-protobuf"
	observerOTLPMaxRequest  = 1 << 20
	observerOTLPMaxResponse = 32 << 10
	observerOTLPReadTimeout = 3 * time.Second
)

type observerTelemetryGateway struct {
	traces   *observerOTLPUpstream
	metrics  *observerOTLPUpstream
	limit    *rate.Limiter
	inFlight chan struct{}
}

type observerOTLPUpstream struct {
	config *otlpexport.SignalConfig
	http   *http.Client
	grpc   *grpc.ClientConn
}

type observerTelemetryCapabilities struct {
	Traces  bool `json:"traces"`
	Metrics bool `json:"metrics"`
}

func newObserverTelemetryGateway(config otlpexport.Config) (*observerTelemetryGateway, error) {
	traces, err := newObserverOTLPUpstream(config.Traces)
	if err != nil {
		return nil, err
	}
	metrics, err := newObserverOTLPUpstream(config.Metrics)
	if err != nil {
		traces.close()
		return nil, err
	}
	return &observerTelemetryGateway{
		traces: traces, metrics: metrics, limit: rate.NewLimiter(16, 16), inFlight: make(chan struct{}, 8),
	}, nil
}

func newObserverOTLPUpstream(config *otlpexport.SignalConfig) (*observerOTLPUpstream, error) {
	if config == nil {
		return nil, nil
	}
	upstream := &observerOTLPUpstream{config: config}
	if config.Protocol == otlpexport.GRPC {
		opts := append(config.DialOptions(), grpc.WithNoProxy(), grpc.WithUserAgent("superagent-web-otlp"))
		conn, err := grpc.NewClient(config.Endpoint.Host, opts...)
		if err != nil {
			return nil, model.Problem("unavailable", "cannot initialize Web OTLP gRPC client")
		}
		upstream.grpc = conn
		return upstream, nil
	}
	upstream.http = &http.Client{
		// The Web relay uses only the configured destination and credentials.
		Transport: &http.Transport{
			DisableCompression:  true,
			ForceAttemptHTTP2:   true,
			TLSClientConfig:     config.TLS.Clone(),
			MaxIdleConnsPerHost: 4,
			IdleConnTimeout:     30 * time.Second,
		},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return upstream, nil
}

func (g *observerTelemetryGateway) capabilities() observerTelemetryCapabilities {
	if g == nil {
		return observerTelemetryCapabilities{}
	}
	return observerTelemetryCapabilities{Traces: g.traces != nil, Metrics: g.metrics != nil}
}

func (g *observerTelemetryGateway) close() {
	if g != nil {
		g.traces.close()
		g.metrics.close()
	}
}

func (u *observerOTLPUpstream) close() {
	if u == nil {
		return
	}
	if u.grpc != nil {
		_ = u.grpc.Close()
	} else {
		u.http.CloseIdleConnections()
	}
}

func (g *observerTelemetryGateway) upstream(path string) *observerOTLPUpstream {
	if g == nil {
		return nil
	}
	switch path {
	case telemetryTracePath:
		return g.traces
	case telemetryMetricsPath:
		return g.metrics
	default:
		return nil
	}
}

func (g *observerTelemetryGateway) serve(w http.ResponseWriter, r *http.Request) {
	upstream := g.upstream(r.URL.Path)
	if upstream == nil || r.URL.RawPath != "" || r.URL.ForceQuery || r.URL.RawQuery != "" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.Header.Get("Content-Type") != observerOTLPContentType || r.Header.Get("Content-Encoding") != "" {
		w.WriteHeader(http.StatusUnsupportedMediaType)
		return
	}
	if r.ContentLength > observerOTLPMaxRequest {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	}
	if !g.limit.Allow() {
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	select {
	case g.inFlight <- struct{}{}:
		defer func() { <-g.inFlight }()
	default:
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	payload, code := readObserverOTLP(w, r)
	if code != http.StatusOK {
		w.WriteHeader(code)
		return
	}

	controller := http.NewResponseController(w)
	if err := controller.SetWriteDeadline(time.Now().Add(upstream.config.Timeout).Add(time.Second)); err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	defer func() { _ = controller.SetWriteDeadline(time.Time{}) }()
	ctx, cancel := context.WithTimeout(r.Context(), upstream.config.Timeout)
	defer cancel()
	body, code := upstream.export(ctx, r.URL.Path, payload)
	if code != http.StatusOK {
		w.WriteHeader(code)
		return
	}
	w.Header().Set("Content-Type", observerOTLPContentType)
	_, _ = w.Write(body)
}

func readObserverOTLP(w http.ResponseWriter, r *http.Request) ([]byte, int) {
	controller := http.NewResponseController(w)
	if err := controller.SetReadDeadline(time.Now().Add(observerOTLPReadTimeout)); err != nil {
		return nil, http.StatusServiceUnavailable
	}
	defer func() { _ = controller.SetReadDeadline(time.Time{}) }()
	payload, err := io.ReadAll(httpMaxBytesReader(w, r.Body, observerOTLPMaxRequest))
	if err == nil {
		return payload, http.StatusOK
	}
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		return nil, http.StatusRequestEntityTooLarge
	}
	return nil, http.StatusBadRequest
}

func (u *observerOTLPUpstream) export(ctx context.Context, path string, payload []byte) ([]byte, int) {
	decode := proto.UnmarshalOptions{DiscardUnknown: true}
	if path == telemetryTracePath {
		input := new(tracespb.ExportTraceServiceRequest)
		if err := decode.Unmarshal(payload, input); err != nil {
			return nil, http.StatusBadRequest
		}
		filterObserverTraces(input)
		if u.grpc == nil {
			return u.sendHTTP(ctx, input, new(tracespb.ExportTraceServiceResponse))
		}
		ctx = u.withGRPCHeaders(ctx)
		output, err := tracespb.NewTraceServiceClient(u.grpc).Export(ctx, input, grpc.MaxCallRecvMsgSize(observerOTLPMaxResponse))
		return observerGRPCResponse(output, err)
	}
	input := new(metricspb.ExportMetricsServiceRequest)
	if err := decode.Unmarshal(payload, input); err != nil {
		return nil, http.StatusBadRequest
	}
	filterObserverMetrics(input)
	if u.grpc == nil {
		return u.sendHTTP(ctx, input, new(metricspb.ExportMetricsServiceResponse))
	}
	ctx = u.withGRPCHeaders(ctx)
	output, err := metricspb.NewMetricsServiceClient(u.grpc).Export(ctx, input, grpc.MaxCallRecvMsgSize(observerOTLPMaxResponse))
	return observerGRPCResponse(output, err)
}

func (u *observerOTLPUpstream) withGRPCHeaders(ctx context.Context) context.Context {
	return metadata.NewOutgoingContext(ctx, metadata.New(u.config.Headers))
}

func observerGRPCResponse(output proto.Message, err error) ([]byte, int) {
	switch status.Code(err) {
	case codes.OK:
		body, marshalErr := proto.Marshal(output)
		if marshalErr != nil || len(body) > observerOTLPMaxResponse {
			return nil, http.StatusBadGateway
		}
		return body, http.StatusOK
	case codes.InvalidArgument:
		return nil, http.StatusBadRequest
	case codes.Unavailable:
		return nil, http.StatusServiceUnavailable
	default:
		return nil, http.StatusBadGateway
	}
}

func (u *observerOTLPUpstream) sendHTTP(ctx context.Context, input, output proto.Message) ([]byte, int) {
	payload, err := proto.Marshal(input)
	if err != nil {
		return nil, http.StatusBadGateway
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.config.Endpoint.String(), bytes.NewReader(payload))
	if err != nil {
		return nil, http.StatusBadGateway
	}
	for key, value := range u.config.Headers {
		req.Header.Set(key, value)
	}
	req.Header.Set("Content-Type", observerOTLPContentType)
	req.Header.Set("User-Agent", "superagent-web-otlp")
	res, err := u.http.Do(req)
	if err != nil {
		return nil, http.StatusBadGateway
	}
	defer func() { _ = res.Body.Close() }()
	switch res.StatusCode {
	case http.StatusTooManyRequests, http.StatusServiceUnavailable, http.StatusBadRequest:
		return nil, res.StatusCode
	case http.StatusOK:
		body, readErr := io.ReadAll(io.LimitReader(res.Body, observerOTLPMaxResponse+1))
		if readErr != nil || len(body) > observerOTLPMaxResponse || proto.Unmarshal(body, output) != nil {
			return nil, http.StatusBadGateway
		}
		return body, http.StatusOK
	default:
		return nil, http.StatusBadGateway
	}
}
