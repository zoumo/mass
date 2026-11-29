import { W3CTraceContextPropagator } from '@opentelemetry/core'
import { OTLPMetricExporter } from '@opentelemetry/exporter-metrics-otlp-proto'
import { OTLPTraceExporter } from '@opentelemetry/exporter-trace-otlp-proto'
import { resourceFromAttributes } from '@opentelemetry/resources'
import { MeterProvider, PeriodicExportingMetricReader } from '@opentelemetry/sdk-metrics'
import { BatchSpanProcessor, TracerProvider } from '@opentelemetry/sdk-trace'

function instanceId() {
  if (typeof crypto.randomUUID === 'function') return crypto.randomUUID()
  return Array.from(crypto.getRandomValues(new Uint8Array(16)), byte => byte.toString(16).padStart(2, '0')).join('')
}

export type TelemetryCapabilities = { traces: boolean; metrics: boolean }

export function createTelemetry(capabilities: TelemetryCapabilities) {
  const url = (signal: 'metrics' | 'traces') => new URL(`/apis/core/v1/telemetry/${signal}`, location.origin).href
  const resource = resourceFromAttributes({
    'service.name': 'superagent-web',
    'service.instance.id': instanceId(),
  })
  const traces = capabilities.traces ? new TracerProvider({
    resource,
    spanProcessors: [
      new BatchSpanProcessor({
        exporter: new OTLPTraceExporter({ url: url('traces'), timeoutMillis: 3000, concurrencyLimit: 1 }),
        exportTimeoutMillis: 3000,
        scheduledDelayMillis: 2000,
        maxQueueSize: 128,
        maxExportBatchSize: 32,
      }),
    ],
  }) : undefined
  const metrics = capabilities.metrics ? new MeterProvider({
    resource,
    readers: [
      new PeriodicExportingMetricReader({
        exporter: new OTLPMetricExporter({ url: url('metrics'), timeoutMillis: 3000, concurrencyLimit: 1 }),
        exportTimeoutMillis: 3000,
        exportIntervalMillis: 5000,
      }),
    ],
  }) : undefined
  const meter = metrics?.getMeter('superagent.observer')
  const duration = {
    unit: 's',
    advice: { explicitBucketBoundaries: [0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10] },
  }
  // The browser's BatchSpanProcessor already flushes traces on hide.
  if (metrics) document.addEventListener('visibilitychange', () => {
    if (document.hidden) void metrics.forceFlush().catch(() => undefined)
  })
  return {
    tracer: traces?.getTracer('superagent.observer'),
    propagator: new W3CTraceContextPropagator(),
    httpDuration: meter?.createHistogram('http.client.request.duration', duration),
    viewDuration: meter?.createHistogram('superagent.observer.view.duration', duration),
    liveActive: meter?.createUpDownCounter('superagent.observer.live.active', { unit: '{connection}' }),
    liveEnded: meter?.createCounter('superagent.observer.live.ended', { unit: '{connection}' }),
  }
}
