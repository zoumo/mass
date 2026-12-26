import WorkbenchLink from './WorkbenchLink'
import { useState } from 'react'
import { ChevronRight } from 'lucide-react'
import { Button } from '../components/ui/button'
import { formatTime, eventStatusLabel, stateLabel, type BindingConfiguration, type WorkbenchRow } from '../workbench'
import ObjectWorkspace, { ObjectDetail, SessionAction, WorkItemRowLink } from './ObjectWorkspace'
import PerspectiveFlow, { type FlowLane, type FlowNode } from './PerspectiveFlow'
import { useFlowPages, useRecord, viewHref, type ViewProps } from './observer'
import { currentPath, recordViewHref } from './ObjectContext'
import EventFacts, { boardAction, eventAction, type EventContent } from './EventFacts'
import { TraceLinks, TraceResource, type TraceAssociation } from './TraceLinks'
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
type SessionBinding = WorkbenchRow & BindingConfiguration & {
  id: string; state: string
  stop?: { status: string }
  archive?: { requireStopped?: boolean; lastError?: string }
  lastError?: string
}

function recordLink(view: string, id: string) {
  return recordViewHref(view, id, { mode: 'records' })
}
function sessionLabel(ticket: Ticket, sessionBindingId: string) {
  return sessionBindingId === ticket.currentSessionBindingId ? '当前会话' : '历史会话'
}

function orderedBindings(ticket: Ticket, bindings: SessionBinding[] = []) {
  const rows = new Map<string, SessionBinding | undefined>()
  if (ticket.currentSessionBindingId) rows.set(ticket.currentSessionBindingId, undefined)
  for (const binding of bindings) rows.set(binding.id, binding)
  return rows
}

function TicketFlow({ ticket, issueTitle, sessionBindings, binding: currentBinding, events }: {
  ticket: Ticket; issueTitle?: string; sessionBindings: ReturnType<typeof useFlowPages<SessionBinding>>
  binding?: SessionBinding; events: ReturnType<typeof useFlowPages<InternalEvent>>
}) {
  const sessions = sessionBindings.flow
  const progress = events.flow
  const current: FlowNode = { kind: 'ticket', label: ticket.title || ticket.id }
  const issue: FlowNode = { kind: 'issue', label: issueTitle || ticket.issueId, href: viewHref('issue', ticket.issueId) }
  const lanes: FlowLane[] = [{
    id: ticket.id, identity: 'ticket/' + ticket.id, nodes: [issue, current, { kind: 'state', label: stateLabel(ticket.status) }],
    edges: ['创建', '当前状态'], detail: <p>创建于 {formatTime(ticket.createdAt)}</p>,
  }]
  const sessionNode = (id: string): FlowNode => ({ kind: 'session', label: sessionLabel(ticket, id), href: recordLink('session-bindings', id) })
  for (const [id, row] of orderedBindings(ticket, sessions.data)) {
    const binding = currentBinding?.id === id ? currentBinding : row
    const unassigned = binding?.state === 'unassigned'
    const node = sessionNode(id)
    lanes.push({ id, identity: 'session/' + id, nodes: [current, unassigned ? { ...node, label: '待派发绑定' } : node],
      edges: [unassigned ? '安排执行' : '启动'],
      detail: binding && <p>{formatTime(binding.createdAt)} · {stateLabel(binding.state)}</p> })
  }
  for (const event of progress.data || []) {
    if (event.kind === 'ticket_reply') {
      lanes.push({ id: event.event_id, identity: 'reply/' + event.event_id, nodes: [current, {kind:'reply', label:'回复', href:recordLink('internal-events', event.event_id)}, issue],
        edges: ['提交', '通知'], detail: <EventFacts event={event}/> })
    }
  }
  const source = sessions.next && !(progress.next && progress.error) ? sessions : progress
  return <PerspectiveFlow title="Ticket 进展流程" lanes={lanes} scope={ticket.id}
    pinned={ticket.currentSessionBindingId ? 2 : 1}
    source={{ ...source, path: sessions.path + '/' + progress.path, loading: sessions.loading || progress.loading || sessions.snapshot !== progress.snapshot }}/>
}

function TicketSidebar({ ticket, issue, binding }: { ticket: Ticket; issue?: WorkbenchRow; binding?: SessionBinding }) {
  const { id, issueId } = ticket
  const terminal = ticket.status === 'completed' || ticket.status === 'canceled'
  const bindingID = terminal ? ticket.currentSessionBindingId : undefined
  let cleanup = ''
  if (binding?.archive?.requireStopped) {
    if (binding.archive.lastError === 'stop_unconfirmed' || binding.stop?.status === 'unknown') cleanup = '停止尚未确认，暂不归档'
    else if (binding.stop?.status === 'requested' || binding.stop?.status === 'dispatching') cleanup = '正在停止会话'
    else cleanup = '等待确认归档'
  } else if (binding?.lastError === 'session_archived') {
    cleanup = '会话已归档'
  }
  return <aside className="detail-sidebar" aria-label="Ticket 侧栏">
    <SessionAction bindingId={ticket.currentSessionBindingId} issueId={issueId} ticketId={id} state={binding?.state}/>
    {issueId && <section className="panel" aria-label="父 Issue">
      <header className="panel-heading"><h2>父 Issue</h2></header>
      <WorkItemRowLink id={issueId} title={issue?.title} status={issue?.status} href={viewHref('issue', issueId)} singleLine/>
    </section>}
    <section className="panel related-resources">
      <h2>关联资源</h2>
      {bindingID && cleanup && <p role="status">{cleanup} · <a href={recordLink('session-bindings', bindingID)}>查看会话记录</a></p>}
      <WorkbenchLink kind="record" variant="resource" label="查看完整记录" href={recordViewHref('tickets', id, { mode: 'records', returnTo: viewHref('ticket', id) })}>完整记录</WorkbenchLink>
      <WorkbenchLink kind="metrics" variant="resource" label="查看 Metrics" href={viewHref('metrics', '', { issueId, ticketId: id, returnTo: currentPath(), metric: 'mcp_rate', groupBy: 'role' })}>Metrics</WorkbenchLink>
      <TraceResource record={ticket} context={{ issueId, ticketId: id, returnTo: currentPath() }}/>
    </section>
  </aside>
}

function TicketDetail({ id, scope, propertiesOnly }: { id: string; scope: string; propertiesOnly: boolean }) {
  const record = useRecord<Ticket>('tickets/' + encodeURIComponent(id) + '?trace=true')
  const ticket = record.data
  const binding = useRecord<SessionBinding>(ticket?.currentSessionBindingId
    ? 'session-bindings/' + encodeURIComponent(ticket.currentSessionBindingId)
    : '')
  const issue = useRecord<WorkbenchRow>(ticket?.issueId ? 'issues/' + encodeURIComponent(ticket.issueId) : '')
  const params = new URLSearchParams({ ticketId: id, order: 'newest', limit: '20', trace: 'true' })
  const sessionBindings = useFlowPages<SessionBinding>(propertiesOnly ? '' : 'session-bindings?' + params + '&preview=true')
  const internalEvents = useFlowPages<InternalEvent>(propertiesOnly ? '' : 'internal-events?' + params)
  const [expanded, setExpanded] = useState('')
  const notice = ticket ? <>
    {record.error && <p role="alert" className="read-error">{record.error} · 快照已过时</p>}
    {issue.error && <p role="alert" className="read-error">父 Issue · {issue.error}{issue.data && ' · 快照已过时'}</p>}
  </> : <p className="panel empty" role={record.error ? 'alert' : 'status'}>{record.error || '正在读取 Ticket…'}</p>
  const events = internalEvents.data || []
  const latest = events[0]
  const progress = latest && { action: eventAction(latest.kind, latest.sender.kind), createdAt: latest.createdAt }
  const sidebar = ticket && <TicketSidebar ticket={ticket} issue={issue.data} binding={binding.data}/>
  const body = ticket && !propertiesOnly && <>
    {sessionBindings.error && <p role="alert" className="read-error">
      会话记录读取失败 · {sessionBindings.error}{sessionBindings.data && ' · 快照已过时'}
    </p>}
    <TicketFlow events={internalEvents} ticket={ticket} issueTitle={issue.data?.title} sessionBindings={sessionBindings} binding={binding.data}/>
    {(events.length > 0 || internalEvents.next || internalEvents.error || !internalEvents.data) && <section className="panel paged-panel" aria-label="进展记录">
      <div className="panel-heading"><h2>进展记录</h2></div>
      {!internalEvents.data && !internalEvents.error && <p className="empty" role="status">正在读取进展…</p>}
      <ol className="ticket-events page-body" key={internalEvents.path}>{events.map(e => <li key={e.event_id}>
        <time dateTime={e.createdAt} title={e.createdAt}>{formatTime(e.createdAt)}</time>
        <button type="button" aria-expanded={expanded === e.event_id} onClick={() => setExpanded(expanded === e.event_id ? '' : e.event_id)}>
          {eventAction(e.kind, e.sender.kind)}<ChevronRight size={15}/></button>
        {expanded !== e.event_id && boardAction(e.kind, e.sender.kind) && e.content?.type === 'markdown' &&
          <p className="ticket-event-detail">{e.content.data.text}</p>}
        {expanded === e.event_id && <div className="ticket-event-detail">
          <p>{participantName(e.sender)} → {participantName(e.recipient)}</p>
          {e.status && <p>{eventStatusLabel(e.status)}</p>}
          <EventFacts event={e}/>
          <div className="link-group">
            {e.sessionBindingId && <WorkbenchLink kind="session" label="查看关联会话" href={recordLink('session-bindings', e.sessionBindingId)}>关联会话</WorkbenchLink>}
            <WorkbenchLink kind="event" label="查看事件记录" href={recordLink('internal-events', e.event_id)}>事件记录</WorkbenchLink>
          </div>
        </div>}
        {!!e.traceAssociations?.length && <div><TraceLinks associations={e.traceAssociations} at={e.createdAt} context={{ issueId: ticket.issueId, ticketId: id, returnTo: currentPath() }}/></div>}
      </li>)}</ol>
      {internalEvents.error && <p role="alert" className="read-error">指令投递记录读取失败 · {internalEvents.error}{internalEvents.data && ' · 快照已过时'}</p>}
      {internalEvents.next && <Button variant="ghost" onClick={internalEvents.more} disabled={internalEvents.loading}>加载更早事件</Button>}
    </section>}
  </>
  return <ObjectDetail view="ticket" id={id} record={ticket} binding={binding.data} scope={scope} propertiesOnly={propertiesOnly}
    workspace={ticket?.workspace || issue.data?.workspace} notice={notice} progress={progress} sidebar={sidebar}>
    {body}
  </ObjectDetail>
}
export default function TicketView({ query }: ViewProps) {
  return <ObjectWorkspace view="ticket" query={query}>{(id, propertiesOnly) => <TicketDetail key={id + '/' + propertiesOnly} id={id} scope={query.get('issueId') || ''} propertiesOnly={propertiesOnly}/>}</ObjectWorkspace>
}
