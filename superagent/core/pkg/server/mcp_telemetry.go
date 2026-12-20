package server

import (
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"

	"context"
	"errors"
	"time"

	rpc2 "github.com/sourcegraph/jsonrpc2"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/zoumo/mass/superagent/core/pkg/model"
)

type mcpCallTelemetryContextKey struct{}

type mcpCallTelemetry struct {
	role, callerID, issueID, ticketID, sessionBindingID string
	targetTicketID, eventID                             string
}

func newMCPCallTelemetry(b sessionpkg.SessionBinding) *mcpCallTelemetry {
	u := &mcpCallTelemetry{role: b.Role, callerID: b.OwnerID, sessionBindingID: b.ID}
	switch b.Role {
	case "issue":
		u.issueID = b.OwnerID
	case "ticket":
		u.issueID, u.ticketID = b.IssueID, b.OwnerID
	}
	return u
}

func mcpCallTelemetryFrom(ctx context.Context) *mcpCallTelemetry {
	u, _ := ctx.Value(mcpCallTelemetryContextKey{}).(*mcpCallTelemetry)
	return u
}

func markMCPTicketTarget(ctx context.Context, ticketID string) {
	if u := mcpCallTelemetryFrom(ctx); u != nil {
		u.targetTicketID = ticketID
	}
}

func mcpOutcome(err error) string {
	if err == nil {
		return "ok"
	}
	if business, ok := errors.AsType[*model.Error](err); ok {
		return business.Code
	}
	if _, ok := errors.AsType[*rpc2.Error](err); ok {
		return "invalid_argument"
	}
	return "unavailable"
}

func (s *Store) recordMCPTool(ctx context.Context, start time.Time, usage *mcpCallTelemetry, tool string, err error) {
	duration, outcome := time.Since(start), mcpOutcome(err)
	attrs := []attribute.KeyValue{
		attribute.String("superagent.role", usage.role),
		attribute.String("superagent.tool", tool),
		attribute.String("superagent.outcome", outcome),
	}
	s.telemetry.mcpToolDuration.Record(ctx, duration.Seconds(), metric.WithAttributes(attrs...))
	span := trace.SpanFromContext(ctx)
	span.SetAttributes(attrs...)
	for key, value := range map[string]string{
		"superagent.caller.id":          usage.callerID,
		"superagent.issue.id":           usage.issueID,
		"superagent.ticket.id":          usage.ticketID,
		"superagent.session_binding.id": usage.sessionBindingID,
		"superagent.target.ticket.id":   usage.targetTicketID,
		"superagent.event.id":           usage.eventID,
	} {
		if value != "" {
			span.SetAttributes(attribute.String(key, value))
		}
	}
	if err != nil {
		span.SetStatus(codes.Error, "")
	}
}
