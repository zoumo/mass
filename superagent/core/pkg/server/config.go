// Package server owns Core composition and lifecycle configuration contracts.
package server

import (
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/zoumo/mass/internal/otlpexport"
)

type TelemetryOptions struct {
	Traces  trace.TracerProvider
	Metrics metric.MeterProvider
	OTLP    otlpexport.Config
}
