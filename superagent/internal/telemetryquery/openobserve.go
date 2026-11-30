package telemetryquery

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

var (
	traceStreamName      = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z_0-9]{0,127}$`)
	traceAttributeColumn = strings.NewReplacer(".", "_", "-", "_")
)

// NewOpenObserveTraceClient accepts a validated URL for the organization API.
func NewOpenObserveTraceClient(endpoint *url.URL, stream string, auth BasicAuth) (*TraceClient, error) {
	path := strings.TrimRight(endpoint.EscapedPath(), "/")
	index := strings.LastIndex(path, "/api/")
	if index < 0 {
		return nil, errors.New("endpoint must end in /api/<organization>")
	}
	organization, err := url.PathUnescape(path[index+len("/api/"):])
	if err != nil || organization == "" || organization == "." || organization == ".." || strings.Contains(organization, "/") {
		return nil, errors.New("endpoint must end in /api/<organization>")
	}
	if stream == "" {
		stream = "default"
	}
	if !traceStreamName.MatchString(stream) {
		return nil, errors.New("stream must be a valid OpenObserve stream name")
	}
	search := endpoint.JoinPath("_search")
	search.RawQuery = "type=traces"
	return newTraceClient(auth, func(ctx context.Context, client queryHTTP, query TraceQuery) (TraceResult, error) {
		return searchOpenObserve(ctx, client, search.String(), stream, query)
	}), nil
}

type traceSearchHit struct {
	TraceID    string `json:"trace_id"`
	ID         string `json:"span_id"`
	ParentID   string `json:"reference_parent_span_id"`
	Name       string `json:"operation_name"`
	Service    string `json:"service_name"`
	StartNS    int64  `json:"start_time"`
	DurationUS int64  `json:"duration"`
	Status     int    `json:"status_code"`
}

func searchOpenObserve(ctx context.Context, client queryHTTP, endpoint, stream string, query TraceQuery) (TraceResult, error) {
	payload, err := json.Marshal(map[string]any{"query": map[string]any{
		"sql":        `SELECT * FROM "` + stream + `" WHERE trace_id = '` + query.ID + `' ORDER BY start_time,span_id`,
		"start_time": query.Start.UnixMicro(), "end_time": query.End.UnixMicro(), "from": 0, "size": query.Limit + 1,
	}, "search_type": "ui", "timeout": 10})
	if err != nil {
		return TraceResult{}, errors.New("cannot encode Trace query")
	}
	response, err := client.do(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return TraceResult{}, errors.New("cannot connect to Trace query source")
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return TraceResult{}, ErrTraceRejected
	}
	var page struct {
		Hits    []json.RawMessage `json:"hits"`
		Total   int               `json:"total"`
		Partial bool              `json:"is_partial"`
	}
	if decodeLimitedJSON(response.Body, maxTraceResponseBytes, &page) != nil || page.Hits == nil {
		return TraceResult{}, errors.New("invalid or oversized Trace search response")
	}
	result := TraceResult{
		Spans:   make([]Span, 0, len(page.Hits)),
		Partial: page.Partial || page.Total > query.Limit || len(page.Hits) > query.Limit,
	}
	for _, raw := range page.Hits {
		var hit traceSearchHit
		var columns map[string]json.RawMessage
		if json.Unmarshal(raw, &hit) != nil || json.Unmarshal(raw, &columns) != nil ||
			hit.DurationUS < 0 || hit.DurationUS > math.MaxInt64/int64(time.Microsecond) {
			continue
		}
		span := Span{
			TraceID: hit.TraceID, ID: hit.ID, ParentID: hit.ParentID, Name: hit.Name, Service: hit.Service,
			Start: time.Unix(0, hit.StartNS).UTC(), Duration: time.Duration(hit.DurationUS) * time.Microsecond,
			Status: hit.Status,
		}
		for _, key := range query.AttributeKeys {
			column := traceAttributeColumn.Replace(key)
			var value string
			if raw, ok := columns[column]; ok && json.Unmarshal(raw, &value) == nil && value != "" {
				if span.Attributes == nil {
					span.Attributes = make(map[string]string)
				}
				span.Attributes[key] = value
			}
		}
		result.Spans = append(result.Spans, span)
	}
	return result, nil
}
