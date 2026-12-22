import WorkbenchLink from './WorkbenchLink'
import PaneResizer from './PaneResizer'
import { useLayoutEffect, useMemo, useRef, useState, type FormEvent } from 'react'
import { ChevronDown, ChevronRight, Search } from 'lucide-react'
import { Button } from '../components/ui/button'
import { formatTime } from '../workbench'
import CopyLink from './CopyLink'
import { contextFromRecord, currentPath, recordViewHref, type ContextRecord } from './ObjectContext'
import { traceHref, type TraceContext } from './TraceLinks'
import { navigate, perspectiveFromPath, useRecord, useRefresh, viewHref, type ViewProps } from './observer'
import { elapsed } from './metricFormat'
import './observability.css'

function replaceTraceLocation(href: string) {
  history.replaceState({ ...history.state }, '', href)
  window.dispatchEvent(new PopStateEvent('popstate'))
}

type Span = {
  id: string; parentId?: string; name: string; service: string; offsetUs: number; durationUs: number; status: number
  role?: string; tool?: string; action?: string; outcome?: string; callerId?: string; eventId?: string
}
type Trace = { traceId: string; startedAt: string; spans: Span[]; truncated: boolean }
const zoomLevels = [1, 2, 4, 8, 16, 32] as const

function spanTree(spans: Span[], collapsed: Set<string>) {
  const ids = new Set(spans.map(span => span.id))
  const children = new Map<string, Span[]>()
  const roots: Span[] = []
  for (const span of spans) {
    if (!span.parentId || !ids.has(span.parentId) || span.parentId === span.id) roots.push(span)
    else children.set(span.parentId, [...children.get(span.parentId) || [], span])
  }
  const visited = new Set<string>()
  const rows: { span: Span; depth: number; hasChildren: boolean }[] = []
  function visit(span: Span, depth: number, visible: boolean) {
    if (visited.has(span.id)) return
    visited.add(span.id)
    const branches = children.get(span.id) || []
    if (visible) rows.push({ span, depth, hasChildren: branches.length > 0 })
    for (const child of branches) visit(child, depth + 1, visible && !collapsed.has(span.id))
  }
  for (const root of roots) visit(root, 0, true)
  for (const span of spans) visit(span, 0, true)
  return rows
}

function parseZoom(raw: string | null) {
  const value = Number(raw)
  return zoomLevels.includes(value as typeof zoomLevels[number]) ? value : 1
}

function parseCollapsed(raw: string | null) {
  return new Set((raw || '').split(',').map(value => value.trim()).filter(Boolean))
}

export default function TraceView({ query }: ViewProps) {
  const traceId = query.get('id') || ''
  const anchor = query.get('at') || ''
  const selected = query.get('span') || ''
  const collapsed = query.get('collapsed')
  const context: TraceContext = {
    issueId: query.get('issueId') || undefined,
    ticketId: query.get('ticketId') || undefined,
    returnTo: query.get('returnTo') || undefined,
  }
  const state = {
    toolsOnly: query.get('tools') === '1',
    zoom: parseZoom(query.get('zoom')),
    collapsed: useMemo(() => parseCollapsed(collapsed), [collapsed]),
  }
  return <TraceWorkspace
    key={`${traceId}/${anchor}`}
    traceId={traceId}
    anchor={anchor}
    selected={selected}
    context={context}
    state={state}
  />
}

function TraceWorkspace({
  traceId,
  anchor,
  selected,
  context,
  state,
}: {
  traceId: string
  anchor: string
  selected: string
  context: TraceContext
  state: { toolsOnly: boolean; zoom: number; collapsed: Set<string> }
}) {
  const [draft, setDraft] = useState(traceId)
  const valid = /^[a-f0-9]{32}$/.test(traceId) && !/^0+$/.test(traceId)
  const parameters = anchor ? '?' + new URLSearchParams({ at: anchor }) : ''
  const record = useRecord<Trace>(valid ? 'traces/' + traceId + parameters : '')
  const { online } = useRefresh()
  const submit = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    const nextId = draft.trim().toLowerCase()
    navigate(traceHref(nextId, '', '', nextId === traceId ? context : undefined))
  }
  return <div className="observability">
    <form className="panel observable-query" onSubmit={submit}>
      <label>Trace ID<input value={draft} onChange={event => setDraft(event.target.value)} required pattern="[a-fA-F0-9]{32}" spellCheck={false} autoCapitalize="none"/></label>
      <Button type="submit"><Search/>查询 Trace</Button>
      {traceId && <CopyLink href={traceHref(traceId, anchor, selected, context, {
        tools: state.toolsOnly ? '1' : '', zoom: state.zoom === 1 ? '' : String(state.zoom), collapsed: [...state.collapsed].join(','),
      })}/>}
    </form>
    {!traceId && <p className="empty">输入 Trace ID，或从事件打开 Trace。</p>}
    {traceId && !valid && <p className="read-error" role="alert">Trace ID 须为 32 位十六进制字符。</p>}
    {valid && online && record.loading && !record.data && <p className="empty" role="status">正在读取 Trace…</p>}
    {record.error && <p className="read-error" role="alert">{record.error.includes('404')
      ? '查询范围内暂无 Span。Trace 可能仍在写入，或已超过保留期。'
      : record.error.includes('409') ? 'Core 尚未配置 Trace 查询来源。' : record.error}</p>}
    {record.data && <Waterfall trace={record.data} selected={selected} anchor={anchor} context={context} state={state}/>}
  </div>
}

export function sourceObjectHref(view: 'issue' | 'ticket', id: string, returnTo?: string, issueId = '') {
  const source = returnTo && URL.parse(returnTo, location.origin)
  if (source && source.origin === location.origin && source.searchParams.get('id') === id) {
    if (perspectiveFromPath(source.pathname) === view) {
      return source.pathname + source.search + source.hash
    }
  }
  return viewHref(view, id, { issueId })
}

function TraceSource({ context }: { context: TraceContext }) {
  if (!context.issueId && !context.ticketId) return <span className="trace-source-empty">未记录来源对象</span>
  return <span className="trace-source-links">
    {context.issueId && <WorkbenchLink kind="issue" variant="object" href={sourceObjectHref('issue', context.issueId, context.returnTo)}>Issue · {context.issueId}</WorkbenchLink>}
    {context.ticketId && <WorkbenchLink kind="ticket" variant="object" href={sourceObjectHref('ticket', context.ticketId, context.returnTo, context.issueId)}>Ticket · {context.ticketId}</WorkbenchLink>}
  </span>
}

function traceStatus(spans: Span[]) {
  if (spans.some(span => span.status === 2)) return '失败'
  if (spans.some(span => span.status === 1)) return '成功'
  return '未记录'
}

function Waterfall({
  trace,
  selected,
  anchor,
  context,
  state,
}: {
  trace: Trace
  selected: string
  anchor: string
  context: TraceContext
  state: { toolsOnly: boolean; zoom: number; collapsed: Set<string> }
}) {
  const byID = new Map(trace.spans.map(span => [span.id, span]))
  const { toolsOnly, collapsed, zoom } = state
  const viewport = useRef<HTMLDivElement>(null)
  const span = byID.get(selected) || trace.spans[0]
  if (!span) return <p className="panel empty">当前 Trace 没有 Span。</p>
  const full = Math.max(1, ...trace.spans.map(item => item.offsetUs + item.durationUs))
  const width = full / zoom
  const start = Math.max(0, Math.min(full - width, span.offsetUs - width / 4))
  const end = start + width
  const rows = toolsOnly
    ? trace.spans.filter(item => item.tool).map(item => ({ span: item, depth: 0, hasChildren: false }))
    : spanTree(trace.spans, collapsed)
  const eventRecord = useRecord<ContextRecord>(span.eventId ? 'internal-events/' + encodeURIComponent(span.eventId) + '?trace=true' : '')
  const eventContext = eventRecord.data ? contextFromRecord(eventRecord.data) : {}
  const source = {
    ...eventContext,
    ...context,
    issueId: context.issueId || eventContext.issueId,
    ticketId: context.ticketId || eventContext.ticketId,
    messageId: eventContext.messageId,
  }
  const stateLink = (next: { span?: string; tools?: boolean; zoom?: number; collapsed?: Set<string> }) => traceHref(
    trace.traceId,
    anchor,
    next.span ?? selected,
    context,
    {
      tools: (next.tools ?? toolsOnly) ? '1' : '',
      zoom: (next.zoom ?? zoom) === 1 ? '' : String(next.zoom ?? zoom),
      collapsed: [...(next.collapsed ?? collapsed)].join(','),
    },
  )
  const selectSpan = (id: string) => replaceTraceLocation(stateLink({ span: id }))
  useLayoutEffect(() => {
    const container = viewport.current
    const row = container?.querySelector<HTMLElement>('[data-selected=true]')
    if (!container || !row) return
    if (row.offsetTop < container.scrollTop) container.scrollTop = row.offsetTop
    if (row.offsetTop + row.offsetHeight > container.scrollTop + container.clientHeight) {
      container.scrollTop = row.offsetTop + row.offsetHeight - container.clientHeight
    }
  }, [span.id, toolsOnly, collapsed])
  function selectParent() {
    if (!span.parentId || !byID.has(span.parentId)) return
    replaceTraceLocation(stateLink({ span: span.parentId, tools: false, collapsed: new Set() }))
  }
  return <>
    <section className="panel trace-overview" aria-label="Trace 概览">
      <div className="trace-overview-heading"><div><span className="trace-kicker">Trace</span><code>{trace.traceId}</code></div><CopyLink href={stateLink({})}/></div>
      <dl className="trace-overview-facts">
        <div><dt>来源 Issue/Ticket</dt><dd><TraceSource context={source}/></dd></div>
        <div><dt>Trace ID</dt><dd><code>{trace.traceId}</code></dd></div>
        <div><dt>耗时</dt><dd>{elapsed(full * 1000)}</dd></div>
        <div><dt>Span 数量</dt><dd>{trace.spans.length}</dd></div>
        <div><dt>状态</dt><dd data-status={traceStatus(trace.spans)}>{traceStatus(trace.spans)}</dd></div>
      </dl>
      <small>开始时间 · {formatTime(trace.startedAt)} · 数据来源 Core Trace 查询</small>
    </section>
    <div className="panel waterfall-summary">
      <div><strong>{trace.spans.length} spans</strong><span>时间跨度 {elapsed(full * 1000)} · {formatTime(trace.startedAt)}</span></div>
      <fieldset><legend className="sr-only">Span 筛选</legend>
        <Button variant={toolsOnly ? 'ghost' : 'outline'} size="sm" aria-pressed={!toolsOnly} onClick={() => {
          replaceTraceLocation(stateLink({ tools: false }))
        }}>全部 Span</Button>
        <Button variant={toolsOnly ? 'outline' : 'ghost'} size="sm" aria-pressed={toolsOnly} onClick={() => {
          replaceTraceLocation(stateLink({ tools: true }))
        }}>MCP 工具</Button>
      </fieldset>
      <label>时间轴缩放<select value={zoom} onChange={event => {
        replaceTraceLocation(stateLink({ zoom: Number(event.target.value) }))
      }}>
        {zoomLevels.map(factor => <option key={factor} value={factor}>{factor}×</option>)}
      </select></label>
    </div>
    {trace.truncated && <p className="read-error" role="status">查询只返回了部分 Span。</p>}
    <div className="waterfall-layout">
      <section className="panel waterfall" aria-label="Trace 瀑布图">
        <div className="waterfall-axis"><strong>操作</strong><div>{[0, .25, .5, .75, 1].map(tick => <span key={tick}>{elapsed((start + width * tick) * 1000)}</span>)}</div></div>
        <div className="waterfall-rows" ref={viewport}>
          {rows.length === 0 && <p className="empty">此 Trace 没有 MCP 工具 Span。</p>}
          {rows.map(({ span: row, depth, hasChildren }) => {
            const left = Math.max(start, row.offsetUs)
            const right = Math.min(end, row.offsetUs + row.durationUs)
            return <div className="waterfall-row" key={row.id} data-selected={row.id === span.id}>
              <div className="waterfall-operation" style={{ paddingInlineStart: 8 + Math.min(depth, 12) * 12 }}>
                {hasChildren ? <button type="button" className="span-expand" aria-expanded={!collapsed.has(row.id)} aria-label={`${collapsed.has(row.id) ? '展开' : '折叠'} ${row.name}`} onClick={() => {
                  const next = new Set(collapsed)
                  if (next.has(row.id)) next.delete(row.id)
                  else next.add(row.id)
                  replaceTraceLocation(stateLink({ collapsed: next }))
                }}>{collapsed.has(row.id) ? <ChevronRight size={13}/> : <ChevronDown size={13}/>}</button> : <span className="span-indent"/>}
                <button className="span-name" type="button" aria-pressed={row.id === span.id} onClick={() => selectSpan(row.id)} title={row.name}>
                  <strong>{row.tool || row.name}{row.action && ` · ${row.action}`}</strong><small>{row.role || row.service}</small>
                </button>
              </div>
              <button className="waterfall-timing" type="button" tabIndex={-1} onClick={() => selectSpan(row.id)} aria-label={elapsed(row.durationUs * 1000)} title={elapsed(row.durationUs * 1000)}>
                {right >= left && <span data-role={row.role} data-error={row.status === 2} style={{ left: `${100 * (left - start) / width}%`, width: `${100 * (right - left) / width}%` }}/>}
              </button>
            </div>
          })}
        </div>
      </section>
      <PaneResizer pane="span-details" label="调整 Span 面板宽度" side="right" min={220} initial={300} max={420}/>
      <aside className="panel span-details" aria-label="Span 详情">
        <header><h2>Span 详情</h2><CopyLink href={stateLink({ span: span.id })}/></header>
        <strong>{span.name}</strong>
        <dl>{Object.entries({ 'Span ID': span.id, '服务': span.service, '开始偏移': elapsed(span.offsetUs * 1000), '耗时': elapsed(span.durationUs * 1000), '角色': span.role, '调用方': span.callerId, '工具': span.tool, '动作': span.action, '结果': span.outcome || (span.status === 2 ? '错误' : undefined), '事件 ID': span.eventId }).map(([label, value]) => value && <div key={label}><dt>{label}</dt><dd>{value}</dd></div>)}</dl>
        <div className="span-evidence">
          {span.eventId && <WorkbenchLink kind="event" label="查看 Internal Event" href={recordViewHref('internal-events', span.eventId, { mode: 'records', trace: 'true', issueId: source.issueId || '', ticketId: source.ticketId || '', returnTo: currentPath() })}>Internal Event</WorkbenchLink>}
          {source.messageId && <WorkbenchLink kind="message" label="查看 Message" href={viewHref('message', source.messageId, { returnTo: currentPath() })}>Message</WorkbenchLink>}
        </div>
        {eventRecord.error && <p className="trace-unavailable">事件上下文读取失败 · {eventRecord.error}</p>}
        {span.parentId && byID.has(span.parentId) && <Button variant="outline" size="sm" onClick={selectParent}>跳转父 Span</Button>}
        {span.parentId && !byID.has(span.parentId) && <p className="trace-unavailable">当前 Trace 查询未返回父 Span。</p>}
      </aside>
    </div>
  </>
}
