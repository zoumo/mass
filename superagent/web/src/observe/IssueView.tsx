import WorkbenchLink from './WorkbenchLink'
import { useState, type ReactNode } from 'react'
import { Activity, ChevronDown, ChevronRight, CircleDot, GitPullRequest, Mail } from 'lucide-react'
import { Button } from '../components/ui/button'
import { StatusToken } from './WorkItemPresentation'
import { formatTime, eventStatusLabel, messageBody, messageText, sourceLabel, type Page, type WorkbenchRow } from '../workbench'
import { MarkdownBody, MarkdownText } from './StructuredContent'
import { markdownPreview } from './markdownPreview'
import ObjectWorkspace, { ObjectDetail, SessionAction } from './ObjectWorkspace'
import PerspectiveFlow, { type FlowLane, type FlowNode } from './PerspectiveFlow'
import { maxCollectionPages, observerHome, useFlowPages, usePages, useRecord, useRefresh, viewHref, type ViewProps } from './observer'
import { currentPath } from './ObjectContext'
import EventFacts, { boardAction, eventAction, type EventContent } from './EventFacts'
import { TraceLinks, TraceResource, type TraceAssociation } from './TraceLinks'
import './issue.css'

type Event = EventContent & {
  id: string; seq?: number; kind: string; at: string; traceAssociations?: TraceAssociation[]
  sender_kind: string; sender_id: string; receiver_kind: string; receiver_id: string
  title?: string; ticketId?: string; messageId?: string; sessionBindingId?: string
  eventId: string; returnedEventId?: string; summary?: string; status?: string
}
type Detail = WorkbenchRow & { internal_info?: string; sentAt?: string }
const actors: Record<string, string> = { core: 'Core', issue: 'Issue', router: 'Router', ticket: 'Ticket Session' }
const categories = { all: '全部', message: '消息', ticket: 'Ticket' } as const
const recordHref = (view: string, filters: Record<string, string>) =>
  observerHome + '?' + new URLSearchParams({ view, ...filters })

function ReadError({ message, stale }: { message: string; stale?: boolean }) {
  return <p role="alert" className="read-error">{message}{stale && ' · 快照已过时'} · 可点「刷新」重试</p>
}

function Fact({ label, children }: { label: string; children: ReactNode }) {
  return <div className="issue-fact"><dt>{label}</dt><dd>{children}</dd></div>
}

function MessageFacts({ row }: { row: Event }) {
  const internalEvent = useRecord<Detail>('internal-events/' + encodeURIComponent(row.eventId))
  const message = useRecord<Detail>(row.messageId ? 'messages/' + encodeURIComponent(row.messageId) : '')
  const { online } = useRefresh()
  const reason = internalEvent.data?.internal_info
  return <>
    {internalEvent.error && <ReadError message={internalEvent.error} stale={!!internalEvent.data}/>}
    {message.error && <ReadError message={message.error} stale={!!message.data}/>}
    <dl>
      <Fact label="发送状态">{eventStatusLabel(internalEvent.data?.status || row.status)}</Fact>
      <Fact label="登记时间">{row.at}</Fact>
      {internalEvent.data?.sentAt && <Fact label={row.kind === 'route_request' ? 'Router Session 受理' : 'Issue Session 受理'}>{internalEvent.data.sentAt}</Fact>}
      {typeof reason === 'string' && <Fact label={row.kind === 'route_request' ? '退回原因' : '路由依据'}><MarkdownText text={reason}/></Fact>}
      {message.data && <><Fact label="来源">{sourceLabel(message.data.source)}</Fact>
        <Fact label="消息正文"><MarkdownBody text={messageText(message.data)} fallback={messageBody(message.data) || '未记录正文'}/></Fact></>}
    </dl>
    {(internalEvent.loading && !internalEvent.data || row.messageId && message.loading && !message.data) && <p>正在读取详情…</p>}
    <div className="link-group">
      {row.messageId && (message.data || !message.loading || !online) &&
        <WorkbenchLink kind="message" label="查看此消息" href={viewHref('message', row.messageId, { threadId: message.data?.threadId || '' })}>消息</WorkbenchLink>}
      {row.returnedEventId && <WorkbenchLink kind="event" label="查看原事件" href={recordHref('internal-events',{ id: row.returnedEventId })}>原事件</WorkbenchLink>}
      <WorkbenchLink kind="event" href={recordHref('internal-events',{ id: row.eventId })}>事件记录</WorkbenchLink>
    </div>
  </>
}

function ActivityFacts({ row }: { row: Event }) {
  return <>
    <p>{row.sender_id} → {row.receiver_id}</p>
    {!boardAction(row.kind, row.sender_kind) && (row.kind === 'ticket_completed' || row.kind === 'issue_completed') && <strong>验收证据</strong>}
    <EventFacts event={row}/>
    <div className="link-group">
      {row.ticketId && <WorkbenchLink kind="ticket" label="查看 Ticket" href={viewHref('ticket', row.ticketId)}>Ticket</WorkbenchLink>}
      {row.sessionBindingId && <WorkbenchLink kind="session" label="查看 Session" href={recordHref('session-bindings',{ id:row.sessionBindingId })}>Session</WorkbenchLink>}
      <WorkbenchLink kind="event" label="查看事件记录" href={recordHref('internal-events',{ id: row.eventId })}>事件记录</WorkbenchLink>
    </div>
  </>
}

type Category = keyof typeof categories
type ActivityRead = ReturnType<typeof useFlowPages<Event>>['flow']
const activityPath = (id: string, filter: Category) =>
  'issues/' + encodeURIComponent(id) + '/activity?' + new URLSearchParams({ filter, limit: '10' })

function issueLane(row: Event, issue: FlowNode): FlowLane {
  const isMessage = row.kind === 'routed_message' || row.kind === 'route_request'
  const lane = (nodes: FlowNode[], edges: string[]): FlowLane => ({
    id: row.id, nodes, edges, detail: <div className="issue-row-facts">
      {isMessage ? <MessageFacts row={row}/> : <ActivityFacts row={row}/>}
    </div>,
  })
  if (isMessage) {
    const message: FlowNode = { kind:'message', label:markdownPreview(row.title) || row.messageId || '消息原文未记录',
      href:row.messageId ? viewHref('message',row.messageId) : undefined }
    const status = eventStatusLabel(row.status)
    if (row.kind === 'route_request') {
      return lane([issue, message, { kind:'router', label:'Router', href:viewHref('router',row.messageId) }], ['退回消息','请求路由 · ' + status])
    }
    const sender = actors[row.sender_kind]
    return lane([message,issue], [(sender ? sender + ' ' : '') + '投递 · ' + status])
  }

  const ticket: FlowNode = { kind:'ticket', label:row.title || row.ticketId || 'Ticket', href:row.ticketId ? viewHref('ticket',row.ticketId) : undefined }
  const session: FlowNode = { kind:'session', label:'Ticket Session',
    href:row.sessionBindingId ? recordHref('session-bindings',{ id:row.sessionBindingId }) : undefined }
  const actor: FlowNode = row.sender_kind === 'issue' ? issue : { kind:'state', label:actors[row.sender_kind] || '主体未记录' }
  if (row.kind === 'ticket_reply') {
    const reply: FlowNode = { kind:'reply', label:markdownPreview(row.summary) || '回复', href:recordHref('internal-events',{id:row.eventId}) }
    return lane([ticket,reply,issue], ['提交回复','通知 Issue'])
  }
  const label = eventAction(row.kind, row.sender_kind)
  if (boardAction(row.kind, row.sender_kind)) return lane([actor, row.receiver_kind === 'issue' ? issue : ticket], [label])
  if (row.sender_kind === 'ticket') return lane([ticket,issue], [label])
  if (row.receiver_kind === 'issue') return lane([actor,issue,ticket], [label,'关联 Ticket'])
  if (row.sessionBindingId) return lane([actor,session,ticket], [label,'会话所属 Ticket'])
  return lane([actor,ticket], [label])
}

function IssueFlow({ id, title, filter, activity }: { id: string; title: string; filter: Category; activity: ActivityRead }) {
  // A busy Ticket can occupy the whole mixed page. Each category has its own
  // bounded preview in the combined diagram. A single filter reuses its page.
  const messages = useRecord<Page<Event>>(filter === 'all' ? activityPath(id,'message') : '')
  const tickets = useRecord<Page<Event>>(filter === 'all' ? activityPath(id,'ticket') : '')
  const groups: {name:string; rows?:Event[]; error?:string}[] = []
  const messageRows = filter === 'all' ? messages.data?.items : activity.data
  const ticketRows = filter === 'all' ? tickets.data?.items : activity.data
  const sample: Event[] = []
  if (filter !== 'ticket') {
    groups.push({ name:'消息', rows:messageRows, error:filter === 'all' ? messages.error : activity.error })
    for (const kind of ['routed_message','route_request']) {
      const row = messageRows?.slice(0,10).find(item => item.kind === kind)
      if (row) sample.push(row)
    }
  }
  if (filter !== 'message') {
    groups.push({ name:'Ticket', rows:ticketRows, error:filter === 'all' ? tickets.error : activity.error })
    const recent = ticketRows?.slice(0,10) || []
    if (recent[0]) {
      sample.push(recent[0])
      const otherActions = recent.filter(row => row.kind !== recent[0]!.kind)
      const second = otherActions.find(row => row.kind === 'ticket_reply') || otherActions[0]
      if (second) sample.push(second)
    }
  }
  const states = groups.map(group => {
    if (group.error) return group.name + ' ' + group.error + (group.rows ? ' · 快照已过时' : '') + '，可刷新重试'
    if (!group.rows) return '正在读取' + group.name + '记录…'
    if (!group.rows.length) return '暂无' + group.name + '活动记录'
    return ''
  }).filter(Boolean).join('。')
  const unique = new Map(sample.map(row => [row.id, row]))
  const loaded = [...(messages.data?.items || []), ...(tickets.data?.items || []), ...(activity.data || [])]
  loaded.sort((a, b) => (b.seq ?? 0) - (a.seq ?? 0))
  for (const row of loaded) unique.set(row.id, row)
  if (!unique.size && !activity.loading && !activity.next && groups.every(group => group.rows && !group.error)) return null
  const issue: FlowNode = { kind:'issue', label:title }
  return <PerspectiveFlow title="Issue 活动流程" scope={id + '/' + filter}
    source={{ ...activity, loading: activity.loading || (filter === 'all' && (messages.loading || tickets.loading)) }}
    lanes={[...unique.values()].map(row => issueLane(row,issue))}
    description={'优先展示近期投递、退回和 Ticket 动作，再按读取顺序追加其余活动。' + (unique.size ? states : '')}
    empty={states || '暂无活动记录'}/>
}

function ActivityRow({ row, issueId }: { row: Event; issueId: string }) {
  const [open,setOpen] = useState(false)
  const isMessage = row.kind === 'routed_message' || row.kind === 'route_request'
  const Icon = isMessage ? Mail : CircleDot
  return <li data-kind={row.kind}><details onToggle={e => setOpen(e.currentTarget.open)}>
    <summary><Icon size={17} className={isMessage ? 'issue-msg-icon' : 'issue-ticket-icon'}/>
      <div className="issue-row-text"><div className="issue-row-meta"><time dateTime={row.at} title={row.at}>{formatTime(row.at)}</time>
        <span>{actors[row.sender_kind] || row.sender_kind} · {row.sender_id}</span></div>
        <strong>{eventAction(row.kind, row.sender_kind)}</strong><span className="issue-row-object">{(isMessage ? markdownPreview(row.title) : row.title) || row.ticketId || row.messageId || row.eventId}</span>
        {row.status && <small>{eventStatusLabel(row.status)}</small>}
        {row.summary && <p>{markdownPreview(row.summary)}</p>}
      </div><ChevronDown size={16} className="issue-chevron"/>
    </summary>
    {!!row.traceAssociations?.length && <div className="issue-row-traces"><TraceLinks associations={row.traceAssociations} at={row.at} context={{ issueId, ticketId: row.ticketId, returnTo: currentPath() }}/></div>}
    {open && <div className="issue-row-facts">{isMessage ? <MessageFacts row={row}/> : <ActivityFacts row={row}/>}</div>}
  </details></li>
}

type IssueRecord = WorkbenchRow & {
  pullRequests?: { id: string; canonicalUrl: string; subscriptionId?: string }[]
}

function pullRequestLabel(href: string, id: string) {
  const url = URL.parse(href)
  if (!url) return id
  const pull = url.pathname.match(/^\/([^/]+\/[^/]+)\/pull\/(\d+)\/?$/)
  return pull ? `${pull[1]} #${pull[2]}` : `${url.host} · ${id}`
}

function IssueSidebar({ id, issue, tickets }: {
  id: string; issue: IssueRecord; tickets: ReturnType<typeof usePages<WorkbenchRow>>
}) {
  const binding = useRecord<WorkbenchRow>(issue.sessionBindingId
    ? 'session-bindings/' + encodeURIComponent(issue.sessionBindingId) + '?trace=true'
    : '')
  return <aside className="detail-sidebar" aria-label="Issue 侧栏">
    <SessionAction bindingId={issue.sessionBindingId} issueId={id}/>
    {(tickets.data?.length !== 0 || tickets.error) && <section className="panel issue-subtasks" aria-label="Ticket 子任务">
      <header className="panel-heading"><h2>Ticket 子任务</h2>
        {tickets.data && !tickets.error && <span>{tickets.data.length}</span>}
      </header>
      {tickets.error && <ReadError message={tickets.error} stale={!!tickets.data}/>}
      {!tickets.data && !tickets.error && <p className="empty" role="status">正在读取 Ticket…</p>}
      <ul>{tickets.data?.map(ticket => <li key={ticket.id}>
        <a href={viewHref('ticket', ticket.id, { issueId: id })}>
          <span><strong title={ticket.title}>{ticket.title || ticket.id}</strong>{ticket.title && <small>{ticket.id}</small>}</span>
          <StatusToken compact status={ticket.status}/>
        </a>
      </li>)}</ul>
    </section>}
    <nav className="panel related-resources" aria-label="Issue 关联记录">
      <h2>关联资源</h2>
      <WorkbenchLink kind="outbox" variant="resource" href={recordHref('outbox', { issueId: id })}>渠道回执</WorkbenchLink>
      {!!issue.pullRequests?.length && <details className="issue-acceptance">
        <summary className="resource-toggle">
          <GitPullRequest size={14} aria-hidden="true"/>
          <span>登记的拉取请求（{issue.pullRequests.length}）</span>
          <ChevronRight size={14} aria-hidden="true"/>
        </summary>
        <ul>{issue.pullRequests.map(pr => <li key={pr.id}>
          <WorkbenchLink kind="pullRequest" variant="resource" href={pr.canonicalUrl} title={pr.canonicalUrl}>
            {pullRequestLabel(pr.canonicalUrl, pr.id)}
          </WorkbenchLink>
          <span>{pr.subscriptionId ? '已订阅 · ' + pr.subscriptionId : '已退订'}</span>
        </li>)}</ul></details>}
      <WorkbenchLink kind="metrics" variant="resource" label="查看 Metrics" href={viewHref('metrics', '', { issueId: id, returnTo: currentPath(), metric: 'mcp_rate', groupBy: 'role' })}>Metrics</WorkbenchLink>
      <TraceResource record={binding.data} context={{ issueId: id, returnTo: currentPath() }}/>
    </nav>
  </aside>
}

function IssueDetail({ id, filter, propertiesOnly }: {id: string; filter: keyof typeof categories; propertiesOnly: boolean}) {
  const issue = useRecord<IssueRecord>('issues/' + encodeURIComponent(id))
  const activity = useFlowPages<Event>(propertiesOnly ? '' : activityPath(id,filter))
  const tickets = usePages<WorkbenchRow>('tickets?' + new URLSearchParams({ issueId: id, preview: 'true', order: 'newest', limit: '50' }), maxCollectionPages)
  const t = issue.data
  const error = issue.error && <ReadError message={issue.error} stale={!!t}/>
  const loading = !t && !error && <p className="panel empty" role="status">正在读取 Issue…</p>
  const sidebar = t && <IssueSidebar id={id} issue={t} tickets={tickets}/>
  const body = t && !propertiesOnly && <>
    <IssueFlow id={id} title={t.title || id} filter={filter} activity={activity.flow}/>
    <section className="panel paged-panel" aria-label="活动流">
      <header className="panel-heading"><div className="panel-title"><Activity size={17}/><h2>最近活动</h2></div>
        <nav aria-label="筛选活动" className="issue-filters">
          {(Object.keys(categories) as (keyof typeof categories)[]).map(key =>
            <a key={key} aria-current={key===filter ? 'true' : undefined} href={viewHref('issue',id,key==='all'?{}:{ filter:key })}>{categories[key]}</a>)}
        </nav>
      </header>
      {activity.error && <ReadError message={activity.error} stale={!!activity.data}/>}
      {!activity.data && !activity.error && <p className="empty" role="status">正在读取活动…</p>}
      {activity.data?.length === 0 && !activity.error && <p className="empty">暂无{filter==='all' ? '' : categories[filter]}活动记录</p>}
      <ol className="issue-feed page-body" key={activity.path}>{activity.data?.map(row => <ActivityRow key={row.id} row={row} issueId={id}/>)}</ol>
      {activity.next && <Button variant="ghost" className="load-more" disabled={activity.loading} onClick={activity.more}>加载更多活动</Button>}
    </section>
  </>
  return <ObjectDetail view="issue" id={id} record={t} propertiesOnly={propertiesOnly}
    filter={filter === 'all' ? '' : filter} notice={error || loading} sidebar={sidebar}>
    {body}
  </ObjectDetail>
}

export default function IssueView({ query }: ViewProps) {
  const filter = query.get('filter')
  return <ObjectWorkspace view="issue" query={query}>{(id, propertiesOnly) => <IssueDetail key={id + '/' + propertiesOnly} id={id} filter={filter==='ticket'||filter==='message'?filter:'all'} propertiesOnly={propertiesOnly}/>}</ObjectWorkspace>
}
