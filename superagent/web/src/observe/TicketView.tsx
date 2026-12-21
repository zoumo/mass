import { useState } from 'react'
import { ChevronRight, Clock3 } from 'lucide-react'
import { Button } from '../components/ui/button'
import { StatusToken } from './WorkItemPresentation'
import { formatTime, eventStatusLabel, stateLabel, type WorkbenchRow } from '../workbench'
import ExecutionProfileFields from './ExecutionProfileFields'
import ObjectWorkspace, { ObjectHeading, ObjectListLink } from './ObjectWorkspace'
import PerspectiveFlow, { type FlowLane, type FlowNode } from './PerspectiveFlow'
import { observerHome, sessionChatHref, usePages, useRecord, viewHref, type ViewProps } from './observer'
import { contextHref, currentPath } from './ObjectContext'
import EventFacts, { eventAction, type EventContent } from './EventFacts'
import StructuredContent from './StructuredContent'
import { TraceLinks, type TraceAssociation } from './TraceLinks'
import './ticket.css'

type Participant = { kind: string; issue_id?: string; ticket_id?: string }

function participantName(actor: Participant) {
  return actor.issue_id || actor.ticket_id || actor.kind
}

type InternalEvent = EventContent & {
  sender: Participant; recipient: Participant
  event_id: string; sessionBindingId?: string; createdAt: string; status?: string; kind: string
  traceAssociations?: TraceAssociation[]
}
type Ticket = WorkbenchRow & { id: string; title: string; issueId: string; createdAt: string }
type SessionBinding = WorkbenchRow & {
  id: string; name?: string; state: string
}

function recordLink(view: string, id: string) {
  return observerHome + '?' + new URLSearchParams({ view, id, mode: 'records' })
}
function sessionLabel(ticket: Ticket, sessionBindingId: string) {
  return sessionBindingId === ticket.currentSessionBindingId ? '当前会话' : '历史会话'
}

function TicketFlow({ ticket, issueTitle, sessionBindings, events }: {
  ticket: Ticket; issueTitle?: string; sessionBindings: SessionBinding[]; events: InternalEvent[]
}) {
  const current: FlowNode = { kind: 'ticket', label: ticket.title || ticket.id }
  const issue: FlowNode = { kind: 'issue', label: issueTitle || ticket.issueId, href: viewHref('issue', ticket.issueId) }
  const lanes: FlowLane[] = [{
    id: ticket.id, nodes: [issue, current, { kind: 'state', label: stateLabel(ticket.status) }],
    edges: ['创建', '当前状态'], detail: <p>创建于 {formatTime(ticket.createdAt)}</p>,
  }]
  const sessionNode = (id: string): FlowNode => ({ kind: 'session', label: sessionLabel(ticket, id), href: recordLink('session-bindings', id) })
  for (const binding of sessionBindings) {
    lanes.push({ id: binding.id, nodes: [current, sessionNode(binding.id)], edges: ['启动'],
      detail: <p>{formatTime(binding.createdAt)} · {stateLabel(binding.state)}</p> })
  }
  for (const event of events) {
    if (event.kind === 'ticket_reply') {
      lanes.push({ id: event.event_id, nodes: [current, {kind:'reply', label:'回复', href:recordLink('internal-events', event.event_id)}, issue],
        edges: ['提交', '通知'], detail: <EventFacts event={event}/> })
    }
  }
  return <PerspectiveFlow title="Ticket 进展流程" lanes={lanes}/>
}

function TicketProperties({ ticket, issue, propertiesOnly }: {
  ticket: Ticket; issue?: WorkbenchRow; propertiesOnly: boolean
}) {
  const { id, issueId } = ticket
  const workspace = ticket.workspace || issue?.workspace
  const updated = ticket.updatedAt || ticket.createdAt
  return <aside className="detail-properties" aria-label="Ticket 属性">
    <section className="panel">
      <h2>属性</h2>
      <dl>
        {propertiesOnly && ticket.status && <><dt>状态</dt><dd><StatusToken compact status={ticket.status}/></dd></>}
        {typeof workspace === 'string' && workspace && <><dt>项目</dt><dd>{workspace}</dd></>}
        {updated && <><dt>最近活动</dt><dd>{formatTime(updated)}</dd></>}
      </dl>
      {ticket.executionProfile && <section aria-labelledby="ticket-profile">
        <h3 id="ticket-profile">执行配置</h3>
        <dl><ExecutionProfileFields profile={ticket.executionProfile}/></dl>
      </section>}
    </section>
    <section className="panel">
      <h2>会话</h2>
      <a href={sessionChatHref('ticket', id)}>打开 Ticket Session →</a>
      <a href={contextHref('sessions', '', { issueId, ticketId: id, group: 'issue' }, currentPath())}>在 Sessions 中查看 →</a>
      {propertiesOnly && ticket.currentSessionBindingId && <a href={recordLink('session-bindings', ticket.currentSessionBindingId)}>查看当前会话 →</a>}
    </section>
    <section className="panel">
      <h2>关联资源</h2>
      {issueId && <dl><dt>父 Issue</dt><dd><a href={viewHref('issue', issueId)}>{issue?.title || issueId}</a></dd></dl>}
      <a href={recordLink('tickets', id)}>查看完整记录 →</a>
      <a href={viewHref('metrics', '', { issueId, ticketId: id, returnTo: currentPath(), metric: 'mcp_rate', groupBy: 'role' })}>查看 Metrics →</a>
      {!!ticket.traceAssociations?.length && <TraceLinks associations={ticket.traceAssociations} at={ticket.createdAt}
        context={{ issueId, ticketId: id, returnTo: currentPath() }}/>}
    </section>
  </aside>
}

function TicketSessions({ ticket, bindings }: { ticket: Ticket; bindings: ReturnType<typeof usePages<SessionBinding>> }) {
  const current = ticket.currentSessionBindingId
  const rows = new Map(bindings.data?.map(binding => [binding.id, binding]))
  const ordered = [...rows.keys()].filter(id => id !== current)
  if (current) ordered.unshift(current)
  if (!ordered.length && !bindings.error && !bindings.next) {
    return bindings.loading ? <p role="status">正在读取会话…</p> : null
  }
  return <section className="panel ticket-sessions" aria-label="执行会话">
    <header className="panel-heading"><h2>执行会话</h2></header>
    {bindings.error && <p role="alert" className="read-error">会话记录读取失败 · {bindings.error}{bindings.data && ' · 快照已过时'}</p>}
    <ul>{ordered.map(id => {
      const binding = rows.get(id)
      const live = ticket.ticketSession?.sessionBindingId === id && id === current ? ticket.ticketSession.state : undefined
      const bindingState = binding?.state && binding.state !== 'unknown' ? '绑定' + stateLabel(binding.state) : ''
      const state = live && live !== 'unknown' ? stateLabel(live) : bindingState
      return <li key={id}>
        <a href={recordLink('session-bindings', id)}>
          <strong>查看{sessionLabel(ticket, id)}</strong>
          <code title={id}>{binding?.name || id}</code>
          {state && <span>{state}</span>}
          {binding?.createdAt && <time dateTime={binding.createdAt}>{formatTime(binding.createdAt)}</time>}
          <ChevronRight size={15}/>
        </a>
      </li>
    })}</ul>
    {bindings.next && <Button className="load-more" variant="ghost" onClick={bindings.more} disabled={bindings.loading}>加载更早会话</Button>}
  </section>
}

function TicketDetail({ id, scope, propertiesOnly }: { id: string; scope: string; propertiesOnly: boolean }) {
  const record = useRecord<Ticket>('tickets/' + encodeURIComponent(id) + '?trace=true')
  const ticket = record.data
  const issue = useRecord<WorkbenchRow>(ticket?.issueId ? 'issues/' + encodeURIComponent(ticket.issueId) : '')
  const params = new URLSearchParams({ ticketId: id, order: 'newest', limit: '20', trace: 'true' })
  const sessionBindings = usePages<SessionBinding>(propertiesOnly ? '' : 'session-bindings?' + params + '&preview=true')
  const internalEvents = usePages<InternalEvent>(propertiesOnly ? '' : 'internal-events?' + params)
  const [expanded, setExpanded] = useState('')
  if (!ticket) return <>
    {!propertiesOnly && <ObjectListLink view="ticket" scope={scope}/>}
    <p className="panel empty" role={record.error ? 'alert' : 'status'}>{record.error || '正在读取 Ticket…'}</p>
  </>
  const error = record.error && <p role="alert" className="read-error">{record.error} · 快照已过时</p>
  const parentError = issue.error && <p role="alert" className="read-error">父 Issue · {issue.error}{issue.data && ' · 快照已过时'}</p>
  const properties = <TicketProperties ticket={ticket} issue={issue.data} propertiesOnly={propertiesOnly}/>
  if (propertiesOnly) return <div className="object-properties-page">{error}{parentError}{properties}</div>
  const events = internalEvents.data || []
  const latest = events[0]
  return <article aria-label="当前 Ticket" className="ticket-detail">
    <div className="detail-main">
    {error}
    {parentError}
    <section className="panel ticket-overview">
      <ObjectHeading view="ticket" id={id} status={ticket.status} scope={scope}/>
      <h2>{ticket.title || id}</h2>
      {ticket.statusContent && <StructuredContent content={ticket.statusContent}/>}
      {latest && <div className="ticket-latest"><Clock3 size={15}/><span>最近进展</span>
        <strong>{eventAction(latest.kind, latest.sender.kind)}</strong><time dateTime={latest.createdAt}>{formatTime(latest.createdAt)}</time></div>}
    </section>
    <TicketSessions ticket={ticket} bindings={sessionBindings}/>
    <TicketFlow events={events} ticket={ticket} issueTitle={issue.data?.title} sessionBindings={sessionBindings.data || []}/>
    {(events.length > 0 || internalEvents.next || internalEvents.error || !internalEvents.data) && <section className="panel" aria-label="进展记录">
      <div className="panel-heading"><h2>进展记录</h2></div>
      {!internalEvents.data && !internalEvents.error && <p className="empty" role="status">正在读取进展…</p>}
      <ol className="ticket-events">{events.map(e => <li key={e.event_id}>
        <time dateTime={e.createdAt} title={e.createdAt}>{formatTime(e.createdAt)}</time>
        <button type="button" aria-expanded={expanded === e.event_id} onClick={() => setExpanded(expanded === e.event_id ? '' : e.event_id)}>
          {eventAction(e.kind, e.sender.kind)}<ChevronRight size={15}/></button>
        {expanded === e.event_id && <div className="ticket-event-detail">
          <p>{participantName(e.sender)} → {participantName(e.recipient)}</p>
          {e.status && <p>{eventStatusLabel(e.status)}</p>}
          <EventFacts event={e}/>
          {e.sessionBindingId && <a href={recordLink('session-bindings',e.sessionBindingId)}>查看关联会话</a>}
          <a href={recordLink('internal-events', e.event_id)}>查看事件</a>
        </div>}
        {!!e.traceAssociations?.length && <div><TraceLinks associations={e.traceAssociations} at={e.createdAt} context={{ issueId: ticket.issueId, ticketId: id, returnTo: currentPath() }}/></div>}
      </li>)}</ol>
      {internalEvents.error && <p role="alert" className="read-error">指令投递记录读取失败 · {internalEvents.error}{internalEvents.data && ' · 快照已过时'}</p>}
      {internalEvents.next && <Button variant="ghost" onClick={internalEvents.more} disabled={internalEvents.loading}>加载更早事件</Button>}
    </section>}
    </div>
    {properties}
  </article>
}
export default function TicketView({ query }: ViewProps) {
  return <ObjectWorkspace view="ticket" query={query}>{(id, propertiesOnly) => <TicketDetail key={id + '/' + propertiesOnly} id={id} scope={query.get('issueId') || ''} propertiesOnly={propertiesOnly}/>}</ObjectWorkspace>
}
