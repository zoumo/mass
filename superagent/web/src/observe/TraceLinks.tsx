import { useState } from 'react'
import { Check, Copy, CircleAlert } from 'lucide-react'
import { viewHref } from './observer'

export type TraceAssociation = { traceId: string; phase: string }
export type TraceContext = { issueId?: string; ticketId?: string; returnTo?: string }

export function traceHref(id: string, at = '', span = '', context: TraceContext = {}, state: Record<string, string> = {}) {
  return viewHref('trace', id, { at, span, ...context, ...state })
}

export function TraceLink({ id, at, span, context }: { id: string; at?: string; span?: string; context?: TraceContext }) {
  const [result, setResult] = useState('')
  const Icon = result === '已复制' ? Check : result === '复制失败' ? CircleAlert : Copy
  const short = id.length > 12 ? id.slice(0, 6) + '…' + id.slice(-4) : id
  async function copy() {
    try {
      await navigator.clipboard.writeText(id)
      setResult('已复制')
    } catch {
      setResult('复制失败')
    }
  }
  return <span className="trace-reference">
    <a className="trace-link" href={traceHref(id, at, span, context)} aria-label={`查看 Trace ${id}`} title={id}>
      <code>{short}</code>
    </a>
    <button className="trace-copy" type="button" onClick={copy} onBlur={() => setResult('')} title={result || '复制 Trace ID'}>
      <Icon size={14} aria-hidden="true"/>
      <span className="sr-only" aria-live="polite">{result || '复制 Trace ID'}</span>
    </button>
  </span>
}

export function TraceLinks({ associations, at, label = true, context }: { associations?: TraceAssociation[]; at?: string; label?: boolean; context?: TraceContext }) {
  const ids = [...new Set(associations?.map(association => association.traceId))]
  return ids.length ? <span className="trace-links">{label && <span>Trace</span>}{ids.map(id => <TraceLink key={id} id={id} at={at} context={context}/>)}</span>
    : <span className="trace-unavailable">无关联 Trace</span>
}
