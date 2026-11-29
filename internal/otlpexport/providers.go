package otlpexport

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/zoumo/mass/massd/pkg/processmetrics"
)

const ShutdownTimeout = 5 * time.Second

// Providers contains the enabled SDK providers. Disabled providers are nil.
type Providers struct {
	Traces    trace.TracerProvider
	Metrics   metric.MeterProvider
	shutdowns []func(context.Context) error
}

// New initializes exporters with the resolved upstream settings. The process
// entrypoint owns OpenTelemetry diagnostic logging and the final shutdown.
func New(ctx context.Context, config Config, serviceName string, logger *slog.Logger) (*Providers, error) {
	p := &Providers{}
	if config.Traces == nil && config.Metrics == nil {
		return p, nil
	}
	res := resource.NewSchemaless(
		attribute.String("service.name", serviceName),
		attribute.String("service.instance.id", uuid.NewString()),
	)
	if config.Traces != nil {
		exporter, err := newTraceExporter(ctx, config.Traces)
		if err != nil {
			return nil, errors.New("cannot initialize OTLP trace exporter")
		}
		provider := sdktrace.NewTracerProvider(sdktrace.WithResource(res), sdktrace.WithBatcher(exporter))
		p.Traces = provider
		p.shutdowns = append(p.shutdowns, provider.Shutdown)
	}
	if config.Metrics != nil {
		exporter, err := newMetricExporter(ctx, config.Metrics)
		if err != nil {
			shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ShutdownTimeout)
			defer cancel()
			if p.Shutdown(shutdownCtx) != nil {
				logger.Warn("OpenTelemetry shutdown or flush failed")
			}
			return nil, errors.New("cannot initialize OTLP metric exporter")
		}
		reader := sdkmetric.NewPeriodicReader(exporter,
			sdkmetric.WithInterval(config.MetricInterval), processmetrics.WithRuntimeHistograms(logger))
		provider := sdkmetric.NewMeterProvider(sdkmetric.WithResource(res), sdkmetric.WithReader(reader))
		processmetrics.Register(provider, logger)
		p.Metrics = provider
		p.shutdowns = append(p.shutdowns, provider.Shutdown)
	}
	return p, nil
}

func newTraceExporter(ctx context.Context, signal *SignalConfig) (sdktrace.SpanExporter, error) {
	if signal.Protocol == GRPC {
		return otlptracegrpc.New(ctx,
			otlptracegrpc.WithEndpoint(signal.Endpoint.Host),
			otlptracegrpc.WithDialOption(signal.DialOptions()...),
			otlptracegrpc.WithHeaders(signal.Headers),
			otlptracegrpc.WithTimeout(signal.Timeout),
		)
	}
	// WithEndpointURL applies the resolved scheme after the SDK reads the
	// environment. WithEncoding likewise fixes this exporter's wire format.
	return otlptracehttp.New(ctx,
		otlptracehttp.WithEndpointURL(signal.Endpoint.String()),
		otlptracehttp.WithEncoding(otlptracehttp.EncodingProtobuf),
		otlptracehttp.WithHeaders(signal.Headers),
		otlptracehttp.WithTLSClientConfig(signal.TLS),
		otlptracehttp.WithTimeout(signal.Timeout),
	)
}

func newMetricExporter(ctx context.Context, signal *SignalConfig) (sdkmetric.Exporter, error) {
	if signal.Protocol == GRPC {
		return otlpmetricgrpc.New(ctx,
			otlpmetricgrpc.WithEndpoint(signal.Endpoint.Host),
			otlpmetricgrpc.WithDialOption(signal.DialOptions()...),
			otlpmetricgrpc.WithHeaders(signal.Headers),
			otlpmetricgrpc.WithTimeout(signal.Timeout),
		)
	}
	return otlpmetrichttp.New(ctx,
		otlpmetrichttp.WithEndpointURL(signal.Endpoint.String()),
		otlpmetrichttp.WithHeaders(signal.Headers),
		otlpmetrichttp.WithTLSClientConfig(signal.TLS),
		otlpmetrichttp.WithTimeout(signal.Timeout),
	)
}

// Shutdown flushes and closes the enabled providers against a common deadline.
func (p *Providers) Shutdown(ctx context.Context) error {
	var workers sync.WaitGroup
	failures := make([]error, len(p.shutdowns))
	for i, shutdown := range p.shutdowns {
		workers.Go(func() {
			failures[i] = shutdown(ctx)
		})
	}
	workers.Wait()
	return errors.Join(failures...)
}
