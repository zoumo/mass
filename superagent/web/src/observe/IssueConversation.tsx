import { useLayoutEffect, useRef, useState, type ReactNode } from 'react'
import { ArrowDown, Hash, X } from 'lucide-react'
import { Button } from '../components/ui/button'
import { StatusToken } from './WorkItemPresentation'
import { formatTime, eventStatusLabel, messageBody, messageText, routingResultLabel, sourceLabel, type Page, type WorkbenchRow } from '../workbench'
import CopyLink from './CopyLink'
import EventFacts, {type EventContent} from './EventFacts'
import { MarkdownBody } from './StructuredContent'
import { ObjectAvatar, ConversationCard, type Participant } from './ConversationCard'
import { observerHome, navigate, usePages, useRecord, useRefresh, viewHref, type ViewProps } from './observer'
import { bindingAvatarRef, SessionAvatars, useSessionAvatars } from './SessionAvatar'
import { TraceLinks, type TraceAssociation } from './TraceLinks'
import { currentPath } from './ObjectContext'
import './conversation.css'

const view = 'issue-conversation'
const activity = (issueId: string, params: Record<string, string>) =>
  'issues/' + encodeURIComponent(issueId) + '/activity?' + new URLSearchParams({ view: 'conversation', ...params })
type LinkContext = { issueId?: string; ticketId?: string; returnTo?: string }
const linkContext = (issueId: string, ticketId?: string): LinkContext => ({ issueId, ticketId, returnTo: currentPath() })
const recordHref = (view: string, id: string, context: LinkContext = {}) => {
  const query = new URLSearchParams({ view, id })
  for (const [key, value] of Object.entries(context)) if (value) query.set(key, value)
  return observerHome + '?' + query
}
const labels = {
  all: '全部', router_routed: 'Router 路由入群', thread_direct: 'Core Thread 直投',
  ticket_created: '创建 Ticket', ticket_session_dispatch: '任务派发', ticket_reply: 'Ticket 回复',
} as const
type Filter = keyof typeof labels

type Issue = { id: string; title: string; status: string; createdAt: string; lastMessageAt?: string; sessionBindingId?: string }
type EventIdentity = { id: string; issueId: string; at: string; traceAssociations?: TraceAssociation[] }
type IngressEvent = EventIdentity & {
  kind: 'router_routed' | 'thread_direct'; summary?: string; status: string
  messageId: string; eventId: string; threadId?: string
}
type TicketCreated = EventIdentity & { kind: 'ticket_created'; ticketId: string; title: string }
type TicketMessage = EventIdentity & EventContent & {
  ticketId: string; title: string; sessionBindingId?: string
  eventId: string; summary?: string; status: string
} & ({kind: 'ticket_session_dispatch'; dispatchKind: keyof typeof dispatchLabels} | {kind: 'ticket_reply'})
type ConversationEvent = IngressEvent | TicketCreated | TicketMessage
type RoutingEvent = { status: string; internal_info?: string }
type Ticket = WorkbenchRow & { id: string; title: string; status: string }

const dispatchLabels = {
  ticket_session_started: '启动 Ticket Session', ticket_session_update: '发送指令',
  context_supplement: '补充上下文',
} as const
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
      if (event.kind === 'ticket_session_dispatch' || event.kind === 'ticket_reply') {
        return [bindingAvatarRef(event.sessionBindingId || '') || 'ticket/' + event.ticketId]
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
        {issue.data?.status && <StatusToken compact status={issue.data.status}/>}
      </header>
      <nav className="conversation-filters" aria-label="按消息类型筛选">
        {(Object.keys(labels) as Filter[]).map(kind =>
          <a key={kind} href={href(issueId, kind)} aria-current={filter === kind ? 'true' : undefined}>{labels[kind]}</a>)}
      </nav>
      {issue.error && <ReadError error={issue.error} stale={!!issue.data}/>}
      {timeline.error && <ReadError error={timeline.error} stale={!!timeline.data}/>}
      <Timeline key={filter} timeline={timeline} eventId={eventId} eventHref={id => href(issueId, filter, id)}/>
    </section>
    <aside key={eventId} ref={context} className="panel conversation-context" aria-label={eventId ? '消息详情' : '群组信息'} tabIndex={-1}>
      <header className="conversation-aside-heading">
        <h2>{eventId ? '消息详情' : '群组信息'}</h2>
        {eventId && <div><CopyLink href={href(issueId, filter, eventId)}/><a href={href(issueId, filter)} aria-label="关闭消息详情"><X size={17}/></a></div>}
      </header>
      {eventId ? <>
        {event.error && <ReadError error={event.error} stale={!!event.data}/>}
        {focused ? <div key={focused.id}><div className="conversation-section"><TraceLinks associations={focused.traceAssociations} at={focused.at} context={{ issueId, ticketId: 'ticketId' in focused ? focused.ticketId : undefined, returnTo: currentPath() }}/></div><EventDetails event={focused}/></div>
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
  const common = { href, selected, at: event.at, time: clock.format(new Date(event.at)), traceAssociations: event.traceAssociations,
    traceContext: { issueId: event.issueId, ticketId: 'ticketId' in event ? event.ticketId : undefined, returnTo: currentPath() } }
  if (event.kind === 'ticket_created') {
    return <ConversationCard {...common} kind={labels.ticket_created} recordId={event.ticketId} preview={event.title}
      sender={issue} recipient={ticketParticipant(event.ticketId, event.title)} facts={[]}/>
  }
  if (event.kind === 'ticket_session_dispatch' || event.kind === 'ticket_reply') {
    const ticket: Participant = { ...ticketParticipant(event.ticketId, event.title, event.sessionBindingId), kind: 'ticket-session', label: 'Ticket Session' }
    const dispatch = event.kind === 'ticket_session_dispatch'
    const content = event.content
    const facts: { label: string; value: ReactNode }[] = [
      { label: 'Ticket', value: <span className="conversation-card-ticket">
        <ObjectAvatar {...ticket}/>{event.title}
      </span> },
    ]
    facts.push({ label: '投递', value: eventStatusLabel(event.status) })
    return <ConversationCard {...common}
      kind={dispatch ? dispatchLabels[event.dispatchKind] : labels.ticket_reply}
      recordId={event.eventId}
      preview={event.summary || event.title} content={content}
      sender={dispatch ? issue : ticket} recipient={dispatch ? ticket : issue} facts={facts}/>
  }
  const sender: Participant = event.kind === 'router_routed'
    ? { kind: 'router', label: 'Router Session', sessionRef: 'router', title: '查看 Router Session' }
    : { kind: 'core', label: 'Core' }
  const ticketId = 'ticketId' in event && typeof event.ticketId === 'string' ? event.ticketId : undefined
  const facts: { label: string; value: ReactNode }[] = [{ label: '投递', value: eventStatusLabel(event.status) }]
  if (event.kind === 'router_routed') facts.push({
    label: '路由', value: <a href={viewHref('router', event.messageId, linkContext(event.issueId))}>查看路由记录</a>,
  })
  if (event.threadId) facts.push({
    label: '来源',
    value: <a href={recordHref('threads', event.threadId, linkContext(event.issueId, ticketId))} title={event.threadId} aria-label={`查看 Thread · ${event.threadId}`}>查看 Thread</a>,
  })
  return <ConversationCard {...common} kind={labels[event.kind]} recordId={event.messageId} preview={event.summary || '暂无消息摘要'}
    sender={sender} recipient={issue} facts={facts}/>
}

function ThreadLink({ threadId }: { threadId: string }) {
  return <a className="conversation-thread" href={recordHref('threads', threadId)}><Hash size={12}/><code>{threadId}</code></a>
}

function EventDetails({ event }: { event: ConversationEvent }) {
  if (event.kind === 'ticket_created') return <TicketCreatedDetails event={event}/>
  if (event.kind === 'ticket_session_dispatch' || event.kind === 'ticket_reply') return <TicketMessageDetails event={event}/>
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
        {message.data?.routing && <Fact label="当前路由">{routingResultLabel(message.data.routing)}</Fact>}
        <Fact label="Internal Event 投递">{eventStatusLabel(internalEvent.data?.status || event.status)}</Fact>
        {internalEvent.data?.internal_info && <Fact label="路由依据">{internalEvent.data.internal_info}</Fact>}
        {message.data && <Fact label="来源">{sourceLabel(message.data.source)}</Fact>}
        {event.threadId && <Fact label="来源 Thread"><ThreadLink threadId={event.threadId}/></Fact>}
      </dl>
      <div className="conversation-links">
        <a href={viewHref('message', event.messageId, linkContext(event.issueId))}>查看原始消息 →</a>
        <a href={recordHref('internal-events', event.eventId, linkContext(event.issueId))}>查看事件记录 →</a>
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
    <a href={viewHref('ticket', event.ticketId, linkContext(event.issueId, event.ticketId))}>查看 Ticket →</a>
  </section>
}

function TicketMessageDetails({ event }: { event: TicketMessage }) {
  const ticket = useRecord<Ticket>('tickets/' + encodeURIComponent(event.ticketId))
  const binding = useRecord<{startEventId?: string}>(event.sessionBindingId ? 'session-bindings/' + encodeURIComponent(event.sessionBindingId) : '')
  return <section className="conversation-section">
    <h3>{event.kind === 'ticket_reply' ? labels.ticket_reply : dispatchLabels[event.dispatchKind]}</h3>
    <EventFacts event={event}/>
    <p>{eventStatusLabel(event.status)}</p>
    {ticket.error && <ReadError error={ticket.error} stale={!!ticket.data}/>}
    {binding.error && <ReadError error={binding.error} stale={!!binding.data}/>}
    {ticket.data && <h3>Ticket 当前状态 · <StatusToken compact status={ticket.data.status}/></h3>}
    {ticket.data?.statusContent && <EventFacts event={{content: ticket.data.statusContent}}/>}
    <div className="conversation-links">
      <a href={viewHref('ticket', event.ticketId, linkContext(event.issueId, event.ticketId))}>查看 Ticket →</a>
      {event.sessionBindingId && <a href={recordHref('session-bindings', event.sessionBindingId, linkContext(event.issueId, event.ticketId))}>查看 SessionBinding →</a>}
      <a href={recordHref('internal-events', event.eventId, linkContext(event.issueId, event.ticketId))}>查看事件记录 →</a>
      {binding.data?.startEventId && <a href={recordHref('internal-events', binding.data.startEventId, linkContext(event.issueId, event.ticketId))}>查看启动事件 →</a>}
    </div>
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
          <a href={viewHref('ticket', ticket.id)}><strong>{ticket.title}</strong><StatusToken compact status={ticket.status}/></a>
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
