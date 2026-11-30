package telemetryquery

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"sync"
)

// MetricsClient reads range queries from a Prometheus-compatible API.
type MetricsClient struct {
	endpoint url.URL
	http     queryHTTP
	inFlight chan struct{}
}

// NewMetricsClient adds the Prometheus range query path to the validated base URL.
func NewMetricsClient(endpoint *url.URL, auth BasicAuth) *MetricsClient {
	return &MetricsClient{
		endpoint: *endpoint.JoinPath("api", "v1", "query_range"),
		http:     newQueryHTTP(auth),
		inFlight: make(chan struct{}, 2),
	}
}

// Close releases idle connections owned by the client.
func (c *MetricsClient) Close() {
	if c != nil {
		c.http.client.CloseIdleConnections()
	}
}

// Series is a Prometheus time series with its original label names.
type Series struct {
	Labels  map[string]string
	Samples []Sample
}

// Sample contains a Unix timestamp in seconds and the reported sample value.
type Sample struct {
	UnixSeconds float64
	Value       float64
}

// RangeResult distinguishes empty series from an upstream error.
type RangeResult struct {
	Series []Series
	Err    error
}

// QueryRanges runs a group of range queries in parallel. It returns one result
// per expression in input order. Start, end, and step are in seconds.
func (c *MetricsClient) QueryRanges(ctx context.Context, expressions []string, start, end, step int64) ([]RangeResult, error) {
	if start > end || step <= 0 {
		return nil, errors.New("invalid Metrics query range")
	}
	select {
	case c.inFlight <- struct{}{}:
		defer func() { <-c.inFlight }()
	default:
		return nil, ErrBusy
	}
	results := make([]RangeResult, len(expressions))
	var pending sync.WaitGroup
	for i, expression := range expressions {
		pending.Go(func() {
			results[i].Series, results[i].Err = c.queryRange(ctx, expression, start, end, step)
		})
	}
	pending.Wait()
	return results, nil
}

func (c *MetricsClient) queryRange(ctx context.Context, expression string, start, end, step int64) ([]Series, error) {
	endpoint := c.endpoint
	endpoint.RawQuery = url.Values{
		"query": {expression}, "start": {strconv.FormatInt(start, 10)},
		"end": {strconv.FormatInt(end, 10)}, "step": {strconv.FormatInt(step, 10)},
	}.Encode()
	response, err := c.http.do(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, errors.New("cannot connect to Metrics query source")
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return nil, errors.New("metrics query source rejected the query")
	}
	var page struct {
		Status string
		Data   struct {
			ResultType string
			Result     []struct {
				Metric map[string]string
				Values [][2]json.RawMessage
			}
		}
	}
	const maxBytes = 2 << 20
	if decodeLimitedJSON(response.Body, maxBytes, &page) != nil ||
		page.Status != "success" || page.Data.ResultType != "matrix" || page.Data.Result == nil {
		return nil, errors.New("invalid or oversized Metrics query response")
	}
	series := make([]Series, 0, len(page.Data.Result))
	for _, result := range page.Data.Result {
		line := Series{Labels: result.Metric}
		for _, sample := range result.Values {
			var at float64
			var raw string
			if sample[0] == nil || string(sample[0]) == "null" ||
				json.Unmarshal(sample[0], &at) != nil || json.Unmarshal(sample[1], &raw) != nil {
				continue
			}
			value, err := strconv.ParseFloat(raw, 64)
			if err == nil {
				line.Samples = append(line.Samples, Sample{UnixSeconds: at, Value: value})
			}
		}
		series = append(series, line)
	}
	return series, nil
}
