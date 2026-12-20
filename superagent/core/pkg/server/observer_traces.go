package server

import (
	"context"
	"errors"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/zoumo/mass/superagent/core/internal/telemetryquery"
	"github.com/zoumo/mass/superagent/core/pkg/model"
)

const (
	observerTraceLimit  = 1000
	observerTraceWindow = 7 * 24 * time.Hour
)

type telemetrySpan struct {
	ID         string  `json:"id"`
	ParentID   string  `json:"parentId,omitempty"`
	Name       string  `json:"name"`
	Service    string  `json:"service"`
	OffsetUS   float64 `json:"offsetUs"`
	DurationUS int64   `json:"durationUs"`
	Status     int     `json:"status"`
	Role       string  `json:"role,omitempty"`
	Tool       string  `json:"tool,omitempty"`
	Action     string  `json:"action,omitempty"`
	Outcome    string  `json:"outcome,omitempty"`
	CallerID   string  `json:"callerId,omitempty"`
	EventID    string  `json:"eventId,omitempty"`
}

type telemetryTrace struct {
	TraceID   string          `json:"traceId"`
	StartedAt time.Time       `json:"startedAt"`
	Spans     []telemetrySpan `json:"spans"`
	Truncated bool            `json:"truncated"`
}

func (s *Server) readTrace(ctx context.Context, id, at string) (telemetryTrace, error) {
	result := telemetryTrace{TraceID: id, Spans: []telemetrySpan{}}
	if _, err := trace.TraceIDFromHex(id); err != nil {
		return result, model.Problem("invalid_argument", "invalid Trace ID")
	}
	if s.traceQuery == nil {
		return result, model.Problem("failed_precondition", "Trace query source is not configured")
	}
	end := time.Now()
	start := end.Add(-observerTraceWindow)
	if at != "" {
		anchor, err := time.Parse(time.RFC3339Nano, at)
		if err != nil || anchor.After(end.Add(time.Minute)) || anchor.Year() < 1970 {
			return result, model.Problem("invalid_argument", "invalid Trace time anchor")
		}
		start = anchor.Add(-observerTraceWindow)
		end = end.Add(time.Minute)
		if latest := anchor.Add(observerTraceWindow); latest.Before(end) {
			end = latest
		}
	}
	found, err := s.traceQuery.Query(ctx, telemetryquery.TraceQuery{
		ID: id, Start: start, End: end, Limit: observerTraceLimit,
		AttributeKeys: []string{
			"superagent.role", "superagent.tool", "superagent.action", "superagent.outcome",
			"superagent.caller.id", "superagent.event.id",
		},
	})
	switch {
	case errors.Is(err, telemetryquery.ErrBusy):
		return result, model.Problem("unavailable", "Trace query source is busy")
	case errors.Is(err, telemetryquery.ErrTraceNotFound):
		return result, model.Problem("not_found", "Trace has no spans in the search window")
	case errors.Is(err, telemetryquery.ErrTraceRejected):
		return result, model.Problem("unavailable", "Trace query source rejected the search")
	case err != nil:
		return result, model.Problem("unavailable", err.Error())
	}
	result.StartedAt = found.Spans[0].Start
	result.Truncated = found.Partial
	for _, span := range found.Spans {
		result.Spans = append(result.Spans, telemetrySpan{
			ID: span.ID, ParentID: span.ParentID, Name: span.Name, Service: span.Service,
			OffsetUS:   float64(span.Start.Sub(result.StartedAt)) / float64(time.Microsecond),
			DurationUS: span.Duration.Microseconds(), Status: span.Status,
			Role: span.Attributes["superagent.role"], Tool: span.Attributes["superagent.tool"],
			Action: span.Attributes["superagent.action"], Outcome: span.Attributes["superagent.outcome"],
			CallerID: span.Attributes["superagent.caller.id"], EventID: span.Attributes["superagent.event.id"],
		})
	}
	return result, nil
}
