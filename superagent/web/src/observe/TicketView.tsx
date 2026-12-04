import CopyLink from './CopyLink'
import { useState, type ReactNode } from 'react'
import { AlertTriangle, ChevronRight, CircleDot, Clock3 } from 'lucide-react'
import { Button } from '../components/ui/button'
import { formatTime, eventStatusLabel, stateLabel, type WorkbenchRow } from '../workbench'
import ExecutionProfileFields from './ExecutionProfileFields'
import ObjectWorkspace from './ObjectWorkspace'
import PerspectiveFlow, { type FlowLane, type FlowNode } from './PerspectiveFlow'
import { observerHome, reportHref, sessionChatHref, usePages, useRecord, viewHref, type ViewProps } from './observer'
import { ObjectAvatar } from './ConversationCard'
import StructuredContent, { type StructuredBody } from './StructuredContent'
import { TraceLinks, type TraceAssociation } from './TraceLinks'
import './ticket.css'

type Report = {
  id: string; sessionBindingId: string; createdAt: string; current: boolean
  traceAssociations?: TraceAssociation[]
  summary: string; details?: string; evidence?: string[]; questions?: string[]; goalRevision?: number
}
type InternalEvent = { traceAssociations?: TraceAssociation[]; event_id: string; createdAt: string; status: string; kind?: string; revision?: number; goalUpdate?: boolean; recipient?: { kind?: string; session_binding_id?: string } }
type Ticket = WorkbenchRow & {
  id: string; title: string; issueId: string; createdAt: string
  reports?: Report[]
  lifecycleTraces?: Record<string, TraceAssociation[]>
  latestRequirementsNotification?: InternalEvent
  resolvedBlockers?: { id: string; reason: string; resolution?: { at: string; reason: string; messageId?: string } }[]
}
type SessionBinding = WorkbenchRow & { id: string; createdAt: string; startEventId?: string; startGoalRevision?: number; state: string }
type Event = { id: string; at: string; title: string; detail?: ReactNode; traces?: TraceAssociation[] }

function recordLink(view: string, id: string) {
  return observerHome + '?' + new URLSearchParams({ view, id, mode: 'records' })
}
function Evidence({ items }: { items?: string[] }) {
  return items?.length ? <ul>{items.map((item, i) => <li key={i}>{item}</li>)}</ul> : null
}
function InstructionContent({ eventId }: { eventId: string }) {
  const event = useRecord<{ content?: StructuredBody; body?: { instruction?: string } }>('internal-events/' + encodeURIComponent(eventId))
  if (event.error) return <p role="alert" className="read-error">指令读取失败 · {event.error}</p>
  if (!event.data) return <p>正在读取指令…</p>
  if (event.data.content) return <StructuredContent content={event.data.content}/>
  return event.data.body?.instruction ? <p>{event.data.body.instruction}</p> : null
}

function sessionLabel(ticket: Ticket, sessionBindingId: string) {
  return sessionBindingId === ticket.currentSessionBindingId ? '当前会话' : '历史会话'
}

function collectEvents(ticket: Ticket, sessionBindings: SessionBinding[], internalEvents: InternalEvent[]): Event[] {
  const events: Event[] = [{ id: 'created', at: ticket.createdAt, title: 'Issue 创建 Ticket', traces: ticket.traceAssociations }]
  for (const binding of sessionBindings) {
    events.push({ id: binding.id, at: binding.createdAt, traces: binding.traceAssociations, title: '启动 Ticket Session', detail: <>
      <p>{sessionLabel(ticket, binding.id)} · {stateLabel(binding.state)}{binding.startGoalRevision ? ' · 启动时目标版本 ' + binding.startGoalRevision : ''}</p>
      {binding.startup && <p>启动事件 · {eventStatusLabel(binding.startup.status)}</p>}
      {binding.startEventId && <>
        <InstructionContent eventId={binding.startEventId}/>
        <a href={recordLink('internal-events', binding.startEventId)}>查看启动事件</a>
      </>}
      <a href={recordLink('session-bindings', binding.id)}>查看 SessionBinding</a>
    </> })
  }
  for (const report of ticket.reports || []) {
    events.push({ id: report.id, at: report.createdAt, traces: report.traceAssociations, title: 'Ticket Session 提交报告 · ' + report.summary, detail: <>
      <p>{report.current ? '当前报告' : '历史报告'}{report.goalRevision ? ' · 目标版本 ' + report.goalRevision : ''}</p>
      {report.details && <p>{report.details}</p>}<Evidence items={report.evidence}/><Evidence items={report.questions}/>
      <a href={reportHref(ticket.id, report.id)}>查看报告记录</a>
      <a href={recordLink('session-bindings', report.sessionBindingId)}>查看提交报告的会话</a>
    </> })
  }
  const instructionEvents = internalEvents.filter(event => event.recipient?.kind === 'ticket' &&
    (event.kind === 'ticket_session_update' || event.kind === 'context_supplement'))
  const updates = new Map(instructionEvents.map(event => [event.event_id, event]))
  const recent = ticket.latestRequirementsNotification
  if (recent?.event_id && !updates.has(recent.event_id)) updates.set(recent.event_id, { ...recent, goalUpdate: true })
  for (const event of updates.values()) {
    const title = event.goalUpdate ? 'Issue 发出目标修订通知' : event.kind === 'context_supplement' ? '补充 Ticket Session 上下文' : 'Issue 向 Ticket Session 发送指令'
    const sessionBindingId = event.recipient?.session_binding_id
    if (event.createdAt) events.push({ id: event.event_id, at: event.createdAt, traces: event.traceAssociations, title,
      detail: <><p>{event.revision ? `目标版本 ${event.revision} · ` : ''}{eventStatusLabel(event.status)}</p>
        <InstructionContent eventId={event.event_id}/>
        <a href={recordLink('internal-events', event.event_id)}>查看投递事件</a>
        {sessionBindingId && <a href={recordLink('session-bindings', sessionBindingId)}>查看接收指令的会话</a>}</> })
  }
  for (const b of ticket.resolvedBlockers || []) {
    const r = b.resolution
    if (r) events.push({ id: b.id, at: r.at, title: '解除阻塞 · ' + b.reason,
      detail: <><p>{r.reason}</p>{r.messageId && <a href={viewHref('message', r.messageId)}>查看解除依据</a>}</> })
  }
  if (ticket.cancellation) events.push({ id: 'cancel', at: ticket.cancellation.at, traces: ticket.lifecycleTraces?.cancellation, title: 'Issue 取消 Ticket', detail: ticket.cancellation.reason })
  if (ticket.reopening) events.push({ id: 'reopen', at: ticket.reopening.at, traces: ticket.lifecycleTraces?.reopening, title: 'Issue 重开 Ticket', detail: ticket.reopening.reason })
  if (ticket.completion) events.push({ id: 'accepted', at: ticket.completion.completedAt, traces: ticket.lifecycleTraces?.completion, title: 'Issue 已验收',
    detail: <><p>{ticket.completion.reason}</p><Evidence items={ticket.completion.evidence}/></> })
  return events.sort((a, b) => b.at.localeCompare(a.at) || b.id.localeCompare(a.id))
}

function TicketFlow({ ticket, issueTitle, sessionBindings }: { ticket: Ticket; issueTitle?: string; sessionBindings: SessionBinding[] }) {
  const reports = ticket.reports || []
  const current: FlowNode = { kind: 'ticket', label: ticket.title || ticket.id }
  const issue: FlowNode = { kind: 'issue', label: issueTitle || ticket.issueId, href: viewHref('issue', ticket.issueId) }
  const lanes: FlowLane[] = [{
    id: ticket.id, nodes: [issue, current, { kind: 'state', label: stateLabel(ticket.status) }],
    edges: ['创建', '当前状态'], detail: <>{ticket.goal}<p>创建于 {formatTime(ticket.createdAt)}</p>
      {ticket.blockers?.map(b => <p key={b.id}>{b.reason}</p>)}</>,
  }]
  const sessionNode = (id: string): FlowNode => ({ kind: 'session', label: sessionLabel(ticket, id), href: recordLink('session-bindings', id) })
  for (const binding of sessionBindings) {
    if (!reports.some(report => report.sessionBindingId === binding.id)) {
      lanes.push({ id: binding.id, nodes: [current, sessionNode(binding.id)], edges: ['启动'],
        detail: <p>启动于 {formatTime(binding.createdAt)} · {eventStatusLabel(binding.startup?.status)}</p> })
    }
  }
  for (const report of reports) {
    lanes.push({ id: report.id, nodes: [current, sessionNode(report.sessionBindingId), { kind: 'report', label: report.summary, href: reportHref(ticket.id, report.id) }],
      edges: ['启动', 'Ticket Session 提交'], detail: <p>{formatTime(report.createdAt)} · {report.details || report.summary}</p> })
  }
  if (ticket.completion) lanes.splice(1, 0, { id: 'accepted', nodes: [issue, current], edges: ['业务验收'],
    detail: <><p>{ticket.completion.reason}</p><Evidence items={ticket.completion.evidence}/></> })
  for (const [index, material] of (ticket.materials || []).entries()) {
    if (material.messageId) lanes.push({ id: 'material-' + index, nodes: [current, {
      kind: 'message', label: material.label || material.messageId, href: viewHref('message', material.messageId),
    }], edges: ['材料引用'], detail: <p>{material.messageId}</p> })
  }
  return <PerspectiveFlow title="Ticket 进展流程" lanes={lanes}/>
}

function TicketDetail({ id, scope }: { id: string; scope: string }) {
  const record = useRecord<Ticket>('tickets/' + encodeURIComponent(id) + '?trace=true')
  const ticket = record.data
  const issue = useRecord<WorkbenchRow>(ticket?.issueId ? 'issues/' + encodeURIComponent(ticket.issueId) : '')
  const params = new URLSearchParams({ ticketId: id, order: 'newest', limit: '20', trace: 'true' })
  const sessionBindings = usePages<SessionBinding>('session-bindings?' + params + '&preview=true')
  const internalEvents = usePages<InternalEvent>('internal-events?' + new URLSearchParams({ ticketId: id, order: 'newest', preview: 'true', limit: '20', trace: 'true' }))
  const [expanded, setExpanded] = useState('')
  if (!ticket) return <p className="panel empty" role={record.error ? 'alert' : 'status'}>{record.error || '正在读取 Ticket…'}</p>
  const events = collectEvents(ticket, sessionBindings.data || [], internalEvents.data || [])
  const latest = events[0]
  return <article aria-label="当前 Ticket" className="ticket-detail">
    {record.error && <p role="alert" className="read-error">{record.error} · 快照已过时</p>}
    <section className="panel ticket-overview">
      <div className="source-line"><ObjectAvatar kind="ticket" label="Ticket" href={sessionChatHref('ticket', id)} title="与当前 Ticket Session 对话"/>
        <span className="ticket-status"><CircleDot size={14}/>{stateLabel(ticket.status)}</span>
        <a href={viewHref('issue', ticket.issueId)}>{issue.data?.title || ticket.issueId}<ChevronRight size={14}/></a></div>
      <div className="observable-actions"><CopyLink href={viewHref('ticket',id,{issueId:scope})}/></div>
      <h2>{ticket.title}</h2><p className="ticket-goal">{ticket.goal || '目标未记录'}</p>
      {ticket.currentSessionBindingId && <div className="ticket-links">
        <a href={recordLink('session-bindings', ticket.currentSessionBindingId)}>查看当前会话 →</a>
        {ticket.ticketSession && <span>{stateLabel(ticket.ticketSession.state)}</span>}
      </div>}
      <div className="ticket-latest"><Clock3 size={15}/><span>最近进展</span>
        <strong>{latest?.title}</strong><time dateTime={latest?.at}>{formatTime(latest?.at)}</time></div>
      {!!ticket.blockers?.length && <div className="ticket-blockers"><h3><AlertTriangle size={15}/>当前阻塞</h3>
        <ul>{ticket.blockers.map(b => <li key={b.id}><strong>{b.kind === 'human' ? '等待人工处理' : '依赖 Ticket'}</strong> · {b.reason}
          {b.dependencyTicketId && <a href={viewHref('ticket', b.dependencyTicketId)}>查看依赖 Ticket</a>}</li>)}</ul></div>}
    </section>
    {ticket.executionProfile && <section className="panel ticket-profile" aria-labelledby="ticket-profile">
      <div className="panel-heading"><h2 id="ticket-profile">执行配置</h2></div>
      <dl><ExecutionProfileFields profile={ticket.executionProfile}/></dl>
    </section>}
    <TicketFlow ticket={ticket} issueTitle={issue.data?.title} sessionBindings={sessionBindings.data || []}/>
    <section className="panel"><div className="panel-heading"><h2>进展记录</h2><span>目标版本 {ticket.goalRevision ?? '未记录'}</span></div>
      {sessionBindings.error && <p role="alert" className="read-error">会话记录读取失败 · {sessionBindings.error}</p>}
      {!sessionBindings.data && !sessionBindings.error && <p className="empty">正在读取进展…</p>}
      <ol className="ticket-events">{events.map(e => <li key={e.id}>
        <time dateTime={e.at} title={e.at}>{formatTime(e.at)}</time>
        {e.detail ? <><button type="button" aria-expanded={expanded === e.id} onClick={() => setExpanded(expanded === e.id ? '' : e.id)}>
          {e.title}<ChevronRight size={15}/></button>{expanded === e.id && <div className="ticket-event-detail">{e.detail}</div>}</> : <strong>{e.title}</strong>}
        <div><TraceLinks associations={e.traces} at={e.at}/></div>
      </li>)}</ol>
      {internalEvents.error && <p role="alert" className="read-error">指令投递记录读取失败 · {internalEvents.error}</p>}
      {internalEvents.next && <Button variant="ghost" onClick={internalEvents.more} disabled={internalEvents.loading}>加载更早事件</Button>}
      {sessionBindings.next && <Button variant="ghost" onClick={sessionBindings.more} disabled={sessionBindings.loading}>加载更早会话</Button>}
    </section>
    <section className="panel ticket-sources"><details><summary>来源材料（{ticket.materials?.length || 0}）</summary>
      {ticket.materials?.length ? <ul>{ticket.materials.map((m, i) => <li key={i}>{m.messageId ? <a href={viewHref('message', m.messageId)}>{m.label || '查看来源 Message'}</a> : [m.label, m.uri].filter(Boolean).join(' · ')}</li>)}</ul> : <p>未记录来源材料</p>}</details>
      <div className="ticket-links"><a href={recordLink('tickets', ticket.id)}>查看完整记录</a></div>
    </section>
  </article>
}
export default function TicketView({ query }: ViewProps) {
  return <ObjectWorkspace view="ticket" query={query}>{id => <TicketDetail key={id} id={id} scope={query.get('issueId') || ''}/>}</ObjectWorkspace>
}
