import { ROOT_CONTEXT, SpanKind, SpanStatusCode, trace, type Context, type Span } from '@opentelemetry/api'
import type { createTelemetry, TelemetryCapabilities } from './telemetry_sdk'

const apiCollections = new Set([
  'session-bindings',
  'internal-events',
  'tickets',
  'messages',
  'outbox',
  'threads',
  'issues',
  'watchdog',
])

function resourceRequest(path: string) {
  const [collection, id, action] = path.split('?', 1)[0].split('/')
  if (path === 'status') return { endpoint: '/status', api: 'status' }
  if (collection === 'board') return { endpoint: '/apis/core/v1/' + path, api: 'board/' + id }
  if (collection === 'performance' || collection === 'traces') {
    return { endpoint: '/apis/core/v1/telemetry/' + path, api: collection }
  }
  const resource = collection === 'messages' ? 'trigger-messages' : collection === 'outbox' ? 'outbox-messages' : collection
  const api = !apiCollections.has(collection) ? undefined : action && id ? `${resource}/${action}` : resource
  return { endpoint: '/apis/core/v1/' + resource + path.slice(collection.length), api }
}

type Outcome = 'ok' | 'error' | 'canceled'
const viewAttribute = 'superagent.observer.view'
const outcomeAttribute = 'superagent.outcome'

let sdk: ReturnType<typeof createTelemetry> | undefined
let activeLiveConnections = 0

export async function startObserverTelemetry() {
  try {
    const response = await fetch('/apis/core/v1/telemetry/capabilities', {
      credentials: 'omit', mode: 'same-origin', redirect: 'error', cache: 'no-store', signal: AbortSignal.timeout(1000),
    })
    if (!response.ok) return
    const capabilities = await response.json() as Partial<TelemetryCapabilities>
    if (typeof capabilities?.traces !== 'boolean' || typeof capabilities?.metrics !== 'boolean' ||
      (!capabilities.traces && !capabilities.metrics)) return
    const { createTelemetry } = await import('./telemetry_sdk')
    sdk = createTelemetry({ traces: capabilities.traces, metrics: capabilities.metrics })
    if (activeLiveConnections > 0) sdk.liveActive?.add(activeLiveConnections)
  } catch {
    return
  }
  const tracer = sdk.tracer
  if (!tracer) return
  const navigation = performance.getEntriesByType('navigation')[0] as PerformanceNavigationTiming | undefined
  if (!navigation) return
  const record = () => {
    const span = tracer.startSpan('observer.document', { startTime: performance.timeOrigin })
    span.end(performance.timeOrigin + (navigation.loadEventEnd || performance.now()))
  }
  if (document.readyState === 'complete') record()
  else window.addEventListener('load', () => window.setTimeout(record, 0), { once: true })
}

function finish(span: Span | undefined, outcome: Outcome) {
  if (!span) return
  span.setAttribute(outcomeAttribute, outcome)
  if (outcome === 'error') span.setStatus({ code: SpanStatusCode.ERROR })
  span.end()
}

export async function measureView<T>(
  view: string,
  signal: AbortSignal,
  load: (parent?: Context) => Promise<T>,
): Promise<T> {
  const telemetry = sdk
  if (!telemetry) return load()
  const start = performance.now()
  const attributes = { [viewAttribute]: view }
  const span = telemetry.tracer?.startSpan('observer.view', { attributes })
  const context = span ? trace.setSpan(ROOT_CONTEXT, span) : ROOT_CONTEXT
  let outcome: Outcome = 'error'
  try {
    const result = await load(context)
    outcome = 'ok'
    return result
  } finally {
    if (signal.aborted) outcome = 'canceled'
    finish(span, outcome)
    telemetry.viewDuration?.record((performance.now() - start) / 1000, { ...attributes, [outcomeAttribute]: outcome }, context)
  }
}

export async function observerRequest<T>(
  path: string,
  signal: AbortSignal,
  consume: (response: Response) => T | Promise<T>,
  parent = ROOT_CONTEXT,
): Promise<T> {
  const { endpoint, api } = resourceRequest(path)
  const options: RequestInit = { method: 'GET', credentials: 'omit', signal, mode: 'same-origin', redirect: 'error' }
  const telemetry = sdk
  if (!telemetry || !api) return consume(await fetch(endpoint, options))

  const start = performance.now()
  const attributes = { 'http.request.method': 'GET', 'superagent.observer.api': api }
  const span = telemetry.tracer?.startSpan('observer.http', { kind: SpanKind.CLIENT, attributes }, parent)
  const context = span ? trace.setSpan(parent, span) : parent
  const headers: Record<string, string> = {}
  if (span) telemetry.propagator.inject(context, headers, {
    set: (carrier, key, value) => { carrier[key] = value },
  })
  let outcome: Outcome = 'error'
  let status: number | undefined
  try {
    const response = await fetch(endpoint, { ...options, headers })
    status = response.status
    span?.setAttribute('http.response.status_code', status)
    const result = await consume(response)
    if (response.ok) outcome = 'ok'
    return result
  } finally {
    if (signal.aborted) outcome = 'canceled'
    finish(span, outcome)
    telemetry.httpDuration?.record((performance.now() - start) / 1000, {
      ...attributes,
      ...status && { 'http.response.status_code': status },
      [outcomeAttribute]: outcome,
    }, context)
  }
}

export function liveConnected() {
  activeLiveConnections++
  sdk?.liveActive?.add(1)
}

export function liveEnded(connected: boolean, outcome: Outcome) {
  if (connected) {
    activeLiveConnections--
    sdk?.liveActive?.add(-1)
  }
  sdk?.liveEnded?.add(1, { [outcomeAttribute]: outcome })
}
