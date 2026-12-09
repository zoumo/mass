package closetrace

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type sessionKey struct{}

type session struct {
	id       string
	provider string
}

func Bind(ctx context.Context, id, provider string) context.Context {
	if previous, ok := ctx.Value(sessionKey{}).(session); ok && previous.id == id && provider == "" {
		return ctx
	}
	span := trace.SpanFromContext(ctx)
	span.SetAttributes(attribute.String("session_id", id))
	if provider != "" {
		span.SetAttributes(attribute.String("provider", provider))
	}
	return context.WithValue(ctx, sessionKey{}, session{id: id, provider: provider})
}

func NativeReleased(ctx context.Context, released bool) {
	if _, ok := ctx.Value(sessionKey{}).(session); ok {
		trace.SpanFromContext(ctx).SetAttributes(attribute.Bool("native_released", released))
	}
}

func Start(ctx context.Context, stage string) func(error, ...attribute.KeyValue) {
	bound, ok := ctx.Value(sessionKey{}).(session)
	if !ok {
		return func(error, ...attribute.KeyValue) {}
	}
	start := time.Now()
	log(ctx, slog.LevelDebug, bound, "Session close stage started", "stage", stage)
	return func(err error, evidence ...attribute.KeyValue) {
		outcome := Outcome(err)
		elapsed := float64(time.Since(start)) / float64(time.Millisecond)
		attrs := []attribute.KeyValue{
			attribute.String("stage", stage),
			attribute.String("outcome", outcome),
			attribute.Float64("duration_ms", elapsed),
		}
		trace.SpanFromContext(ctx).AddEvent("close.stage", trace.WithAttributes(append(attrs, evidence...)...))
		fields := []any{"stage", stage, "outcome", outcome, "duration_ms", elapsed}
		for _, value := range evidence {
			fields = append(fields, string(value.Key), value.Value.AsInterface())
		}
		level := slog.LevelDebug
		if err != nil {
			level = slog.LevelWarn
		}
		log(ctx, level, bound, "Session close stage finished", fields...)
	}
}

func Outcome(err error) string {
	switch {
	case err == nil:
		return "success"
	case errors.Is(err, context.Canceled):
		return "context_canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "context_deadline_exceeded"
	default:
		return "failed"
	}
}

func Warn(ctx context.Context, message string, fields ...any) {
	bound, _ := ctx.Value(sessionKey{}).(session)
	log(ctx, slog.LevelWarn, bound, message, fields...)
}

func log(ctx context.Context, level slog.Level, bound session, message string, fields ...any) {
	if !slog.Default().Enabled(ctx, level) {
		return
	}
	if bound.id != "" {
		fields = append(fields, "session_id", bound.id)
	}
	if bound.provider != "" {
		fields = append(fields, "provider", bound.provider)
	}
	if span := trace.SpanContextFromContext(ctx); span.IsValid() {
		fields = append(fields, "trace_id", span.TraceID().String())
	}
	slog.Log(ctx, level, message, fields...)
}
