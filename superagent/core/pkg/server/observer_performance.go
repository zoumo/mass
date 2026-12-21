package server

import (
	"context"
	"errors"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/zoumo/mass/superagent/core/internal/telemetryquery"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	observerpkg "github.com/zoumo/mass/superagent/core/pkg/observer"
)

type telemetryPerformance struct {
	From        int64               `json:"from"`
	Until       int64               `json:"until"`
	StepSeconds int64               `json:"stepSeconds"`
	Metrics     []performanceMetric `json:"metrics"`
}

type performanceMetric struct {
	ID          string              `json:"id"`
	Unavailable bool                `json:"unavailable,omitempty"`
	Series      []performanceSeries `json:"series"`
}

type performanceSeries struct {
	Dimensions map[string]string `json:"dimensions"`
	Points     [][2]float64      `json:"points"`
}

func (s *Server) performance(ctx context.Context, q url.Values) (telemetryPerformance, error) {
	var result telemetryPerformance
	var seconds, step int64
	switch q.Get("window") {
	case "15m":
		seconds, step = 900, 15
	case "", "1h":
		seconds, step = 3600, 30
	case "6h":
		seconds, step = 21600, 180
	case "24h":
		seconds, step = 86400, 300
	default:
		return result, model.Problem("invalid_argument", "invalid performance window")
	}
	// Cover the default minute-long export period at short resolutions.
	lookback := "[" + strconv.FormatInt(max(90, step), 10) + "s]"
	queries, err := observerpkg.MetricQueries(q, lookback)
	if err != nil {
		return result, err
	}
	if s.metricsQuery == nil {
		return result, model.Problem("failed_precondition", "Performance query source is not configured")
	}
	until := time.Now().Unix() / step * step
	from := until - seconds
	expressions := make([]string, len(queries))
	for i, query := range queries {
		expressions[i] = query.Expression
	}
	ranges, err := s.metricsQuery.QueryRanges(ctx, expressions, from, until, step)
	if errors.Is(err, telemetryquery.ErrBusy) {
		return result, model.Problem("unavailable", "Performance query source is busy")
	}
	if err != nil {
		return result, model.Problem("unavailable", err.Error())
	}
	result = telemetryPerformance{From: from, Until: until, StepSeconds: step, Metrics: make([]performanceMetric, len(queries))}
	for i, query := range queries {
		result.Metrics[i] = performanceMetric{
			ID: query.ID, Series: projectPerformanceSeries(ranges[i].Series, query.Labels, from, until, step),
			Unavailable: ranges[i].Err != nil,
		}
	}
	return result, nil
}

func projectPerformanceSeries(upstream []telemetryquery.Series, labels []string, from, until, step int64) []performanceSeries {
	series := []performanceSeries{}
	for _, result := range upstream {
		dimensions, ok := observerMetricDimensions(result.Labels, labels)
		if !ok {
			continue
		}
		previous := from - step
		line := performanceSeries{Dimensions: dimensions}
		for _, sample := range result.Samples {
			at := int64(sample.UnixSeconds)
			if float64(at) != sample.UnixSeconds || at < from || at > until || at <= previous || (at-from)%step != 0 {
				continue
			}
			value := sample.Value
			if value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
				continue
			}
			line.Points = append(line.Points, [2]float64{float64(at), value})
			previous = at
		}
		if len(line.Points) > 0 {
			series = append(series, line)
		}
	}
	dimensionKeys := make([]string, len(labels))
	for i, label := range labels {
		dimensionKeys[i] = observerMetricDimensionKey(label)
	}
	slices.SortFunc(series, func(a, b performanceSeries) int {
		for _, key := range dimensionKeys {
			if order := strings.Compare(a.Dimensions[key], b.Dimensions[key]); order != 0 {
				return order
			}
		}
		return 0
	})
	return series
}

func observerMetricDimensions(raw map[string]string, labels []string) (map[string]string, bool) {
	dimensions := make(map[string]string, len(labels))
	for _, key := range labels {
		value := raw[key]
		switch key {
		case "service_name":
			if value != "massd" && value != "superagent-core" {
				return nil, false
			}
		case "superagent_action":
			if value != "" && !observerpkg.ValidMetricFilter.MatchString(value) {
				return nil, false
			}
		default:
			if !observerpkg.ValidMetricFilter.MatchString(value) {
				return nil, false
			}
		}
		dimensions[observerMetricDimensionKey(key)] = value
	}
	return dimensions, true
}

func observerMetricDimensionKey(label string) string {
	switch label {
	case "service_name":
		return "service"
	case "service_instance_id":
		return "instance"
	default:
		return strings.TrimPrefix(label, "superagent_")
	}
}
