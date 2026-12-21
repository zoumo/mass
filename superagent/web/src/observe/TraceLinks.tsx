import { useState } from 'react'
import { Check, Copy, CircleAlert } from 'lucide-react'
import { viewHref } from './observer'
import WorkbenchLink from './WorkbenchLink'

export type TraceAssociation = { traceId: string; phase: string }
export type TraceContext = { issueId?: string; ticketId?: string; returnTo?: string }

export function traceHref(id: string, at = '', span = '', context: TraceContext = {}, state: Record<string, string> = {}) {
  return viewHref('trace', id, { at, span, ...context, ...state })
}

function TraceCopy({ id }: { id: string }) {
  const [result, setResult] = useState('')
  const Icon = result === '已复制' ? Check : result === '复制失败' ? CircleAlert : Copy
  async function copy() {
    try {
      await navigator.clipboard.writeText(id)
      setResult('已复制')
    } catch {
      setResult('复制失败')
    }
  }
  return <button className="trace-copy" type="button" onClick={copy} onBlur={() => setResult('')} title={result || '复制 Trace ID'}>
    <Icon size={14} aria-hidden="true"/>
    <span className="sr-only" aria-live="polite">{result || '复制 Trace ID'}</span>
  </button>
}

export function TraceResource({ record, context }: {
  record?: { traceAssociations?: TraceAssociation[]; createdAt?: string }
  context: TraceContext
}) {
  const id = record?.traceAssociations?.find(trace => trace.phase === 'creation')?.traceId
  if (!id) return null
  const source = context.ticketId ? 'Ticket 创建' : 'Issue 当前 Session 创建'
  return <div className="trace-resource">
    <WorkbenchLink kind="trace" variant="resource" href={traceHref(id, record?.createdAt, '', context)}
      label={`查看 Trace ${id}（${source}）`} title={`${source} · ${id}`}>Trace</WorkbenchLink>
    <TraceCopy key={id} id={id}/>
  </div>
}

export function TraceLink({ id, at, span, context }: { id: string; at?: string; span?: string; context?: TraceContext }) {
  const [expanded, setExpanded] = useState(false)
  const short = id.length > 12 ? id.slice(0, 6) + '…' + id.slice(-4) : id
  return <span className="trace-reference" onBlur={event => {
    if (!event.currentTarget.contains(event.relatedTarget)) setExpanded(false)
  }}>
    <a className="trace-link" href={traceHref(id, at, span, context)} aria-label={`查看 Trace ${id}`} title={id}
      onFocus={event => setExpanded(event.currentTarget.matches(':focus-visible'))}>
      <code>{expanded ? id : short}</code>
    </a>
    <TraceCopy id={id}/>
  </span>
}

export function TraceLinks({ associations, at, label = true, context }: { associations?: TraceAssociation[]; at?: string; label?: boolean; context?: TraceContext }) {
  const ids = [...new Set(associations?.map(association => association.traceId))]
  return ids.length ? <span className="trace-links">{label && <span>Trace</span>}{ids.map(id => <TraceLink key={id} id={id} at={at} context={context}/>)}</span>
    : <span className="trace-unavailable">无关联 Trace</span>
}
