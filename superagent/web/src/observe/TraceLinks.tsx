import { viewHref } from './observer'

export type TraceAssociation = { traceId: string; phase: string }
export type TraceContext = { issueId?: string; ticketId?: string; returnTo?: string }

export function traceHref(id: string, at = '', span = '', context: TraceContext = {}, state: Record<string, string> = {}) {
  return viewHref('trace', id, { at, span, ...context, ...state })
}

export function TraceLink({ id, at, span, compact, context }: { id: string; at?: string; span?: string; compact?: boolean; context?: TraceContext }) {
  return <a className="trace-link" href={traceHref(id, at, span, context)} aria-label={compact ? '查看 Trace' : `查看 Trace ${id}`}>
    {compact ? 'Trace' : <code>{id}</code>}
  </a>
}

export function TraceLinks({ associations, at, label = true, context }: { associations?: TraceAssociation[]; at?: string; label?: boolean; context?: TraceContext }) {
  const ids = [...new Set(associations?.map(association => association.traceId))]
  return ids.length ? <span className="trace-links">{label && <span>Trace</span>}{ids.map(id => <TraceLink key={id} id={id} at={at} context={context}/>)}</span>
    : <span className="trace-unavailable">无关联 Trace</span>
}
