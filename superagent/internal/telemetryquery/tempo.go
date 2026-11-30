package telemetryquery

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// NewTempoTraceClient accepts a validated URL for the Tempo query API.
func NewTempoTraceClient(endpoint *url.URL, auth BasicAuth) *TraceClient {
	traces := endpoint.JoinPath("api", "v2", "traces")
	return newTraceClient(auth, func(ctx context.Context, client queryHTTP, query TraceQuery) (TraceResult, error) {
		return searchTempo(ctx, client, traces, query)
	})
}

type tempoTraceResponse struct {
	Trace *struct {
		ResourceSpans []struct {
			Resource struct {
				Attributes tempoAttributes `json:"attributes"`
			} `json:"resource"`
			ScopeSpans []struct {
				Spans []json.RawMessage `json:"spans"`
			} `json:"scopeSpans"`
		} `json:"resourceSpans"`
	} `json:"trace"`
	Status json.RawMessage `json:"status"`
}

type tempoSpan struct {
	TraceID    string          `json:"traceId"`
	ID         string          `json:"spanId"`
	ParentID   string          `json:"parentSpanId"`
	Name       string          `json:"name"`
	StartNS    json.Number     `json:"startTimeUnixNano"`
	EndNS      json.Number     `json:"endTimeUnixNano"`
	Attributes tempoAttributes `json:"attributes"`
	Status     struct {
		Code json.RawMessage `json:"code"`
	} `json:"status"`
}

type tempoAttributes []struct {
	Key   string `json:"key"`
	Value struct {
		String string `json:"stringValue"`
	} `json:"value"`
}

func (attrs tempoAttributes) stringValue(key string) string {
	for _, attr := range attrs {
		if attr.Key == key {
			return attr.Value.String
		}
	}
	return ""
}

func searchTempo(ctx context.Context, client queryHTTP, traces *url.URL, query TraceQuery) (TraceResult, error) {
	endpoint := traces.JoinPath(query.ID)
	// Include the whole Core window in Tempo's second-resolution block search.
	end := query.End.Unix()
	if query.End.Nanosecond() != 0 {
		end++
	}
	endpoint.RawQuery = url.Values{
		"start":        {strconv.FormatInt(query.Start.Unix(), 10)},
		"end":          {strconv.FormatInt(end, 10)},
		"span_pruning": {"false"},
	}.Encode()
	response, err := client.do(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return TraceResult{}, errors.New("cannot connect to Trace query source")
	}
	defer func() { _ = response.Body.Close() }()
	switch response.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return TraceResult{}, ErrTraceNotFound
	default:
		return TraceResult{}, ErrTraceRejected
	}

	var body tempoTraceResponse
	if decodeLimitedJSON(response.Body, maxTraceResponseBytes, &body) != nil || body.Trace == nil {
		return TraceResult{}, errors.New("invalid or oversized Trace search response")
	}
	status := string(body.Status)
	result := TraceResult{Partial: status == "1" || status == `"PARTIAL"`}
	for _, group := range body.Trace.ResourceSpans {
		service := group.Resource.Attributes.stringValue("service.name")
		for _, scope := range group.ScopeSpans {
			for _, raw := range scope.Spans {
				if span, ok := decodeTempoSpan(raw, service, query.AttributeKeys); ok {
					result.Spans = append(result.Spans, span)
				}
			}
		}
	}
	return result, nil
}

func decodeTempoSpan(raw json.RawMessage, service string, keys []string) (Span, bool) {
	var source tempoSpan
	if json.Unmarshal(raw, &source) != nil {
		return Span{}, false
	}
	start, startErr := source.StartNS.Int64()
	end, endErr := source.EndNS.Int64()
	if startErr != nil || endErr != nil || start <= 0 || end < start {
		return Span{}, false
	}
	span := Span{
		TraceID: tempoHexID(source.TraceID, 16), ID: tempoHexID(source.ID, 8), ParentID: tempoHexID(source.ParentID, 8),
		Name: source.Name, Service: service, Start: time.Unix(0, start).UTC(), Duration: time.Duration(end - start),
	}
	switch string(source.Status.Code) {
	case "1", `"STATUS_CODE_OK"`:
		span.Status = 1
	case "2", `"STATUS_CODE_ERROR"`:
		span.Status = 2
	}
	for _, key := range keys {
		if value := source.Attributes.stringValue(key); value != "" {
			if span.Attributes == nil {
				span.Attributes = make(map[string]string)
			}
			span.Attributes[key] = value
		}
	}
	return span, true
}

// Tempo uses base64 in protobuf JSON. OTLP JSON encodes the same IDs in hex.
func tempoHexID(encoded string, size int) string {
	if id := strings.ToLower(encoded); validID(id, size*2) {
		return id
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(data) != size {
		return ""
	}
	id := hex.EncodeToString(data)
	if !validID(id, size*2) {
		return ""
	}
	return id
}
