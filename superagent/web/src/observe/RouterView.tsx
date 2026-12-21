import WorkbenchLink from './WorkbenchLink'
import CopyLink from './CopyLink'
import { MarkdownText } from './StructuredContent'
import { markdownPreview } from './markdownPreview'
import PerspectiveFlow, { type FlowLane, type FlowNode } from './PerspectiveFlow'
import { useLayoutEffect, useRef, useState } from 'react'
import { ChevronDown, ChevronRight, GitBranch, List, Undo2 } from 'lucide-react'
import { Button } from '../components/ui/button'
import { formatTime, messageTitle, eventStatusLabel, routeRequestDeliveryLabel, routingResultLabel, sourceLabel, type Page, type RoutingStatus } from '../workbench'
import { observerHome, navigate, useFlowPages, usePages, useRecord, viewHref, type ViewProps } from './observer'
import { TraceLinks, type TraceAssociation } from './TraceLinks'
import { recordViewHref } from './ObjectContext'
import './router.css'

type RouterMessage = {
  id: string; text: string; source: string; routing: RoutingStatus | null
  activityAt: string; activityId: string; activityKind: string; activitySender: string; activityReason?: string
  returnedEventId?: string; activityIssueId?: string; activityIssueTitle?: string
  targets: { id: string; issueId: string; title?: string; reason?: string; sender: string; status: string }[]
}
type InternalEvent = {
  event_id: string; kind: string; status: string; createdAt: string; sentAt?: string
  sender: { kind: string }; recipient: { kind: string }; issueId?: string
  ticketId?: string; sessionBindingId?: string; returnedEventId?: string; returned: boolean; internal_info?: string; traceAssociations?: TraceAssociation[]
}
function activity(kind: string, returned?: string, sender?: string) {
  if (returned) return '退回'
  if (kind === 'route_request') return '路由请求'
  return sender === 'core' ? '直投' : '分发'
}

function IssueLink({ id, title }: { id: string; title?: string }) {
  return <WorkbenchLink kind="issue" variant="object" href={viewHref('issue', id)}>{title || id}</WorkbenchLink>
}

function EventFacts({ row }: { row: InternalEvent }) {
  return <dl className="router-facts">
    <dt>事件 ID</dt><dd>{row.event_id}</dd>
    <dt>Trace</dt><dd><TraceLinks associations={row.traceAssociations} at={row.createdAt} label={false}/></dd>
    <dt>登记时间</dt><dd><time dateTime={row.createdAt}>{row.createdAt}</time></dd>
    {row.sentAt && <><dt>Session 受理时间</dt><dd><time dateTime={row.sentAt}>{row.sentAt}</time></dd></>}
    {(row.kind === 'routed_message' || row.returnedEventId) && <>
      <dt>{row.returnedEventId ? '退回理由' : row.sender.kind === 'core' ? '直投依据' : '分发理由'}</dt><dd>{row.internal_info ? <MarkdownText text={row.internal_info}/> : '原因未记录'}</dd>
    </>}
  </dl>
}

function OriginalRoutingEvent({ id }: { id: string }) {
  const [open, setOpen] = useState(false)
  const record = useRecord<InternalEvent>(open ? 'internal-events/' + encodeURIComponent(id) + '?trace=true' : '')
  return <div className="router-original">
    <button type="button" aria-expanded={open} onClick={() => setOpen(!open)}><Undo2 size={13}/>原事件 {id}{open ? <ChevronDown size={14}/> : <ChevronRight size={14}/>}</button>
    {open && <div>{record.error && <p role="alert" className="read-error">{record.error}{record.data && ' · 快照已过时'}</p>}
      {record.data ? <EventFacts row={record.data}/> : !record.error && <p>正在读取原事件…</p>}</div>}
  </div>
}

function RouterHistory({ message, copyHref }: { message: RouterMessage; copyHref: string }) {
  const list = usePages<InternalEvent>('internal-events?' + new URLSearchParams({ messageId: message.id, limit: '20', trace: 'true' }))
  return <section className="router-history paged-panel nested-page" aria-label="路由事件记录">
    <div className="router-history-heading">
      <h3>路由事件记录</h3>
      <WorkbenchLink kind="metrics" href={viewHref('metrics', '', { metric: 'mcp_rate', role: 'router' })}>Router 指标</WorkbenchLink>
      <CopyLink href={copyHref}/>
      <WorkbenchLink kind="path" label="查看消息路径" href={viewHref('message', message.id, { threadId: '' })}>消息路径</WorkbenchLink>
    </div>
    {list.error && <p role="alert" className="read-error">{list.error}{list.data && ' · 快照已过时'}</p>}
    {!list.data && !list.error && <p className="empty">正在读取事件…</p>}
    {list.data?.length === 0 && <p className="empty">事件记录缺失</p>}
    <ol className="page-body" key={list.path}>{list.data?.map(row => {
      const action = activity(row.kind, row.returnedEventId, row.sender.kind)
      const title = message.targets.find(t => t.issueId === row.issueId)?.title || (message.activityIssueId === row.issueId ? message.activityIssueTitle : undefined)
      const issue = row.issueId && <IssueLink id={row.issueId} title={title}/>
      const label = (kind: string) => kind === 'issue' ? issue || 'Issue' : kind === 'router' ? 'Router' : kind === 'core' ? 'Core' : kind
      return <li key={row.event_id}>
        <div className="router-event"><strong>{row.kind === 'routed_message' && (row.returned || row.status === 'superseded') ? '历史' + action : action}</strong><span>{label(row.sender.kind)} → {label(row.recipient.kind)}</span><span className="router-status">状态 · {eventStatusLabel(row.status)}{row.returned && ' · 已退回'}</span><span className="router-status">类型 · {row.kind}</span>{row.internal_info && <span className="router-status">摘要 · {markdownPreview(row.internal_info)}</span>}<WorkbenchLink kind="event" label="查看事件记录" href={recordViewHref('internal-events', row.event_id, { messageId: message.id })}>事件记录</WorkbenchLink></div>
        <EventFacts row={row}/>
        {row.returnedEventId && <OriginalRoutingEvent id={row.returnedEventId}/>}
      </li>
    })}</ol>
    {list.next && <Button variant="ghost" size="sm" onClick={list.more} disabled={list.loading}>加载更多事件<ChevronDown/></Button>}
  </section>
}

function routerLanes(row: RouterMessage, limit: string): FlowLane[] {
  const message: FlowNode = { kind: 'message', label: messageTitle({ text: row.text }), href: viewHref('message', row.id) }
  const router: FlowNode = { kind: 'router', label: 'Router', href: viewHref('router', row.id, { limit }) }
  const core: FlowNode = { kind: 'core', label: 'Core' }
  const state = row.routing?.state
  const outcome = routingResultLabel(row.routing)
  const lanes: FlowLane[] = []
  function evidence(id: string, reason?: string) {
    return <div className="router-flow-evidence">
      {reason && <MarkdownText text={reason}/>}
      <WorkbenchLink kind="event" href={observerHome + '?' + new URLSearchParams({ view: 'internal-events', id })}>事件记录 · {id}</WorkbenchLink>
    </div>
  }
  function edge(action: string, reason?: string) {
    const text = markdownPreview(reason) || '原因未记录'
    const chars = Array.from(text)
    return action + ' · ' + (chars.length > 24 ? chars.slice(0, 24).join('') + '…' : text)
  }
  if (row.returnedEventId && row.activityIssueId) {
    const issue: FlowNode = { kind: 'issue', label: row.activityIssueTitle || row.activityIssueId, href: viewHref('issue', row.activityIssueId) }
    lanes.push({ id: row.activityId, nodes: [message, issue, router], edges: ['历史目标', edge('退回', row.activityReason)],
      detail: <>{evidence(row.activityId, row.activityReason)}<OriginalRoutingEvent id={row.returnedEventId}/></> })
  }
  for (const target of row.targets) {
    const direct = target.sender === 'core'
    lanes.push({ id: target.id, nodes: [message, direct ? core : router, { kind: 'issue', label: target.title || target.issueId, href: viewHref('issue', target.issueId) }],
      edges: ['仍有效目标', edge(direct ? '直投' : '分发', target.reason)],
      detail: <><p>Internal Event 投递 · {eventStatusLabel(target.status)}</p>{evidence(target.id, target.reason)}</> })
  }
  // A Message can be pending again while another branch still has an active target.
  if (!row.targets.length || state !== 'routed') {
    const detail = state === 'ignored' ? ' · ' + (markdownPreview(row.routing?.ignoreReason) || '原因未记录') : state === 'routed' ? ' · 目标事件记录缺失' : ''
    lanes.push({ id: row.id + '-outcome', nodes: [message, router, { kind: 'state', label: outcome + detail }], edges: ['进入路由', '当前结果'],
      detail: <div className="router-flow-evidence"><p>最后可核实活动 · {activity(row.activityKind, row.returnedEventId, row.activitySender)}登记 <time dateTime={row.activityAt}>{row.activityAt}</time></p>{evidence(row.activityId)}</div> })
  }
  return lanes
}

function RouterFlow({ list, selected, limit }: { list: ReturnType<typeof useFlowPages<RouterMessage>>; selected?: RouterMessage; limit: string }) {
  const messages = list.flow.data || []
  const shown = selected ? [selected] : messages
  const totals = new Map<string, number>()
  for (const row of messages) {
    const label = routingResultLabel(row.routing)
    totals.set(label, (totals.get(label) || 0) + 1)
  }
  const counts = Array.from(totals, ([label, total]) => label + ' ' + total)
  const scope = selected ? '当前消息' : '按最近活动排序'
  return <div className="router-flow" data-testid="router-flow"><PerspectiveFlow title="Router 处理流程"
    scope={selected ? 'message/' + selected.id : 'all'} source={selected ? undefined : list.flow}
    description={['已载入 ' + messages.length + ' 条消息', ...counts, scope].join(' · ')}
    lanes={shown.flatMap(row => routerLanes(row, limit))}/></div>
}

function RouterRow({ row, open, toggle, copyHref }: { row: RouterMessage; open: boolean; toggle: () => void; copyHref: string }) {
  const action = activity(row.activityKind, row.returnedEventId, row.activitySender)
  const state = row.routing?.state
  return <article className={'router-row' + (open ? ' expanded' : '')} data-message-id={row.id}>
    <div className="router-grid">
      <button className="router-toggle" aria-expanded={open} onClick={toggle}>
        {open ? <ChevronDown size={16}/> : <ChevronRight size={16}/>}<span><small>{sourceLabel(row.source)}</small><strong>{messageTitle({ text: row.text })}</strong></span>
      </button>
      <div><span className={'router-outcome ' + (state || '')}>{routingResultLabel(row.routing)}</span>
        {row.routing?.requestStatus && <p className="router-muted">{routeRequestDeliveryLabel(row.routing.requestStatus)}</p>}</div>
      <div className="router-reasons">
        {state === 'ignored' && <span>{markdownPreview(row.routing?.ignoreReason) || '原因未记录'}</span>}
        {row.returnedEventId && <div className="router-brief"><small>退回{row.activityIssueId && <> · <IssueLink id={row.activityIssueId} title={row.activityIssueTitle}/></>}</small><span>{markdownPreview(row.activityReason) || '原因未记录'}</span></div>}
        {row.targets.map(target => <div key={target.id} className="router-brief"><IssueLink id={target.issueId} title={target.title}/><span>{markdownPreview(target.reason) || '原因未记录'}</span>
          <small>{state === 'pending' && '仍有效目标 · '}投递 · {eventStatusLabel(target.status)}</small></div>)}
        {!row.targets.length && state === 'routed' && <span className="router-muted">目标事件记录缺失</span>}
        {!row.targets.length && !row.returnedEventId && state === 'pending' && <span className="router-muted">等待 Router 选择目标</span>}
      </div>
      <div className="router-time"><small>{action}登记</small><time dateTime={row.activityAt} title={row.activityAt}>{formatTime(row.activityAt)}</time></div>
    </div>
    {open && <RouterHistory message={row} copyHref={copyHref}/>}
  </article>
}

export default function RouterView({ query }: ViewProps) {
  const value = query.get('limit') || ''
  const limit = ['50', '100'].includes(value) ? value : '20'
  const selected = query.get('id') || ''
  const copyHref = viewHref('router', selected, { limit: value })
  const path = 'messages?view=router&limit=' + limit
  // Keep the diagram on its original cursor chain when the list changes limit.
  const flowLimit = history.state?.observerRouterFlowLimit || limit
  const flowPath = 'messages?view=router&limit=' + flowLimit
  useLayoutEffect(() => {
    history.replaceState({ ...history.state, observerRouterFlowLimit: flowLimit }, '')
  }, [flowLimit])
  const shared = useFlowPages<RouterMessage>(flowPath, 'independent')
  const resized = usePages<RouterMessage>(path === flowPath ? '' : path)
  const list = path === flowPath ? shared : resized
  const onPage = list.data?.find(row => row.id === selected)
  const selectedRecord = useRecord<Page<RouterMessage>>(selected && (list.data || list.error) && !onPage ? 'messages?view=router&includeDirect=true&messageId=' + encodeURIComponent(selected) : '')
  const scroll = useRef<HTMLDivElement>(null)
  const restored = useRef('')
  useLayoutEffect(() => {
    if (!list.data || !scroll.current || restored.current === path) return
    scroll.current.scrollTop = history.state?.observerScroll?.[path] || 0
    restored.current = path
  }, [list.data, path])
  const lastSelected = useRef<RouterMessage | undefined>(undefined)
  const currentSelection = onPage || selectedRecord.data?.items[0]
  useLayoutEffect(() => {
    if (currentSelection) lastSelected.current = currentSelection
  }, [currentSelection])
  const pinned = !onPage && (currentSelection || (!selectedRecord.data && lastSelected.current?.id === selected ? lastSelected.current : undefined))
  const rows = pinned ? [pinned, ...list.data || []] : list.data || []
  function toggle(id: string) {
    navigate(viewHref('router', id === selected ? '' : id, { limit }))
  }
  const flowSelection = selected ? rows.find(row => row.id === selected) : undefined
  const showFlow = selected ? Boolean(flowSelection) : Boolean(shared.flow.data?.length || shared.flow.next)
  return <div className="router-workspace">
    {showFlow && <RouterFlow list={shared} selected={flowSelection} limit={limit}/>}
    <section className="panel paged-panel router-panel" aria-label="最近路由消息">
    <header className="panel-heading"><div className="panel-title"><GitBranch size={17}/><h2>最近路由消息</h2></div>
      <label className="page-size">每页<select aria-label="最近路由消息每页条数" value={limit} onChange={event => {
        const size = event.target.value
        const params = new URLSearchParams(query)
        params.set('limit', size)
        navigate(viewHref('router') + '?' + params, 'messages?view=router&limit=' + size)
      }}>
        {[20, 50, 100].map(size => <option key={size} value={size}>{size} 条</option>)}
      </select></label>
    </header>
    <div className="router-columns router-grid" aria-hidden="true"><span>消息</span><span>当前结果</span><span>目标与理由</span><span>最近活动</span></div>
    {list.error && <p role="alert" className="read-error">{list.error}{list.data && ' · 快照已过时'}</p>}
    {selectedRecord.error && <p role="alert" className="read-error">{selectedRecord.error}{selectedRecord.data && ' · 快照已过时'}</p>}
    {selectedRecord.data?.items.length === 0 && <p className="empty">此消息的 Router 记录缺失</p>}
    <div className="object-scroll page-body router-scroll" ref={scroll} onScroll={event => {
      history.replaceState({ ...history.state, observerScroll: { ...history.state?.observerScroll, [path]: event.currentTarget.scrollTop } }, '')
    }}>
      {!list.data && !list.error && <p className="empty">正在读取路由消息…</p>}
      {list.data?.length === 0 && <p className="empty">暂无交给 Router 的消息</p>}
      {rows.map(row => <RouterRow row={row} key={row.id} open={selected === row.id} toggle={() => toggle(row.id)} copyHref={copyHref}/>)}
      {list.next && <Button variant="ghost" className="load-more" disabled={list.loading} onClick={list.more}>加载更多消息<ChevronDown/></Button>}
    </div>
    {list.data && <footer className="list-footer"><List size={14}/>已显示 {list.data.length} 条消息</footer>}
  </section></div>
}
