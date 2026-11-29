package core

import (
	"slices"

	metricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	tracespb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricdata "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracedata "go.opentelemetry.io/proto/otlp/trace/v1"
)

func filterObserverTraces(input *tracespb.ExportTraceServiceRequest) {
	input.ResourceSpans = slices.DeleteFunc(input.GetResourceSpans(), func(resource *tracedata.ResourceSpans) bool {
		resource.Resource = observerResource(resource.GetResource())
		resource.SchemaUrl = ""
		resource.ScopeSpans = slices.DeleteFunc(resource.GetScopeSpans(), func(scope *tracedata.ScopeSpans) bool {
			scope.Scope = observerScope()
			scope.SchemaUrl = ""
			scope.Spans = slices.DeleteFunc(scope.GetSpans(), func(span *tracedata.Span) bool {
				switch span.GetName() {
				case "observer.document", "observer.view", "observer.http":
					span.Attributes = observerAttributes(span.GetAttributes())
					span.Events = nil
					span.Links = nil
					if status := span.GetStatus(); status != nil {
						status.Message = ""
					}
					return false
				default:
					return true
				}
			})
			return len(scope.GetSpans()) == 0
		})
		return len(resource.GetScopeSpans()) == 0
	})
}

func filterObserverMetrics(input *metricspb.ExportMetricsServiceRequest) {
	input.ResourceMetrics = slices.DeleteFunc(input.GetResourceMetrics(), func(resource *metricdata.ResourceMetrics) bool {
		resource.Resource = observerResource(resource.GetResource())
		resource.SchemaUrl = ""
		resource.ScopeMetrics = slices.DeleteFunc(resource.GetScopeMetrics(), func(scope *metricdata.ScopeMetrics) bool {
			scope.Scope = observerScope()
			scope.SchemaUrl = ""
			scope.Metrics = slices.DeleteFunc(scope.GetMetrics(), dropObserverMetric)
			return len(scope.GetMetrics()) == 0
		})
		return len(resource.GetScopeMetrics()) == 0
	})
}

func dropObserverMetric(metric *metricdata.Metric) bool {
	metric.Description = ""
	metric.Metadata = nil
	switch metric.GetName() {
	case "http.client.request.duration", "superagent.observer.view.duration":
		histogram := metric.GetHistogram()
		for _, point := range histogram.GetDataPoints() {
			point.Attributes = observerAttributes(point.GetAttributes())
			point.Exemplars = nil
		}
		return histogram == nil
	case "superagent.observer.live.active", "superagent.observer.live.ended":
		sum := metric.GetSum()
		for _, point := range sum.GetDataPoints() {
			point.Attributes = observerAttributes(point.GetAttributes())
			point.Exemplars = nil
		}
		return sum == nil
	default:
		return true
	}
}

func observerResource(resource *resourcepb.Resource) *resourcepb.Resource {
	attributes := []*commonpb.KeyValue{{
		Key:   "service.name",
		Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "superagent-web"}},
	}}
	for _, attribute := range resource.GetAttributes() {
		if attribute.GetKey() == "service.instance.id" {
			if _, ok := attribute.GetValue().GetValue().(*commonpb.AnyValue_StringValue); ok {
				attributes = append(attributes, attribute)
				break
			}
		}
	}
	return &resourcepb.Resource{Attributes: attributes}
}

func observerScope() *commonpb.InstrumentationScope {
	return &commonpb.InstrumentationScope{Name: "superagent.observer"}
}

func observerAttributes(attributes []*commonpb.KeyValue) []*commonpb.KeyValue {
	return slices.DeleteFunc(attributes, func(attribute *commonpb.KeyValue) bool {
		switch attribute.GetKey() {
		case "http.request.method", "superagent.observer.api", "superagent.observer.view", "superagent.outcome":
			_, allowed := attribute.GetValue().GetValue().(*commonpb.AnyValue_StringValue)
			return !allowed
		case "http.response.status_code":
			_, allowed := attribute.GetValue().GetValue().(*commonpb.AnyValue_IntValue)
			return !allowed
		default:
			return true
		}
	})
}
