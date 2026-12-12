import CopyLink from './CopyLink'
import { useState, type ReactNode } from 'react'
import { Activity, ChevronDown, CircleDot, Mail } from 'lucide-react'
import { Button } from '../components/ui/button'
import { formatTime, eventStatusLabel, messageBody, sourceLabel, stateLabel, type Page, type WorkbenchRow } from '../workbench'
import ObjectWorkspace from './ObjectWorkspace'
import { ObjectAvatar } from './ConversationCard'
import PerspectiveFlow, { type FlowLane, type FlowNode } from './PerspectiveFlow'
import { observerHome, reportPath, reportHref, sessionChatHref, usePages, useRecord, useRefresh, viewHref, type ViewProps } from './observer'
import StructuredContent, { type StructuredBody } from './StructuredContent'
import { TraceLinks, type TraceAssociation } from './TraceLinks'
import './issue.css'

const actions = {
  routed_message: '投往 Issue', route_request: 'Issue 退回', ticket_created: '创建 Ticket',
  ticket_session_started: '启动 Ticket Session', goal_notification: '通知 Ticket Session 当前目标版本',
  ticket_session_update: '通知 Ticket Session 继续', context_supplement: '补充 Ticket Session 上下文',
  report_submitted: '提交报告', blocker_resolved: '解除阻塞', completion: '业务验收',
  cancellation: '取消 Ticket', reopening: '重开 Ticket', ticket_snapshot: '已保存的 Ticket 状态',
} as const

type Event = {
  id: string; kind: keyof typeof actions; at: string; actor?: string; traceAssociations?: TraceAssociation[]
  title?: string; ticketId?: string; messageId?: string; sessionBindingId?: string; reportId?: string
  eventId?: string; returnedEventId?: string; blockerId?: string
  summary?: string; status?: string; ticketStatus?: string; goalRevision?: number; historical?: boolean
}
type Detail = WorkbenchRow & {
  details?: string; evidence?: string[]; current?: boolean; resolvedBlockers?: {
    id: string; reason: string; resolution?: { at: string; reason: string; messageId?: string }
  }[]
  body?: string
  content?: StructuredBody
  sentAt?: string
}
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
  const internalEvent = useRecord<Detail>('internal-events/' + encodeURIComponent(row.eventId!))
  const message = useRecord<Detail>(row.messageId ? 'messages/' + encodeURIComponent(row.messageId) : '')
  const { online } = useRefresh()
  const reason = internalEvent.data?.body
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
      <a href={recordHref('internal-events',{ id: row.eventId! })}>事件记录 →</a>
    </div>
  </>
}

function TicketFacts({ row }: { row: Event }) {
  const notification = ['goal_notification','ticket_session_update','context_supplement'].includes(row.kind)
  const collection = row.reportId ? 'reports' : row.kind === 'ticket_session_started' ? 'session-bindings' : notification ? 'internal-events' : 'tickets'
  const id = row.kind === 'ticket_session_started' ? row.sessionBindingId : notification ? row.eventId : row.ticketId
  const path = row.reportId ? row.ticketId && reportPath(row.ticketId, row.reportId) : id && collection + '/' + encodeURIComponent(id)
  const detail = useRecord<Detail>(path || '')
  const data = detail.data
  const currentReport = data?.current ?? (row.historical ? false : undefined)
  const change = row.kind === 'completion' ? data?.completion : row.kind === 'cancellation' ? data?.cancellation : row.kind === 'reopening' ? data?.reopening : undefined
  const changeTime = change && ('completedAt' in change ? change.completedAt : change.at)
  const blocker = data?.resolvedBlockers?.find(item => item.id === row.blockerId && item.resolution?.at === row.at)
  return <>
    {detail.error && <ReadError message={detail.error} stale={!!data}/>}
    {!data && !detail.error && <p>正在读取详情…</p>}
    <dl>
      <Fact label={row.kind === 'ticket_snapshot' ? '快照时间' : '记录时间'}>{row.at}</Fact>
      {row.sessionBindingId && <Fact label="SessionBinding">{row.sessionBindingId}</Fact>}
      {row.goalRevision && <Fact label="记录的目标版本">{row.goalRevision}</Fact>}
      {currentReport !== undefined && <Fact label="报告状态">{currentReport ? '当前报告' : '历史报告'}</Fact>}
      {row.summary && <Fact label="报告摘要">{data?.summary || row.summary}</Fact>}
      {data?.details && <Fact label="报告详情">{data.details}</Fact>}
      {data?.evidence?.length ? <Fact label="报告证据">{data.evidence.join('\n')}</Fact> : null}
      {data?.startup?.status && <Fact label="启动事件">{eventStatusLabel(data.startup.status)}</Fact>}
      {notification && data && <><Fact label="通知事件">{eventStatusLabel(data.status)}</Fact>
        {data.content && <Fact label="补充说明"><StructuredContent content={data.content}/></Fact>}</>}
      {change && changeTime === row.at && <><Fact label="依据">{change.reason}</Fact>
        {'evidence' in change && <Fact label="验收证据">{change.evidence.join('\n')}</Fact>}</>}
      {blocker?.resolution && <><Fact label="原阻塞">{blocker.reason}</Fact><Fact label="解除依据">{blocker.resolution.reason}</Fact></>}
      {collection === 'tickets' && data && <><Fact label="Ticket 当前状态">{stateLabel(data.status)}</Fact>
        {data.goal && <Fact label={'当前目标' + (data.goalRevision ? ' · 版本 ' + data.goalRevision : '')}>{data.goal}</Fact>}
        {data.blockers?.map(block => <Fact key={block.id} label={block.kind === 'dependency' ? '当前依赖阻塞' : '当前人工阻塞'}>
          {block.reason} {block.dependencyTicketId && <a href={viewHref('ticket',block.dependencyTicketId)}>查看依赖 Ticket →</a>}
        </Fact>)}</>}
    </dl>
    <div className="issue-links">
      <a href={viewHref('ticket',row.ticketId)}>查看此 Ticket →</a>
      {row.reportId && row.ticketId && <a href={reportHref(row.ticketId, row.reportId)}>查看报告 →</a>}
      {row.sessionBindingId && <a href={recordHref('session-bindings',{ id: row.sessionBindingId })}>查看 SessionBinding →</a>}
      {row.eventId && <a href={recordHref('internal-events',{ id: row.eventId })}>查看事件 →</a>}
      {blocker?.resolution?.messageId && <a href={viewHref('message',blocker.resolution.messageId)}>解除依据消息 →</a>}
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
      {isMessage ? <MessageFacts row={row}/> : <TicketFacts row={row}/>}
    </div>,
  })
  if (isMessage) {
    const message: FlowNode = { kind:'message', label:row.title || row.messageId || '消息原文未记录',
      href:row.messageId ? viewHref('message',row.messageId) : undefined }
    const status = eventStatusLabel(row.status)
    if (row.kind === 'route_request') {
      return lane([issue, message, { kind:'router', label:'Router', href:viewHref('router',row.messageId) }], ['退回消息','请求路由 · ' + status])
    }
    const sender = actors[row.actor || '']
    return lane([message,issue], [(sender ? sender + ' ' : '') + '投递 · ' + status])
  }

  const ticket: FlowNode = { kind:'ticket', label:row.title || row.ticketId || 'Ticket', href:row.ticketId ? viewHref('ticket',row.ticketId) : undefined }
  const session: FlowNode = { kind:'session', label:'Ticket Session',
    href:row.sessionBindingId ? recordHref('session-bindings',{ id:row.sessionBindingId }) : undefined }
  const actor: FlowNode = row.actor === 'issue' ? issue : { kind:'state', label:actors[row.actor || ''] || '主体未记录' }
  if (row.kind === 'report_submitted') {
    const report: FlowNode = { kind:'report', label:row.summary || '报告', href:row.reportId && row.ticketId ? reportHref(row.ticketId, row.reportId) : undefined }
    return lane([session,report,ticket], ['提交报告','报告所属 Ticket'])
  }
  if (row.kind === 'ticket_snapshot') {
    return lane([ticket,{ kind:'state', label:stateLabel(row.ticketStatus) }], ['快照状态'])
  }
  if (row.sessionBindingId) {
    const label = row.kind === 'goal_notification' && row.goalRevision ? '通知目标版本 ' + row.goalRevision : actions[row.kind]
    return lane([actor,session,ticket], [label,'会话所属 Ticket'])
  }
  return lane([actor,ticket], [actions[row.kind]])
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
      const second = otherActions.find(row => row.kind === 'report_submitted') || otherActions[0]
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

function ActivityRow({ row }: { row: Event }) {
  const [open,setOpen] = useState(false)
  const isMessage = row.kind === 'routed_message' || row.kind === 'route_request'
  const Icon = isMessage ? Mail : CircleDot
  return <li data-kind={row.kind}><details onToggle={e => setOpen(e.currentTarget.open)}>
    <summary><Icon size={17} className={isMessage ? 'issue-msg-icon' : 'issue-ticket-icon'}/>
      <div className="issue-row-text"><div className="issue-row-meta"><time dateTime={row.at} title={row.at}>{formatTime(row.at)}</time>
        <span>{row.kind === 'ticket_snapshot' ? '当前快照' : actors[row.actor || ''] || '主体未记录'}</span></div>
        <strong>{actions[row.kind]}</strong><span className="issue-row-object">{row.title || row.ticketId || row.messageId || row.eventId}</span>
        {row.status && <small>{eventStatusLabel(row.status)}</small>}{row.ticketStatus && <small>{stateLabel(row.ticketStatus)}</small>}
        {row.summary && <p>{row.summary}</p>}
      </div><ChevronDown size={16} className="issue-chevron"/>
    </summary>
    <div className="issue-row-traces"><TraceLinks associations={row.traceAssociations} at={row.at}/></div>
    {open && <div className="issue-row-facts">{isMessage ? <MessageFacts row={row}/> : <TicketFacts row={row}/>}</div>}
  </details></li>
}

type IssueRecord = WorkbenchRow & {
  pullRequests?: { id: string; canonicalUrl: string }[]
}

function IssueDetail({ id, filter }: {id: string; filter: keyof typeof categories}) {
  const issue = useRecord<IssueRecord>('issues/' + encodeURIComponent(id))
  const activity = usePages<Event>(activityPath(id,filter))
  const t = issue.data
  return <article aria-label="当前 Issue" className="message-detail issue-detail">
    {issue.error && <ReadError message={issue.error} stale={!!t}/>}
    {t ? <section className="panel detail-body">
      <div className="source-line"><ObjectAvatar kind="issue" label="Issue" href={sessionChatHref('issue', id)} title="与 Issue Session 对话"/>
        <span className="source-tag">Issue</span><span>{stateLabel(t.status)}</span><CopyLink href={viewHref('issue', id, {filter: filter==='all' ? '' : filter})}/></div>
      <h2 tabIndex={-1}>{t.title || id}</h2>
      <p className="issue-goal"><span className="issue-goal-label">目标</span>{t.goal || '目标未记录'}</p>
      {t.completion && <details className="issue-acceptance"><summary>Issue 业务验收</summary>
        <p>{t.completion.reason}</p>{t.completion.evidence?.map((ref,i) => <p key={i}>{ref}</p>)}</details>}
      <nav className="issue-links" aria-label="Issue 关联记录">
        <a href={viewHref('ticket','',{ issueId:id })}>所属 Ticket →</a>
        {t.sessionBindingId && <a href={recordHref('session-bindings',{id:t.sessionBindingId})}>查看 Session →</a>}
        <a href={recordHref('outbox',{issueId:id})}>渠道回执 →</a>
      </nav>
      {!!t.pullRequests?.length && <details className="issue-acceptance"><summary>关注的拉取请求（{t.pullRequests.length}）</summary>
        <ul>{t.pullRequests.map(pr => <li className="issue-links" key={pr.id}><a href={pr.canonicalUrl}>{pr.canonicalUrl}</a></li>)}</ul></details>}
    </section> : !issue.error && <p className="panel empty">正在读取 Issue…</p>}
    <IssueFlow id={id} title={t?.title || id} filter={filter} activity={activity}/>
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
      <ol className="issue-feed">{activity.data?.map(row => <ActivityRow key={row.id} row={row}/>)}</ol>
      {activity.next && <Button variant="ghost" className="load-more" disabled={activity.loading} onClick={activity.more}>加载更多活动</Button>}
    </section>
  </article>
}

export default function IssueView({ query }: ViewProps) {
  const filter = query.get('filter')
  return <ObjectWorkspace view="issue" query={query}>{id => <IssueDetail key={id} id={id} filter={filter==='ticket'||filter==='message'?filter:'all'}/>}</ObjectWorkspace>
}
