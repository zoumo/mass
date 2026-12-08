import { useLayoutEffect, useRef, useState, type ReactNode } from 'react'
import { ArrowDown, Hash, X } from 'lucide-react'
import { Button } from '../components/ui/button'
import { formatTime, eventStatusLabel, messageBody, messageText, routingResultLabel, sourceLabel, stateLabel, type Page, type WorkbenchRow } from '../workbench'
import CopyLink from './CopyLink'
import StructuredContent, { MarkdownBody, type StructuredBody } from './StructuredContent'
import { ObjectAvatar, ConversationCard, type Participant } from './ConversationCard'
import { observerHome, navigate, reportPath, reportHref, usePages, useRecord, useRefresh, viewHref, type ViewProps } from './observer'
import { bindingAvatarRef, SessionAvatars, useSessionAvatars } from './SessionAvatar'
import { TraceLinks, type TraceAssociation } from './TraceLinks'
import './conversation.css'

const view = 'issue-conversation'
const activity = (issueId: string, params: Record<string, string>) =>
  'issues/' + encodeURIComponent(issueId) + '/activity?' + new URLSearchParams({ view: 'conversation', ...params })
const recordHref = (view: string, id: string) => observerHome + '?' + new URLSearchParams({ view, id })
const labels = {
  all: '全部', router_routed: 'Router 路由入群', thread_direct: 'Core Thread 直投',
  ticket_created: '创建 Ticket', ticket_session_dispatch: '任务派发', report: 'Ticket Report',
} as const
type Filter = keyof typeof labels

type Issue = { id: string; title: string; status: string; createdAt: string; lastMessageAt?: string; sessionBindingId?: string }
type EventIdentity = { id: string; issueId: string; at: string; traceAssociations?: TraceAssociation[] }
type IngressEvent = EventIdentity & {
  kind: 'router_routed' | 'thread_direct'; actor: 'router' | 'core'; summary?: string; status: string
  messageId: string; eventId: string; threadId?: string
}
type TicketCreated = EventIdentity & { kind: 'ticket_created'; ticketId: string; title: string }
type TicketSessionDispatch = EventIdentity & {
  kind: 'ticket_session_dispatch'; ticketId: string; title: string; sessionBindingId: string
  eventId: string; dispatchKind: keyof typeof dispatchLabels; summary?: string; status: string; content?: StructuredBody
}
type TicketReport = EventIdentity & {
  kind: 'report'; ticketId: string; title: string; sessionBindingId: string
  reportId: string; historical?: boolean; reportKind: keyof typeof reportLabels; summary: string; eventId: string
}
type ConversationEvent = IngressEvent | TicketCreated | TicketSessionDispatch | TicketReport
type RoutingEvent = { status: string; body?: string }
type TicketEvent = {
  status: string
  content?: StructuredBody
  body?: { instruction?: string; materials?: WorkbenchRow['materials'] }
  refs?: { kind: string; id: string; goal_revision?: number }[]
}
type Ticket = {
  id: string; title: string; status: string
  completion?: { reason: string; evidence: string[]; completedAt: string }
}
type Report = { summary: string; details?: string; evidence?: string[]; questions?: string[]; goalRevision?: number; current?: boolean }
type SessionBinding = { startEventId?: string }

const dispatchLabels = {
  ticket_session_started: '启动 Ticket Session', ticket_session_update: '发送指令',
  context_supplement: '补充上下文', goal_notification: '目标更新',
} as const
const reportLabels = { progress: '进展', ready: '申请验收', blocked: '受阻', failed: '失败' } as const

const day = new Intl.DateTimeFormat('zh-CN', { dateStyle: 'full' })
const clock = new Intl.DateTimeFormat('zh-CN', { timeStyle: 'medium', hourCycle: 'h23' })

export default function IssueConversation({ query }: ViewProps) {
  const search = query.get('search') || ''
  return <IssueWorkspace key={search} query={query} search={search}/>
}

function IssueWorkspace({ query, search }: ViewProps & { search: string }) {
  const requestedIssueId = query.get('id') || ''
  const [automaticIssueId, setAutomaticIssueId] = useState('')
  const issues = usePages<Issue>('issues?' + new URLSearchParams({ view: 'conversation', search, limit: '20' }))
  const firstIssueId = issues.data?.[0]?.id || ''
  const issueId = requestedIssueId || automaticIssueId || firstIssueId
  useLayoutEffect(() => {
    if (!requestedIssueId && firstIssueId) setAutomaticIssueId(old => old || firstIssueId)
  }, [requestedIssueId, firstIssueId])
  const chosen = query.get('filter') || 'all'
  const filter: Filter = Object.hasOwn(labels, chosen) ? chosen as Filter : 'all'
  const eventId = query.get('event') || ''
  const { online } = useRefresh()
  const timeline = usePages<ConversationEvent>(issueId ? activity(issueId, { filter, limit: '20' }) : '')
  const groupTickets = usePages<Ticket>(issueId && !eventId ? 'tickets?' + new URLSearchParams({
    issueId, preview: 'true', order: 'newest', limit: '10',
  }) : '')
  const sessionRefs = [
    ...[issueId, ...(issues.data || []).map(issue => issue.id)].filter(Boolean).map(id => 'issue/' + id),
    ...(groupTickets.data || []).map(ticket => 'ticket/' + ticket.id),
    ...(timeline.data || []).flatMap(event => {
      if (event.kind === 'router_routed') return ['router']
      if (event.kind === 'ticket_created') return ['ticket/' + event.ticketId]
      if (event.kind === 'ticket_session_dispatch' || event.kind === 'report') {
        return [bindingAvatarRef(event.sessionBindingId) || 'ticket/' + event.ticketId]
      }
      return []
    }),
  ]
  const statuses = useSessionAvatars(sessionRefs)
  function href(id: string, nextFilter = 'all', event = '') {
    return viewHref(view, id, { search, filter: nextFilter === 'all' ? '' : nextFilter, event })
  }
  return <SessionAvatars.Provider value={statuses}><div className="conversation-workspace">
    <aside className="panel conversation-sidebar" aria-label="Issues">
      <div className="conversation-sidebar-heading">
        <h2>Issues</h2>
        <form className="conversation-search" onSubmit={event => {
          event.preventDefault()
          const search = String(new FormData(event.currentTarget).get('search') || '').trim()
          navigate(viewHref(view, '', { search }))
        }}>
          <input type="search" name="search" aria-label="搜索 Issue" placeholder="搜索 Issue 名称或 ID" defaultValue={search}/>
          <Button type="submit" variant="outline" size="sm" disabled={!online}>搜索</Button>
        </form>
      </div>
      {issues.error && <ReadError error={issues.error} stale={!!issues.data}/>}
      <ul className="conversation-issues">
        {issues.data?.map(issue => <li key={issue.id} data-selected={issueId === issue.id}>
          <ObjectAvatar {...issueParticipant(issue.id)}/>
          <a className="conversation-issue-link" href={href(issue.id)} aria-current={issueId === issue.id ? 'true' : undefined}>
            <span className="conversation-issue-name">
              <strong title={issue.title}>{issue.title}</strong>
              <span className="conversation-issue-meta">
                <small title={issue.id}>{issue.id}</small>
                {issue.lastMessageAt && <time dateTime={issue.lastMessageAt}>{formatTime(issue.lastMessageAt)}</time>}
              </span>
            </span>
          </a>
        </li>)}
      </ul>
      {!issues.data && issues.loading && !issues.error && <p className="empty">正在读取 Issue…</p>}
      {issues.data?.length === 0 && <p className="empty">{search ? '没有匹配的 Issue' : '暂无 Issue'}</p>}
      {issues.next && <div className="conversation-footer"><Button size="sm" variant="outline" disabled={issues.loading || !online} onClick={() => void issues.more()}>加载更多 Issue</Button></div>}
    </aside>
    {issueId && <Conversation key={issueId} issueId={issueId} filter={filter} eventId={eventId} href={href} timeline={timeline} groupTickets={groupTickets}/>}
  </div></SessionAvatars.Provider>
}

type ConversationProps = {
  issueId: string; filter: Filter; eventId: string
  href: (id: string, filter?: Filter, event?: string) => string
  timeline: ReturnType<typeof usePages<ConversationEvent>>
  groupTickets: ReturnType<typeof usePages<Ticket>>
}

function Conversation({ issueId, filter, eventId, href, timeline, groupTickets }: ConversationProps) {
  const issue = useRecord<Issue>('issues/' + encodeURIComponent(issueId))
  const selected = timeline.data?.find(event => event.id === eventId)
  const event = useRecord<Page<ConversationEvent>>(eventId && timeline.data && !selected ? activity(issueId, { eventId }) : '')
  const focused = selected || event.data?.items[0]
  const context = useRef<HTMLElement>(null)
  useLayoutEffect(() => {
    if (eventId && window.matchMedia('(max-width: 850px)').matches) {
      context.current?.focus({ preventScroll: true })
      context.current?.scrollIntoView({ block: 'start' })
    }
  }, [eventId])
  return <>
    <section className="panel conversation-feed" aria-label="群聊时间线">
      <header className="conversation-group">
        <ObjectAvatar {...issueParticipant(issueId)}/>
        <div><h2>{issue.data?.title || issueId}</h2><code>{issueId}</code></div>
        {issue.data?.status && <span className="conversation-status">{stateLabel(issue.data.status)}</span>}
      </header>
      <nav className="conversation-filters" aria-label="按消息类型筛选">
        {(Object.keys(labels) as Filter[]).map(kind =>
          <a key={kind} href={href(issueId, kind)} aria-current={filter === kind ? 'true' : undefined}>{labels[kind]}</a>)}
      </nav>
      {issue.error && <ReadError error={issue.error} stale={!!issue.data}/>}
      {timeline.error && <ReadError error={timeline.error} stale={!!timeline.data}/>}
      <Timeline key={filter} timeline={timeline} eventId={eventId} eventHref={id => href(issueId, filter, id)}/>
    </section>
    <aside ref={context} className="panel conversation-context" aria-label={eventId ? '消息详情' : '群组信息'} tabIndex={-1}>
      <header className="conversation-aside-heading">
        <h2>{eventId ? '消息详情' : '群组信息'}</h2>
        {eventId && <div><CopyLink href={href(issueId, filter, eventId)}/><a href={href(issueId, filter)} aria-label="关闭消息详情"><X size={17}/></a></div>}
      </header>
      {eventId ? <>
        {event.error && <ReadError error={event.error} stale={!!event.data}/>}
        {focused ? <div key={focused.id}><div className="conversation-section"><TraceLinks associations={focused.traceAssociations} at={focused.at}/></div><EventDetails event={focused}/></div>
          : !event.error && <p className="empty">正在读取消息…</p>}
      </> : <GroupInfo issueId={issueId} tickets={groupTickets}/>}
    </aside>
  </>
}

function Timeline({ timeline, eventId, eventHref }: {
  timeline: ReturnType<typeof usePages<ConversationEvent>>; eventId: string; eventHref: (id: string) => string
}) {
  const { online } = useRefresh()
  const viewport = useRef<HTMLDivElement>(null)
  const position = useRef<{ atEnd: boolean; anchor?: string; offset: number }>({ atEnd: true, offset: 0 })
  const previousNewest = useRef<string>(undefined)
  const [hasNew, setHasNew] = useState(false)
  const rows = timeline.data

  function recordPosition() {
    const node = viewport.current
    if (!node) return
    const top = node.getBoundingClientRect().top
    const anchor = Array.from(node.querySelectorAll<HTMLElement>('[data-event-id]')).find(row => row.getBoundingClientRect().bottom > top)
    const atEnd = node.scrollHeight - node.clientHeight - node.scrollTop < 8
    position.current = { atEnd, anchor: anchor?.dataset.eventId, offset: anchor ? anchor.getBoundingClientRect().top - top : 0 }
    if (atEnd) setHasNew(false)
  }

  useLayoutEffect(() => {
    const node = viewport.current
    if (!node || !rows?.length) return
    const { atEnd, anchor, offset } = position.current
    const newest = rows[0].id
    if (atEnd) node.scrollTop = node.scrollHeight
    else {
      const saved = Array.from(node.querySelectorAll<HTMLElement>('[data-event-id]')).find(row => row.dataset.eventId === anchor)
      if (saved) node.scrollTop += saved.getBoundingClientRect().top - node.getBoundingClientRect().top - offset
      if (previousNewest.current && previousNewest.current !== newest) setHasNew(true)
    }
    previousNewest.current = newest
  }, [rows])

  function jumpToLatest() {
    const node = viewport.current
    if (node) node.scrollTop = node.scrollHeight
    recordPosition()
  }

  function loadEarlier() {
    recordPosition()
    position.current.atEnd = false
    void timeline.more()
  }

  let date = ''
  return <>
    <div className="conversation-scroll" ref={viewport} onScroll={recordPosition} tabIndex={0} aria-label="会话记录">
      {timeline.next && <div className="conversation-earlier">
        <Button size="sm" variant="outline" disabled={timeline.loading || !online} onClick={loadEarlier}>加载更早记录</Button>
      </div>}
      {!rows && timeline.loading && !timeline.error && <p className="empty">正在读取会话…</p>}
      {rows?.length === 0 && <p className="empty">此 Issue 暂无这类消息</p>}
      {rows?.slice().reverse().map(event => {
        const eventDay = day.format(new Date(event.at))
        const separator = date !== eventDay
        date = eventDay
        return <section className="conversation-event" key={event.id} data-event-id={event.id} data-kind={event.kind}>
          {separator && <div className="conversation-day">{eventDay}</div>}
          <EventCard event={event} href={eventHref(event.id)} selected={eventId === event.id}/>
        </section>
      })}
    </div>
    {rows && <footer className="conversation-footer">
      <span>{rows.length} 条记录</span>
      {rows.length > 0 && <Button variant="ghost" size="sm" onClick={jumpToLatest}><ArrowDown/>{hasNew ? '有新消息 · 跳到最新' : '跳到最新'}</Button>}
    </footer>}
  </>
}

function issueParticipant(id: string): Participant {
  return { kind: 'issue', label: 'Issue Session', sessionRef: 'issue/' + id, title: '查看 Issue Session · ' + id }
}

function ticketParticipant(id: string, title: string, bindingId?: string): Participant {
  return { kind: 'ticket', label: 'Ticket', sessionRef: bindingAvatarRef(bindingId || '') || 'ticket/' + id,
    bindingId, title: '查看 Ticket Session · ' + title }
}

function EventCard({ event, href, selected }: { event: ConversationEvent; href: string; selected: boolean }) {
  const issue = issueParticipant(event.issueId)
  const common = { href, selected, at: event.at, time: clock.format(new Date(event.at)), traceAssociations: event.traceAssociations }
  if (event.kind === 'ticket_created') {
    return <ConversationCard {...common} kind={labels.ticket_created} recordId={event.ticketId} preview={event.title}
      sender={issue} recipient={ticketParticipant(event.ticketId, event.title)} facts={[]}/>
  }
  if (event.kind === 'ticket_session_dispatch' || event.kind === 'report') {
    const ticket: Participant = { ...ticketParticipant(event.ticketId, event.title, event.sessionBindingId), kind: 'ticket-session', label: 'Ticket Session' }
    const dispatch = event.kind === 'ticket_session_dispatch'
    const content = dispatch ? event.content : undefined
    const facts: { label: string; value: ReactNode }[] = [
      { label: 'Ticket', value: <span className="conversation-card-ticket">
        <ObjectAvatar {...ticket}/>{event.title}
      </span> },
    ]
    if (dispatch) facts.push({ label: '投递', value: eventStatusLabel(event.status) })
    if (!dispatch && event.historical) facts.push({ label: '报告', value: '历史报告' })
    return <ConversationCard {...common}
      kind={dispatch ? dispatchLabels[event.dispatchKind] : `Ticket Report · ${reportLabels[event.reportKind]}`}
      recordId={dispatch ? event.eventId : event.reportId}
      preview={event.summary || event.title} content={content}
      sender={dispatch ? issue : ticket} recipient={dispatch ? ticket : issue} facts={facts}/>
  }
  const sender: Participant = event.kind === 'router_routed'
    ? { kind: 'router', label: 'Router Session', sessionRef: 'router', title: '查看 Router Session' }
    : { kind: 'core', label: 'Core' }
  const facts: { label: string; value: ReactNode }[] = [{ label: '投递', value: eventStatusLabel(event.status) }]
  if (event.kind === 'router_routed') facts.push({
    label: '路由', value: <a href={viewHref('router', event.messageId)}>查看路由记录</a>,
  })
  if (event.threadId) facts.push({
    label: '来源',
    value: <a href={recordHref('threads', event.threadId)} title={event.threadId} aria-label={`查看 Thread · ${event.threadId}`}>查看 Thread</a>,
  })
  return <ConversationCard {...common} kind={labels[event.kind]} recordId={event.messageId} preview={event.summary || '暂无消息摘要'}
    sender={sender} recipient={issue} facts={facts}/>
}

function ThreadLink({ threadId }: { threadId: string }) {
  return <a className="conversation-thread" href={recordHref('threads', threadId)}><Hash size={12}/><code>{threadId}</code></a>
}

function EventDetails({ event }: { event: ConversationEvent }) {
  if (event.kind === 'ticket_created') return <TicketCreatedDetails event={event}/>
  if (event.kind === 'ticket_session_dispatch') return <DispatchDetails event={event}/>
  if (event.kind === 'report') return <ReportDetails event={event}/>
  return <IngressDetails event={event}/>
}

function IngressDetails({ event }: { event: IngressEvent }) {
  const internalEvent = useRecord<RoutingEvent>('internal-events/' + encodeURIComponent(event.eventId))
  const message = useRecord<WorkbenchRow>('messages/' + encodeURIComponent(event.messageId))
  return <>
    {[internalEvent, message].map((result, i) => result.error && <ReadError key={i} error={result.error} stale={!!result.data}/>)}
    <section className="conversation-section">
      <h3>{labels[event.kind]}</h3>
      {message.data ? <MarkdownBody text={messageText(message.data)} fallback={messageBody(message.data) || event.summary || event.messageId}/>
        : <p className="conversation-original">{event.summary || event.messageId}</p>}
    </section>
    <section className="conversation-section">
      <dl>
        <Fact label="登记时间"><time dateTime={event.at}>{formatTime(event.at)}</time></Fact>
        {message.data?.routing && <Fact label="当前路由">{routingResultLabel(message.data.routing)} · 第 {message.data.routing.round} 轮</Fact>}
        <Fact label="Internal Event 投递">{eventStatusLabel(internalEvent.data?.status || event.status)}</Fact>
        {internalEvent.data?.body && <Fact label="路由依据">{internalEvent.data.body}</Fact>}
        {message.data && <Fact label="来源">{sourceLabel(message.data.source)}</Fact>}
        {event.threadId && <Fact label="来源 Thread"><ThreadLink threadId={event.threadId}/></Fact>}
      </dl>
      <div className="conversation-links">
        <a href={viewHref('message', event.messageId)}>查看原始消息 →</a>
        <a href={recordHref('internal-events', event.eventId)}>查看事件记录 →</a>
      </div>
    </section>
  </>
}

function TicketCreatedDetails({ event }: { event: TicketCreated }) {
  return <section className="conversation-section">
    <h3>创建 Ticket</h3><p>{event.title}</p>
    <dl>
      <Fact label="创建时间"><time dateTime={event.at}>{formatTime(event.at)}</time></Fact>
      <Fact label="Ticket"><code>{event.ticketId}</code></Fact>
    </dl>
    <a href={viewHref('ticket', event.ticketId)}>查看 Ticket →</a>
  </section>
}

function DispatchDetails({ event }: { event: TicketSessionDispatch }) {
  const internalEvent = useRecord<TicketEvent>('internal-events/' + encodeURIComponent(event.eventId))
  const content = internalEvent.data?.content
  const body = internalEvent.data?.body
  const refs = internalEvent.data?.refs
  const revision = refs?.find(ref => ref.kind === 'ticket' && ref.id === event.ticketId)?.goal_revision
  const materials = body?.materials || []
  const messageIds = new Set(refs?.filter(ref => ref.kind === 'trigger_message').map(ref => ref.id))
  for (const material of materials) if (material.messageId) messageIds.add(material.messageId)
  return <>
    {internalEvent.error && <ReadError error={internalEvent.error} stale={!!internalEvent.data}/>}
    <section className="conversation-section">
      <h3>{dispatchLabels[event.dispatchKind]}</h3>
      <p>{event.title}</p>
      {content ? <StructuredContent content={content}/>
        : (body?.instruction || event.summary) && <p className="conversation-original">{body?.instruction || event.summary}</p>}
    </section>
    <section className="conversation-section">
      <dl>
        <Fact label="登记时间"><time dateTime={event.at}>{formatTime(event.at)}</time></Fact>
        <Fact label="发送状态">{eventStatusLabel(internalEvent.data?.status || event.status)}</Fact>
        <Fact label="SessionBinding"><code>{event.sessionBindingId}</code></Fact>
        {revision && <Fact label="目标修订">{revision}</Fact>}
      </dl>
      <div className="conversation-links">
        <a href={viewHref('ticket', event.ticketId)}>查看 Ticket →</a>
        <a href={recordHref('session-bindings', event.sessionBindingId)}>查看 SessionBinding →</a>
        <a href={recordHref('internal-events', event.eventId)}>查看事件记录 →</a>
      </div>
    </section>
    {(materials.some(material => material.uri) || messageIds.size > 0) && <section className="conversation-section">
      <h3>投递材料</h3>
      <ul className="conversation-references">
        {materials.map((material, index) => material.uri && <li key={index}>{material.label && `${material.label} · `}<code>{material.uri}</code></li>)}
        {[...messageIds].map(id => <li key={id}>
          <a href={viewHref('message', id)}>{materials.find(material => material.messageId === id)?.label || id} →</a>
        </li>)}
      </ul>
    </section>}
  </>
}

function ReportDetails({ event }: { event: TicketReport }) {
  const report = useRecord<Report>(reportPath(event.ticketId, event.reportId))
  const ticket = useRecord<Ticket>('tickets/' + encodeURIComponent(event.ticketId))
  const binding = useRecord<SessionBinding>('session-bindings/' + encodeURIComponent(event.sessionBindingId))
  const current = report.data?.current ?? (event.historical ? false : undefined)
  const completion = ticket.data?.status === 'completed' ? ticket.data.completion : undefined
  return <>
    {[report, ticket, binding].map((result, index) =>
      result.error && <ReadError key={index} error={result.error} stale={!!result.data}/>)}
    <section className="conversation-section">
      <h3>Ticket Report · {reportLabels[event.reportKind]}</h3>
      <p className="conversation-original">{report.data?.summary || event.summary}</p>
      {report.data?.details && <p className="conversation-original">{report.data.details}</p>}
    </section>
    <section className="conversation-section">
      <dl>
        <Fact label="提交时间"><time dateTime={event.at}>{formatTime(event.at)}</time></Fact>
        <Fact label="Ticket">{event.title}</Fact>
        <Fact label="SessionBinding"><code>{event.sessionBindingId}</code></Fact>
        {report.data?.goalRevision && <Fact label="目标修订">{report.data.goalRevision}</Fact>}
        {current !== undefined && <Fact label="报告状态">{current ? '当前报告' : '历史报告'}</Fact>}
        {event.reportKind === 'ready' && current && ticket.data && !completion && <Fact label="验收状态">待 Issue 验收</Fact>}
      </dl>
      <div className="conversation-links">
        <a href={viewHref('ticket', event.ticketId)}>查看 Ticket →</a>
        <a href={recordHref('session-bindings', event.sessionBindingId)}>查看 SessionBinding →</a>
        <a href={reportHref(event.ticketId, event.reportId)}>查看 Report →</a>
        <a href={recordHref('internal-events', event.eventId)}>查看通知事件 →</a>
        {binding.data?.startEventId && <a href={recordHref('internal-events', binding.data.startEventId)}>查看启动事件 →</a>}
      </div>
    </section>
    <DetailList title="Report 证据" items={report.data?.evidence}/>
    <DetailList title="待确认问题" items={report.data?.questions}/>
    {completion && <section className="conversation-section">
      <h3>Ticket 已验收</h3>
      <p className="conversation-original">{completion.reason}</p>
      <time dateTime={completion.completedAt}>{formatTime(completion.completedAt)}</time>
    </section>}
    <DetailList title="Ticket 验收证据" items={completion?.evidence}/>
  </>
}

function DetailList({ title, items }: { title: string; items?: string[] }) {
  if (!items?.length) return null
  return <section className="conversation-section">
    <h3>{title}</h3>
    <ul className="conversation-references">{items.map((item, index) => <li key={index}>{item}</li>)}</ul>
  </section>
}

function GroupInfo({ issueId, tickets }: { issueId: string; tickets: ReturnType<typeof usePages<Ticket>> }) {
  const { online } = useRefresh()
  return <>
    <section className="conversation-section">
      <h3>关联 Ticket</h3>
      {tickets.error && <ReadError error={tickets.error} stale={!!tickets.data}/>}
      {tickets.data?.length === 0 && <p className="conversation-muted">暂无 Ticket</p>}
      <ul className="conversation-references conversation-tickets">
        {tickets.data?.map(ticket => <li key={ticket.id} className="conversation-group-ticket">
          <ObjectAvatar {...ticketParticipant(ticket.id, ticket.title)}/>
          <a href={viewHref('ticket', ticket.id)}><strong>{ticket.title}</strong><small>{stateLabel(ticket.status)}</small></a>
        </li>)}
      </ul>
      {tickets.next && <Button size="sm" variant="ghost" disabled={!online || tickets.loading}
        onClick={() => void tickets.more()}>加载更多 Ticket</Button>}
    </section>
    <section className="conversation-section observable-actions"><a href={viewHref('issue', issueId)}>查看 Issue 记录 →</a></section>
  </>
}

function Fact({ label, children }: { label: string; children: ReactNode }) {
  return <div><dt>{label}</dt><dd>{children}</dd></div>
}

function ReadError({ error, stale }: { error: string; stale: boolean }) {
  return <p className="read-error" role="alert">{error}{stale && ' · 快照已过时'}</p>
}
