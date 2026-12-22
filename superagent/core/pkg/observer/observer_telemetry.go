package observer

import (
	"bytes"
	"context"
	"errors"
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
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

const (
	TracePath   = "/apis/core/v1/telemetry/traces"
	MetricsPath = "/apis/core/v1/telemetry/metrics"
)

const (
	OTLPContentType = "application/x-protobuf"
	OTLPMaxRequest  = corehttp.MaxRequestBytes
	OTLPMaxResponse = 32 << 10
	OTLPReadTimeout = 3 * time.Second
)

type TelemetryGateway struct {
	traces   *OTLPUpstream
	metrics  *OTLPUpstream
	limit    *rate.Limiter
	inFlight chan struct{}
}

type OTLPUpstream struct {
	config *otlpexport.SignalConfig
	http   *http.Client
	grpc   *grpc.ClientConn
}

type Capabilities struct {
	Traces  bool `json:"traces"`
	Metrics bool `json:"metrics"`
}

func NewTelemetryGateway(config otlpexport.Config) (*TelemetryGateway, error) {
	traces, err := NewOTLPUpstream(config.Traces)
	if err != nil {
		return nil, err
	}
	metrics, err := NewOTLPUpstream(config.Metrics)
	if err != nil {
		traces.Close()
		return nil, err
	}
	return &TelemetryGateway{
		traces: traces, metrics: metrics, limit: rate.NewLimiter(16, 16), inFlight: make(chan struct{}, 8),
	}, nil
}

func NewOTLPUpstream(config *otlpexport.SignalConfig) (*OTLPUpstream, error) {
	if config == nil {
		return nil, nil
	}
	upstream := &OTLPUpstream{config: config}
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

func (g *TelemetryGateway) Capabilities() Capabilities {
	if g == nil {
		return Capabilities{}
	}
	return Capabilities{Traces: g.traces != nil, Metrics: g.metrics != nil}
}

func (g *TelemetryGateway) Close() {
	if g != nil {
		g.traces.Close()
		g.metrics.Close()
	}
}

func (u *OTLPUpstream) Close() {
	if u == nil {
		return
	}
	if u.grpc != nil {
		_ = u.grpc.Close()
	} else {
		u.http.CloseIdleConnections()
	}
}

func (g *TelemetryGateway) upstream(path string) *OTLPUpstream {
	if g == nil {
		return nil
	}
	switch path {
	case TracePath:
		return g.traces
	case MetricsPath:
		return g.metrics
	default:
		return nil
	}
}

func (g *TelemetryGateway) Serve(w http.ResponseWriter, r *http.Request) {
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
	if r.Header.Get("Content-Type") != OTLPContentType || r.Header.Get("Content-Encoding") != "" {
		w.WriteHeader(http.StatusUnsupportedMediaType)
		return
	}
	if r.ContentLength > OTLPMaxRequest {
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
	w.Header().Set("Content-Type", OTLPContentType)
	_, _ = w.Write(body)
}

func readObserverOTLP(w http.ResponseWriter, r *http.Request) ([]byte, int) {
	controller := http.NewResponseController(w)
	if err := controller.SetReadDeadline(time.Now().Add(OTLPReadTimeout)); err != nil {
		return nil, http.StatusServiceUnavailable
	}
	defer func() { _ = controller.SetReadDeadline(time.Time{}) }()
	payload, err := io.ReadAll(http.MaxBytesReader(w, r.Body, OTLPMaxRequest))
	if err == nil {
		return payload, http.StatusOK
	}
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		return nil, http.StatusRequestEntityTooLarge
	}
	return nil, http.StatusBadRequest
}

func (u *OTLPUpstream) export(ctx context.Context, path string, payload []byte) ([]byte, int) {
	decode := proto.UnmarshalOptions{DiscardUnknown: true}
	if path == TracePath {
		input := new(tracespb.ExportTraceServiceRequest)
		if err := decode.Unmarshal(payload, input); err != nil {
			return nil, http.StatusBadRequest
		}
		FilterTraces(input)
		if u.grpc == nil {
			return u.sendHTTP(ctx, input, new(tracespb.ExportTraceServiceResponse))
		}
		ctx = u.withGRPCHeaders(ctx)
		output, err := tracespb.NewTraceServiceClient(u.grpc).Export(ctx, input, grpc.MaxCallRecvMsgSize(OTLPMaxResponse))
		return observerGRPCResponse(output, err)
	}
	input := new(metricspb.ExportMetricsServiceRequest)
	if err := decode.Unmarshal(payload, input); err != nil {
		return nil, http.StatusBadRequest
	}
	FilterMetrics(input)
	if u.grpc == nil {
		return u.sendHTTP(ctx, input, new(metricspb.ExportMetricsServiceResponse))
	}
	ctx = u.withGRPCHeaders(ctx)
	output, err := metricspb.NewMetricsServiceClient(u.grpc).Export(ctx, input, grpc.MaxCallRecvMsgSize(OTLPMaxResponse))
	return observerGRPCResponse(output, err)
}

func (u *OTLPUpstream) withGRPCHeaders(ctx context.Context) context.Context {
	return metadata.NewOutgoingContext(ctx, metadata.New(u.config.Headers))
}

func observerGRPCResponse(output proto.Message, err error) ([]byte, int) {
	switch status.Code(err) {
	case codes.OK:
		body, marshalErr := proto.Marshal(output)
		if marshalErr != nil || len(body) > OTLPMaxResponse {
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

func (u *OTLPUpstream) sendHTTP(ctx context.Context, input, output proto.Message) ([]byte, int) {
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
	req.Header.Set("Content-Type", OTLPContentType)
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
		body, readErr := io.ReadAll(io.LimitReader(res.Body, OTLPMaxResponse+1))
		if readErr != nil || len(body) > OTLPMaxResponse || proto.Unmarshal(body, output) != nil {
			return nil, http.StatusBadGateway
		}
		return body, http.StatusOK
	default:
		return nil, http.StatusBadGateway
	}
}
