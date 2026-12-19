package telemetryquery

import (
	"cmp"
	"context"
	"errors"
	"math"
	"slices"
	"time"
)

// ErrTraceNotFound indicates that the query found no valid spans in its window.
var ErrTraceNotFound = errors.New("trace has no spans in the search window")

// ErrTraceRejected indicates that the upstream sent an unsuccessful HTTP status.
var ErrTraceRejected = errors.New("trace query source rejected the search")

// TraceQuery defines a trace lookup and the span attributes the caller needs.
type TraceQuery struct {
	ID            string
	Start, End    time.Time
	Limit         int
	AttributeKeys []string
}

// Span is a span with an absolute start time and duration.
type Span struct {
	TraceID, ID, ParentID, Name, Service string
	Start                                time.Time
	Duration                             time.Duration
	Status                               int
	Attributes                           map[string]string
}

// TraceResult includes ordered spans and the completeness of the lookup.
type TraceResult struct {
	Spans   []Span
	Partial bool
}

const maxTraceResponseBytes = 8 << 20

// TraceClient reads trace spans from a configured backend.
type TraceClient struct {
	http     queryHTTP
	inFlight chan struct{}
	search   func(context.Context, queryHTTP, TraceQuery) (TraceResult, error)
}

func newTraceClient(auth BasicAuth, search func(context.Context, queryHTTP, TraceQuery) (TraceResult, error)) *TraceClient {
	return &TraceClient{http: newQueryHTTP(auth), inFlight: make(chan struct{}, 4), search: search}
}

// Close releases idle connections owned by the client.
func (c *TraceClient) Close() {
	if c != nil {
		c.http.client.CloseIdleConnections()
	}
}

// Query reads the trace, filters invalid spans, and applies the span limit.
func (c *TraceClient) Query(ctx context.Context, query TraceQuery) (TraceResult, error) {
	if !validID(query.ID, 32) || !query.Start.Before(query.End) || query.Limit <= 0 || query.Limit == math.MaxInt {
		return TraceResult{}, errors.New("invalid Trace query")
	}
	select {
	case c.inFlight <- struct{}{}:
		defer func() { <-c.inFlight }()
	default:
		return TraceResult{}, ErrBusy
	}
	result, err := c.search(ctx, c.http, query)
	if err != nil {
		return TraceResult{}, err
	}
	seen := make(map[string]bool, len(result.Spans))
	result.Spans = slices.DeleteFunc(result.Spans, func(span Span) bool {
		if span.TraceID != query.ID || !validID(span.ID, 16) || span.Start.UnixNano() <= 0 ||
			span.Duration < 0 || span.Start.Before(query.Start) || span.Start.After(query.End) || seen[span.ID] {
			return true
		}
		seen[span.ID] = true
		return false
	})
	if len(result.Spans) == 0 {
		return TraceResult{}, ErrTraceNotFound
	}
	slices.SortFunc(result.Spans, func(a, b Span) int {
		if order := a.Start.Compare(b.Start); order != 0 {
			return order
		}
		return cmp.Compare(a.ID, b.ID)
	})
	if len(result.Spans) > query.Limit {
		result.Spans = result.Spans[:query.Limit]
		result.Partial = true
	}
	return result, nil
}

func validID(id string, length int) bool {
	if len(id) != length {
		return false
	}
	var nonzero bool
	for i := range len(id) {
		ch := id[i]
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return false
		}
		nonzero = nonzero || ch != '0'
	}
	return nonzero
}
