package main

import (
	"context"
	"log/slog"

	"github.com/go-logr/logr"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/zoumo/mass/internal/otlpexport"
)

type daemonTelemetry struct {
	traces    trace.TracerProvider
	metrics   metric.MeterProvider
	providers *otlpexport.Providers
}

func newTelemetry(ctx context.Context) (*daemonTelemetry, error) {
	config, err := otlpexport.LoadEnv()
	if err != nil {
		return nil, err
	}
	if config.Traces != nil || config.Metrics != nil {
		// SDK diagnostics can include exporter response bodies or endpoint details.
		otel.SetLogger(logr.Discard())
		otel.SetErrorHandler(otel.ErrorHandlerFunc(func(error) {
			slog.Warn("OpenTelemetry operation failed")
		}))
	}
	providers, err := otlpexport.New(ctx, config, "massd", slog.Default())
	if err != nil {
		return nil, err
	}
	t := &daemonTelemetry{traces: providers.Traces, metrics: providers.Metrics, providers: providers}
	if t.traces == nil {
		t.traces = tracenoop.NewTracerProvider()
	}
	if t.metrics == nil {
		t.metrics = metricnoop.NewMeterProvider()
	}
	return t, nil
}

func (t *daemonTelemetry) shutdown(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, otlpexport.ShutdownTimeout)
	defer cancel()
	if t.providers.Shutdown(ctx) != nil {
		slog.Warn("OpenTelemetry shutdown or flush failed")
	}
}
