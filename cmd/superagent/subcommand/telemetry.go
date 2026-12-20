package subcommand

import (
	"context"
	"log/slog"

	"github.com/go-logr/logr"
	"go.opentelemetry.io/otel"

	"github.com/zoumo/mass/internal/otlpexport"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
)

type telemetryRuntime struct {
	options   coreserver.TelemetryOptions
	logger    *slog.Logger
	providers *otlpexport.Providers
}

func newTelemetryRuntime(ctx context.Context, logger *slog.Logger) (*telemetryRuntime, error) {
	config, err := otlpexport.LoadEnv()
	if err != nil {
		return nil, err
	}
	if config.Traces != nil || config.Metrics != nil {
		// SDK diagnostics can include exporter response bodies or endpoint details.
		otel.SetLogger(logr.Discard())
		otel.SetErrorHandler(otel.ErrorHandlerFunc(func(error) {
			logger.Warn("OpenTelemetry operation failed")
		}))
	}
	providers, err := otlpexport.New(ctx, config, "superagent-core", logger)
	if err != nil {
		return nil, err
	}
	return &telemetryRuntime{
		options:   coreserver.TelemetryOptions{Traces: providers.Traces, Metrics: providers.Metrics, OTLP: config},
		logger:    logger,
		providers: providers,
	}, nil
}

func (t *telemetryRuntime) shutdown(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, otlpexport.ShutdownTimeout)
	defer cancel()
	if t.providers.Shutdown(ctx) != nil {
		t.logger.Warn("OpenTelemetry shutdown or flush failed")
	}
}
