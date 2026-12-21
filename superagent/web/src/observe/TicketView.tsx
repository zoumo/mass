import CopyLink from './CopyLink'
import { useState } from 'react'
import { ChevronRight, Clock3 } from 'lucide-react'
import { Button } from '../components/ui/button'
import { StatusToken, TypeLabel } from './WorkItemPresentation'
import { formatTime, eventStatusLabel, stateLabel, type WorkbenchRow } from '../workbench'
import ExecutionProfileFields from './ExecutionProfileFields'
import ObjectWorkspace from './ObjectWorkspace'
import PerspectiveFlow, { type FlowLane, type FlowNode } from './PerspectiveFlow'
import { observerHome, sessionChatHref, usePages, useRecord, viewHref, type ViewProps } from './observer'
import { contextHref, currentPath } from './ObjectContext'
import { ObjectAvatar } from './ConversationCard'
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
  id: string; state: string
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

function TicketProperties({ id, ticket, issue }: { id: string; ticket: Ticket; issue?: WorkbenchRow }) {
  const workspace = ticket.workspace || issue?.workspace
  const updated = ticket.updatedAt || ticket.createdAt
  return <aside className="panel detail-properties" aria-label="Ticket 属性">
    <h2>属性与观测</h2>
    <dl>
      {ticket.status && <><dt>状态</dt><dd><StatusToken compact status={ticket.status}/></dd></>}
      {ticket.issueId && <><dt>父 Issue</dt><dd>{issue?.title || ticket.issueId}</dd></>}
      {typeof workspace === 'string' && workspace && <><dt>项目</dt><dd>{workspace}</dd></>}
      {updated && <><dt>最近活动</dt><dd>{formatTime(updated)}</dd></>}
    </dl>
    <div className="detail-property-links">
      <a href={sessionChatHref('ticket', id)}>打开 Ticket Session →</a>
      {ticket.issueId && <a href={contextHref('sessions', '', { issueId: ticket.issueId, ticketId: id, group: 'issue' }, currentPath())}>在 Sessions 中查看 →</a>}
      <a href={viewHref('metrics', '', { issueId: ticket.issueId, ticketId: id, returnTo: currentPath(), metric: 'mcp_rate', groupBy: 'role' })}>查看 Metrics →</a>
      {ticket.currentSessionBindingId && <a href={recordLink('session-bindings', ticket.currentSessionBindingId)}>执行日志 →</a>}
    </div>
  </aside>
}

function TicketDetail({ id, scope, propertiesOnly }: { id: string; scope: string; propertiesOnly: boolean }) {
  const record = useRecord<Ticket>('tickets/' + encodeURIComponent(id) + '?trace=true')
  const ticket = record.data
  const issue = useRecord<WorkbenchRow>(ticket?.issueId ? 'issues/' + encodeURIComponent(ticket.issueId) : '')
  const params = new URLSearchParams({ ticketId: id, order: 'newest', limit: '20', trace: 'true' })
  const sessionBindings = usePages<SessionBinding>(propertiesOnly ? '' : 'session-bindings?' + params + '&preview=true')
  const internalEvents = usePages<InternalEvent>(propertiesOnly ? '' : 'internal-events?' + params)
  const [expanded, setExpanded] = useState('')
  if (!ticket) return <p className="panel empty" role={record.error ? 'alert' : 'status'}>{record.error || '正在读取 Ticket…'}</p>
  const error = record.error && <p role="alert" className="read-error">{record.error} · 快照已过时</p>
  const properties = <TicketProperties id={id} ticket={ticket} issue={issue.data}/>
  if (propertiesOnly) return <div className="object-properties-page">
    {error}
    {issue.error && <p role="alert" className="read-error">父 Issue · {issue.error}{issue.data && ' · 快照已过时'}</p>}
    {properties}
  </div>
  const events = internalEvents.data || []
  const latest = events[0]
  return <article aria-label="当前 Ticket" className="ticket-detail">
    <div className="detail-main">
    <div className="detail-page-breadcrumb"><a href={viewHref('board')}>看板</a><span>/</span><span>Ticket</span><span>/</span><strong>{id}</strong></div>
    {error}
    <section className="panel ticket-overview">
      <div className="source-line"><ObjectAvatar kind="ticket" label="Ticket" href={sessionChatHref('ticket', id)} title="与当前 Ticket Session 对话"/>
        <TypeLabel kind="ticket"/><StatusToken compact status={ticket.status}/>
        <a href={viewHref('issue', ticket.issueId)}>{issue.data?.title || ticket.issueId}<ChevronRight size={14}/></a></div>
      <div className="observable-actions"><CopyLink href={viewHref('ticket',id,{issueId:scope})}/></div>
      <h2>{ticket.title}</h2>
      {ticket.statusContent && <StructuredContent content={ticket.statusContent}/>}
      <div className="ticket-links">
        <a className="mobile-properties-link" href={viewHref('ticket', id, { issueId: ticket.issueId || scope, panel: 'properties', returnTo: currentPath() })}>查看属性与观测 →</a>
        {ticket.currentSessionBindingId && <>
        <a href={recordLink('session-bindings', ticket.currentSessionBindingId)}>查看当前会话 →</a>
        {ticket.ticketSession && <span>{stateLabel(ticket.ticketSession.state)}</span>}
        </>}
      </div>
      {latest && <div className="ticket-latest"><Clock3 size={15}/><span>最近进展</span>
        <strong>{eventAction(latest.kind, latest.sender.kind)}</strong><time dateTime={latest.createdAt}>{formatTime(latest.createdAt)}</time></div>}
    </section>
    {ticket.executionProfile && <section className="panel ticket-profile" aria-labelledby="ticket-profile">
      <div className="panel-heading"><h2 id="ticket-profile">执行配置</h2></div>
      <dl><ExecutionProfileFields profile={ticket.executionProfile}/></dl>
    </section>}
    <TicketFlow events={events} ticket={ticket} issueTitle={issue.data?.title} sessionBindings={sessionBindings.data || []}/>
    <section className="panel"><div className="panel-heading"><h2>进展记录</h2></div>
      {sessionBindings.error && <p role="alert" className="read-error">会话记录读取失败 · {sessionBindings.error}</p>}
      {!sessionBindings.data && !sessionBindings.error && <p className="empty">正在读取进展…</p>}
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
        <div><TraceLinks associations={e.traceAssociations} at={e.createdAt} context={{ issueId: ticket.issueId, ticketId: id, returnTo: currentPath() }}/></div>
      </li>)}</ol>
      {internalEvents.error && <p role="alert" className="read-error">指令投递记录读取失败 · {internalEvents.error}</p>}
      {internalEvents.next && <Button variant="ghost" onClick={internalEvents.more} disabled={internalEvents.loading}>加载更早事件</Button>}
      {sessionBindings.next && <Button variant="ghost" onClick={sessionBindings.more} disabled={sessionBindings.loading}>加载更早会话</Button>}
    </section>
    <section className="panel ticket-sources">
      <div className="ticket-links"><a href={recordLink('tickets', ticket.id)}>查看完整记录</a></div>
    </section>
    </div>
    {properties}
  </article>
}
export default function TicketView({ query }: ViewProps) {
  return <ObjectWorkspace view="ticket" query={query}>{(id, propertiesOnly) => <TicketDetail key={id + '/' + propertiesOnly} id={id} scope={query.get('issueId') || ''} propertiesOnly={propertiesOnly}/>}</ObjectWorkspace>
}
