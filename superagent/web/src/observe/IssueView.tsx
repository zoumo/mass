import CopyLink from './CopyLink'
import { useState, type ReactNode } from 'react'
import { Activity, ChevronDown, CircleDot, Mail } from 'lucide-react'
import { Button } from '../components/ui/button'
import { StatusToken, TypeLabel } from './WorkItemPresentation'
import { formatTime, eventStatusLabel, messageBody, sourceLabel, type Page, type WorkbenchRow } from '../workbench'
import ObjectWorkspace from './ObjectWorkspace'
import { ObjectAvatar } from './ConversationCard'
import PerspectiveFlow, { type FlowLane, type FlowNode } from './PerspectiveFlow'
import { observerHome, sessionChatHref, usePages, useRecord, useRefresh, viewHref, type ViewProps } from './observer'
import { contextHref, currentPath } from './ObjectContext'
import EventFacts, { eventAction, type EventContent } from './EventFacts'
import StructuredContent from './StructuredContent'
import { TraceLinks, type TraceAssociation } from './TraceLinks'
import './issue.css'

type Event = EventContent & {
  id: string; kind: string; at: string; traceAssociations?: TraceAssociation[]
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
      {typeof reason === 'string' && <Fact label={row.kind === 'route_request' ? '退回原因' : '路由依据'}>{reason}</Fact>}
      {message.data && <><Fact label="来源">{sourceLabel(message.data.source)}</Fact>
        <Fact label="消息原文"><pre>{messageBody(message.data) || '未记录正文'}</pre></Fact></>}
    </dl>
    {(internalEvent.loading && !internalEvent.data || row.messageId && message.loading && !message.data) && <p>正在读取详情…</p>}
    <div className="issue-links">
      {row.messageId && (message.data || !message.loading || !online) &&
        <a href={viewHref('message', row.messageId, { threadId: message.data?.threadId || '' })}>查看此消息 →</a>}
      {row.returnedEventId && <a href={recordHref('internal-events',{ id: row.returnedEventId })}>查看原事件 →</a>}
      <a href={recordHref('internal-events',{ id: row.eventId })}>事件记录 →</a>
    </div>
  </>
}

function ActivityFacts({ row }: { row: Event }) {
  return <>
    <p>{row.sender_id} → {row.receiver_id}</p>
    {(row.kind === 'ticket_completed' || row.kind === 'issue_completed') && <strong>验收证据</strong>}
    <EventFacts event={row}/>
    <div className="issue-links">
      {row.ticketId && <a href={viewHref('ticket', row.ticketId)}>查看 Ticket →</a>}
      {row.sessionBindingId && <a href={recordHref('session-bindings',{ id:row.sessionBindingId })}>查看 Session →</a>}
      <a href={recordHref('internal-events',{ id: row.eventId })}>查看事件 →</a>
    </div>
  </>
}

type Category = keyof typeof categories
type ActivityRead = { data?: Event[]; error?: string }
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
    const message: FlowNode = { kind:'message', label:row.title || row.messageId || '消息原文未记录',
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
    const reply: FlowNode = { kind:'reply', label:row.summary || '回复', href:recordHref('internal-events',{id:row.eventId}) }
    return lane([ticket,reply,issue], ['提交回复','通知 Issue'])
  }
  const label = eventAction(row.kind, row.sender_kind)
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
  const issue: FlowNode = { kind:'issue', label:title }
  return <PerspectiveFlow title="Issue 活动流程" lanes={sample.map(row => issueLane(row,issue))}
    description={'每类取最近 10 条，展示最近的投递、退回和最多两项 Ticket 动作。更早的记录可在活动流中翻页。' + (sample.length ? states : '')}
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
        <strong>{eventAction(row.kind, row.sender_kind)}</strong><span className="issue-row-object">{row.title || row.ticketId || row.messageId || row.eventId}</span>
        {row.status && <small>{eventStatusLabel(row.status)}</small>}
        {row.summary && <p>{row.summary}</p>}
      </div><ChevronDown size={16} className="issue-chevron"/>
    </summary>
    <div className="issue-row-traces"><TraceLinks associations={row.traceAssociations} at={row.at} context={{ issueId, ticketId: row.ticketId, returnTo: currentPath() }}/></div>
    {open && <div className="issue-row-facts">{isMessage ? <MessageFacts row={row}/> : <ActivityFacts row={row}/>}</div>}
  </details></li>
}

type IssueRecord = WorkbenchRow & {
  pullRequests?: { id: string; canonicalUrl: string; subscriptionId?: string }[]
}

function IssueProperties({ id, issue }: { id: string; issue: IssueRecord }) {
  const updated = issue.updatedAt || issue.createdAt
  return <aside className="panel detail-properties" aria-label="Issue 属性">
    <h2>属性与观测</h2>
    <dl>
      {issue.status && <><dt>状态</dt><dd><StatusToken compact status={issue.status}/></dd></>}
      {typeof issue.workspace === 'string' && issue.workspace && <><dt>项目</dt><dd>{issue.workspace}</dd></>}
      {updated && <><dt>最近活动</dt><dd>{formatTime(updated)}</dd></>}
    </dl>
    <div className="detail-property-links">
      <a href={sessionChatHref('issue', id)}>打开 Issue Session →</a>
      <a href={contextHref('sessions', '', { issueId: id, group: 'issue' }, currentPath())}>在 Sessions 中查看 →</a>
      <a href={viewHref('metrics', '', { issueId: id, returnTo: currentPath(), metric: 'mcp_rate', groupBy: 'role' })}>查看 Metrics →</a>
      {issue.sessionBindingId && <a href={recordHref('session-bindings', { id: issue.sessionBindingId })}>执行日志 →</a>}
      {issue.pullRequests?.map(pr => <a key={pr.id} href={pr.canonicalUrl}>外部 PR →</a>)}
    </div>
  </aside>
}

function IssueDetail({ id, filter, propertiesOnly }: {id: string; filter: keyof typeof categories; propertiesOnly: boolean}) {
  const issue = useRecord<IssueRecord>('issues/' + encodeURIComponent(id))
  const activity = usePages<Event>(propertiesOnly ? '' : activityPath(id,filter))
  const tickets = usePages<WorkbenchRow>(propertiesOnly ? '' : 'tickets?' + new URLSearchParams({ issueId: id, preview: 'true', order: 'newest', limit: '50' }))
  const t = issue.data
  const error = issue.error && <ReadError message={issue.error} stale={!!t}/>
  const loading = !t && !error && <p className="panel empty" role="status">正在读取 Issue…</p>
  const properties = t && <IssueProperties id={id} issue={t}/>
  if (propertiesOnly) return <div className="object-properties-page">{error}{loading}{properties}</div>
  return <article aria-label="当前 Issue" className="message-detail issue-detail">
    <div className="detail-main">
    <div className="detail-page-breadcrumb"><a href={viewHref('board')}>看板</a><span>/</span><span>Issue</span><span>/</span><strong>{id}</strong></div>
    {error}
    {loading}
    {t && <section className="panel detail-body">
      <div className="source-line"><ObjectAvatar kind="issue" label="Issue" href={sessionChatHref('issue', id)} title="与 Issue Session 对话"/>
        <TypeLabel kind="issue"/><StatusToken compact status={t.status}/><CopyLink href={viewHref('issue', id, {filter: filter==='all' ? '' : filter})}/></div>
      <h2 tabIndex={-1}>{t.title || id}</h2>
      {t.summary && <section aria-label="当前摘要"><h3>摘要</h3><StructuredContent content={t.summary}/></section>}
      {t.statusContent && <section aria-label="状态说明"><h3>状态说明</h3><StructuredContent content={t.statusContent}/></section>}
      <nav className="issue-links" aria-label="Issue 关联记录">
        <a href={viewHref('ticket','',{ issueId:id })}>所属 Ticket →</a>
        <a className="mobile-properties-link" href={viewHref('issue', id, { filter: filter === 'all' ? '' : filter, panel: 'properties', returnTo: currentPath() })}>查看属性与观测 →</a>
        {t.sessionBindingId && <a href={recordHref('session-bindings',{id:t.sessionBindingId})}>查看 Session →</a>}
        <a href={recordHref('outbox',{issueId:id})}>渠道回执 →</a>
      </nav>
      {!!t.pullRequests?.length && <details className="issue-acceptance"><summary>登记的拉取请求（{t.pullRequests.length}）</summary>
        <ul>{t.pullRequests.map(pr => <li className="issue-links" key={pr.id}>
          <a href={pr.canonicalUrl}>{pr.canonicalUrl}</a>
          <span>{pr.subscriptionId ? '已订阅 · ' + pr.subscriptionId : '已退订'}</span>
        </li>)}</ul></details>}
    </section>}
    <IssueFlow id={id} title={t?.title || id} filter={filter} activity={activity}/>
    <section className="panel issue-subtasks" aria-label="Ticket 子任务">
      <header className="panel-heading"><h2>Ticket 子任务</h2>
        {tickets.data && <span>{tickets.next && '已加载 '}{tickets.data.length}</span>}
      </header>
      {tickets.error && <ReadError message={tickets.error} stale={!!tickets.data}/>}
      {!tickets.data && !tickets.error && <p className="empty">正在读取 Ticket…</p>}
      <ul>{tickets.data?.map(ticket => <li key={ticket.id}><a href={viewHref('ticket', ticket.id, { issueId: id })}><span><strong>{ticket.title || ticket.id}</strong><small>{ticket.id}</small></span><StatusToken compact status={ticket.status}/></a></li>)}</ul>
      {tickets.next && <Button variant="ghost" className="load-more" disabled={tickets.loading} onClick={tickets.more}>加载更多子任务</Button>}
      {tickets.data?.length === 0 && !tickets.next && !tickets.error && <p className="empty">暂无 Ticket 子任务</p>}
    </section>
    <section className="panel" aria-label="活动流">
      <header className="panel-heading"><div className="panel-title"><Activity size={17}/><h2>最近活动</h2></div>
        <nav aria-label="筛选活动" className="issue-filters">
          {(Object.keys(categories) as (keyof typeof categories)[]).map(key =>
            <a key={key} aria-current={key===filter ? 'true' : undefined} href={viewHref('issue',id,key==='all'?{}:{ filter:key })}>{categories[key]}</a>)}
        </nav>
      </header>
      {activity.error && <ReadError message={activity.error} stale={!!activity.data}/>}
      {!activity.data && !activity.error && <p className="empty">正在读取活动…</p>}
      {activity.data?.length === 0 && !activity.error && <p className="empty">暂无{filter==='all' ? '' : categories[filter]}活动记录</p>}
      <ol className="issue-feed">{activity.data?.map(row => <ActivityRow key={row.id} row={row} issueId={id}/>)}</ol>
      {activity.next && <Button variant="ghost" className="load-more" disabled={activity.loading} onClick={activity.more}>加载更多活动</Button>}
    </section>
    </div>
    {properties}
  </article>
}

export default function IssueView({ query }: ViewProps) {
  const filter = query.get('filter')
  return <ObjectWorkspace view="issue" query={query}>{(id, propertiesOnly) => <IssueDetail key={id + '/' + propertiesOnly} id={id} filter={filter==='ticket'||filter==='message'?filter:'all'} propertiesOnly={propertiesOnly}/>}</ObjectWorkspace>
}
