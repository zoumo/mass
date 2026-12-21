import WorkbenchLink from './WorkbenchLink'
import { PageSize } from './Pagination'
import { useLayoutEffect, useRef, useState, type MouseEvent, type ReactNode } from 'react'
import { ArrowDownRight, ArrowRight, CheckCheck, CircuitBoard, CornerDownRight, FileCheck2, GitBranch, Layers, Mail, Route, X } from 'lucide-react'
import { eventStatusLabel, messageBody, routeRequestDeliveryLabel, routingResultLabel, sourceLabel, stateLabel, type WorkbenchRow } from '../workbench'
import { StatusToken } from './WorkItemPresentation'
import { MarkdownText } from './StructuredContent'
import { markdownPreview } from './markdownPreview'
import { observerHome, usePages, useRecord, viewHref, type MessageRecord } from './observer'
import { TraceLinks, type TraceAssociation } from './TraceLinks'
import './message-path.css'

type Party = { kind: string, issue_id?: string }
type InternalEvent = {
  event_id: string, kind: string, createdAt: string, sentAt?: string, status: string,
  sender: Party, recipient: Party, issueId?: string, issueTitle?: string, returnedEventId?: string, returned?: boolean,
  traceAssociations?: TraceAssociation[]
  internal_info?: string, refs?: { kind: string, id: string }[]
}
type Ticket = WorkbenchRow & { id: string, issueId: string, issueTitle?: string }
type Reply = { authorKind: string; authorId: string; traceAssociations?: TraceAssociation[]; createdAt?: string; id: string, status: string, preview: string, receipt?: { taskId?: string, errorCode?: string; retryAt?: string; uncertain?: boolean } }
type Selection = { kind: 'channel' | 'core' | 'router' | 'issue' | 'ticket' | 'event', id: string }
type Toggle = (event: MouseEvent<HTMLButtonElement>, kind: Selection['kind'], id?: string) => void

function action(row: InternalEvent) {
  if (row.returnedEventId) return '退回'
  if (row.kind === 'route_request') return '请求路由'
  return row.sender.kind === 'core' ? '直投' : '分发'
}
const historical = (row: InternalEvent) => row.kind === 'routed_message' && (row.returned || row.status === 'superseded')
function partyLabel(party: Party) {
  return ({ core: 'Core', router: 'Router', issue: 'Issue' }[party.kind] || party.kind) + (party.issue_id ? ' · ' + party.issue_id : '')
}
function Fields({ fields }: { fields: [string, ReactNode][] }) {
  return <dl className="path-fields">{fields.map(([label, value]) => <div key={label}><dt>{label}</dt><dd>{value || '未记录'}</dd></div>)}</dl>
}
function PageStatus({ page, name }: { page: ReturnType<typeof usePages>, name: string }) {
  return <>{page.error && <p className="path-error" role="status">{name} · {page.error}{page.data && ' · 快照已过时'}</p>}
    {!page.data && !page.error && <p className="path-muted">正在读取{name}…</p>}
    {page.next && <button className="path-more" onClick={page.more} disabled={page.loading}>加载更多{name}</button>}</>
}
function Node({ kind, id = '', label, selected, toggle }: {
  kind: Exclude<Selection['kind'], 'event'>, id?: string, label: string, selected: Selection | null, toggle: Toggle
}) {
  const icons = { channel: Mail, core: CircuitBoard, router: Route, issue: Layers, ticket: FileCheck2 }
  const Icon = icons[kind]
  return <button type="button" className={'path-node path-' + kind} onClick={e => toggle(e, kind, id)}
    aria-label={kind === 'issue' ? 'Issue ' + label : kind === 'ticket' ? 'Ticket ' + label : label}
    aria-expanded={selected?.kind === kind && selected.id === id} aria-controls="path-selection">
    <Icon size={16} aria-hidden="true"/><span>{(kind === 'issue' || kind === 'ticket') && <small>{kind === 'issue' ? 'Issue ' : 'Ticket '}</small>}{label}</span>
  </button>
}
function Edge({ row, selected, toggle }: { row: InternalEvent, selected: Selection | null, toggle: Toggle }) {
  return <div className="path-edge-trace"><button type="button" className="path-edge" data-event-id={row.event_id}
    aria-controls="path-selection" aria-expanded={selected?.kind === 'event' && selected.id === row.event_id}
    onClick={e => toggle(e, 'event', row.event_id)}>
    <span>{historical(row) ? '历史' + action(row) : action(row)}<ArrowRight size={15}/></span><small>{eventStatusLabel(row.status)}</small>
  </button>{!!row.traceAssociations?.length && <TraceLinks associations={row.traceAssociations} at={row.createdAt}/>}</div>
}

export default function MessagePath({ message }: { message: MessageRecord }) {
  const query = '?messageId=' + encodeURIComponent(message.id) + '&preview=true&trace=true'
  const internalEvents = usePages<InternalEvent>('internal-events' + query + '&limit=20')
  const tickets = usePages<Ticket>('tickets' + query + '&limit=6')
  const replies = usePages<Reply>('outbox' + query + '&limit=6')
  const [selected, select] = useState<Selection | null>(null)
  const trigger = useRef<HTMLButtonElement | null>(null)
  const detail = useRef<HTMLElement | null>(null)
  useLayoutEffect(() => {
    if (!selected || !detail.current) return
    detail.current.focus({ preventScroll: true })
    detail.current.scrollIntoView({ block: 'center' })
  }, [selected])
  function close() { select(null); trigger.current?.focus() }
  const toggle: Toggle = (event, kind, id = '') => {
    if (selected?.kind === kind && selected.id === id) { close(); return }
    trigger.current = event.currentTarget
    select({ kind, id })
  }
  const node = (kind: Exclude<Selection['kind'], 'event'>, label: string, id = '') =>
    <Node kind={kind} id={id} label={label} selected={selected} toggle={toggle}/>
  const edge = (row: InternalEvent) => <Edge row={row} selected={selected} toggle={toggle}/>
  const rows = internalEvents.data || []
  const initial = rows.find(d => d.kind === 'route_request' && d.sender.kind === 'core')
  const targets = rows.filter(row => row.kind === 'routed_message')
  const batches: { sender: string, targets: InternalEvent[] }[] = []
  const latestTarget = new Map<string, string>()
  for (const target of targets) {
    const previous = batches[batches.length - 1]
    if (previous?.sender === target.sender.kind) previous.targets.push(target)
    else batches.push({ sender: target.sender.kind, targets: [target] })
    if (target.issueId) latestTarget.set(target.issueId, target.event_id)
  }
  const returnByOrigin = new Map(rows.filter(row => row.returnedEventId).map(row => [row.returnedEventId!, row]))
  const ticketsByIssue = new Map<string, Ticket[]>()
  for (const ticket of tickets.data || []) {
    const group = ticketsByIssue.get(ticket.issueId) || []
    group.push(ticket)
    ticketsByIssue.set(ticket.issueId, group)
  }
  const evidencedIssues = new Set((message.relations || []).filter(rel => rel.action === 'received').map(rel => rel.issueId))
  for (const row of targets) if (row.issueId) evidencedIssues.add(row.issueId)
  const referenceOnly = [...ticketsByIssue].filter(([id]) => !evidencedIssues.has(id))
  const source = sourceLabel(message.source)
  function references(items: Ticket[]) {
    return <ul className="path-references">{items.map(ticket => <li key={ticket.id}>
      <button className="reference-edge" onClick={e => toggle(e, 'ticket', ticket.id)} aria-controls="path-selection"
        aria-expanded={selected?.kind === 'ticket' && selected.id === ticket.id}><CornerDownRight size={14}/>引用本消息</button>
      {node('ticket', ticket.title || ticket.id, ticket.id)}</li>)}</ul>
  }
  function returned(row: InternalEvent) {
    return <div className="path-return" data-origin-id={row.returnedEventId}>
      <CornerDownRight size={17} aria-label="原事件退回"/>{edge(row)}{node('router', 'Router')}
    </div>
  }
  const inlet = <div className="path-trunk">{node('channel', source)}
    <button className="path-edge" onClick={e => toggle(e, 'core')} aria-controls="path-selection" aria-expanded={selected?.kind === 'core'}>
      <span>{stateLabel(message.acceptance)}<ArrowRight size={15}/></span></button>{node('core', 'Core')}
    {initial && <>{edge(initial)}{node('router', 'Router')}</>}
  </div>
  const inletSender = initial ? 'router' : 'core'
  const routing = message.routing
  const result = routingResultLabel(routing) + (routing?.state === 'ignored' ? ' · ' + (markdownPreview(routing.ignoreReason) || '原因未记录') : '')
  const delivery = routing?.requestStatus && routeRequestDeliveryLabel(routing.requestStatus)
  return <section className="panel paged-panel path-panel" aria-label="消息路径">
    <div className="panel-heading"><div className="panel-title"><GitBranch size={17}/><h2>消息路径</h2></div>
      {routing && <span className={'path-result state-' + routing.state}>{result}</span>}</div>
    <div className="path-sizes">
      <PageSize prefix name="路由事件" page={internalEvents.pagination}/>
      <PageSize prefix name="Ticket 引用" page={tickets.pagination}/>
      <PageSize prefix name="渠道回执" page={replies.pagination}/>
    </div>
    <div className="page-body">
      {delivery && <p className="path-muted path-current-delivery">Internal Event 投递 · {delivery}</p>}
      <div className="path-canvas">
        {batches[0]?.sender !== inletSender && inlet}
        {batches.map((batch, index) => <div className="path-batch" key={batch.targets[0].event_id}>
          <div className="path-sender">{index === 0 && batch.sender === inletSender ? inlet :
            batch.sender === 'router' ? node('router', 'Router') : node('core', 'Core')}</div>
          <ol className="path-branches">{batch.targets.map(row => {
            const issueID = row.recipient.issue_id
            const refs = issueID && latestTarget.get(issueID) === row.event_id && ticketsByIssue.get(issueID)
            const back = returnByOrigin.get(row.event_id)
            return <li key={row.event_id} data-target-event={row.event_id}>
              <div className="path-leg">{edge(row)}{issueID && node('issue', row.issueTitle || issueID, issueID)}</div>
              {back && returned(back)}
              {refs && references(refs)}
            </li>
          })}</ol>
        </div>)}
        {rows.filter(row => row.returnedEventId && !targets.some(target => target.event_id === row.returnedEventId)).map(row =>
          <div className="path-leg" key={row.event_id}>{row.sender.issue_id && node('issue', row.issueTitle || row.sender.issue_id, row.sender.issue_id)}{returned(row)}</div>)}
        <PageStatus page={internalEvents} name="路由事件"/>
        {internalEvents.data?.length === 0 && !internalEvents.next && !internalEvents.error && <p className="path-muted">暂无路由事件记录</p>}
        {internalEvents.data && !internalEvents.next && !internalEvents.error && referenceOnly.length > 0 && <section className="path-unmatched"><h3>引用 · 缺少对应 Issue 事件记录</h3>
          {referenceOnly.map(([id, items]) => <div key={id}>{node('issue', items[0].issueTitle || id, id)}{references(items)}</div>)}</section>}
        <PageStatus page={tickets} name="Ticket 引用"/>
        {tickets.data?.length === 0 && !tickets.error && !tickets.next && <p className="path-muted">尚无 Ticket 引用本消息</p>}
      </div>
      <div className="path-tools"><button onClick={e => toggle(e, 'core')} aria-controls="path-selection" aria-expanded={selected?.kind === 'core'}><CheckCheck size={16}/>Core 接收记录</button></div>
      {selected && <section id="path-selection" className="path-selection" role="region" aria-label="路径详情" tabIndex={-1} ref={detail}
        onKeyDown={event => { if (event.key === 'Escape') { event.preventDefault(); close() } }}>
        <div className="path-detail-title"><h3>{{ core: 'Core 接收记录', channel: '来源渠道', router: 'Router 处理记录', ticket: 'Ticket 引用', issue: '目标 Issue', event: '事件详情' }[selected.kind]}</h3>
          <button onClick={close} aria-label="收起路径详情"><X size={17}/></button></div>
        {selected.kind === 'event' && <InternalEventDetail id={selected.id}/>}
        {selected.kind === 'core' && <Fields fields={[['消息 ID', message.id], ['渠道消息 ID', message.sourceMessageId], ['接收状态', stateLabel(message.acceptance)], ['登记时间', message.receivedAt], ['Thread', message.threadId], ['Trace', <TraceLinks associations={message.traceAssociations} at={message.receivedAt}/>]]}/>}
        {selected.kind === 'channel' && <Fields fields={[['渠道', source], ['渠道消息 ID', message.sourceMessageId], ['原文', messageBody(message)]]}/>}
        {selected.kind === 'router' && <><Fields fields={[['本消息路由状态', result], ['Internal Event 投递', delivery]]}/>
          <WorkbenchLink kind="router" label="查看 Router" href={viewHref('router', message.id)}>Router</WorkbenchLink></>}
        {(selected.kind === 'issue' || selected.kind === 'ticket') && <ObjectDetail kind={selected.kind} id={selected.id} messageID={message.id} references={ticketsByIssue.get(selected.id)} incomplete={Boolean(tickets.next || !tickets.data || tickets.error)}/>}
      </section>}
      {(replies.data?.length || replies.next || replies.error) ? <section className="path-outbox"><h3><ArrowDownRight size={16}/>渠道回执 · {source}</h3>
        {replies.data?.map(row => <details key={row.id}><summary><span>{row.authorKind === 'router' ? 'Router' : 'Issue · ' + row.authorId} · {markdownPreview(row.preview)}</span><b>{row.status === 'sent' ? '渠道已发送' : '渠道 · ' + stateLabel(row.status)}</b></summary>
          <Fields fields={[['Outbox ID', row.id], ['任务 ID', row.receipt?.taskId], ['错误码', row.receipt?.errorCode], ['允许重试时间', row.receipt?.retryAt], ['Trace', <TraceLinks associations={row.traceAssociations} at={row.createdAt}/>]]}/>
          <WorkbenchLink kind="outbox" label="查看渠道回执" href={observerHome + '?view=outbox&id=' + encodeURIComponent(row.id)}>渠道回执</WorkbenchLink>
        </details>)}<PageStatus page={replies} name="渠道回执"/></section> : null}
    </div>
  </section>
}

function InternalEventDetail({ id }: { id: string }) {
  const read = useRecord<InternalEvent>('internal-events/' + encodeURIComponent(id) + '?trace=true')
  const row = read.data
  return <>{read.error && <p className="path-error">{read.error}{row && ' · 快照已过时'}</p>}
    {row ? <Fields fields={[['事件 ID', row.event_id], ['发送方', partyLabel(row.sender)], ['接收方', partyLabel(row.recipient)],
      ['Trace', <TraceLinks associations={row.traceAssociations} at={row.createdAt}/>], ['动作', action(row)], ['Internal Event 投递', eventStatusLabel(row.status)], ['登记时间', row.createdAt], ['受理时间', row.sentAt],
      [row.returnedEventId ? '退回理由' : row.kind === 'routed_message' ? '路由依据' : '内容', row.internal_info && <MarkdownText text={row.internal_info}/>],
      ['内容引用', row.refs?.map(ref => <p key={ref.kind + ref.id}>{ref.kind} · {ref.id}</p>)],
      ...(row.returnedEventId ? [['原事件 ID', row.returnedEventId] as [string, string]] : [])]}/> : !read.error && <p className="path-muted">正在读取事件…</p>}</>
}

function ObjectDetail({ kind, id, messageID, references = [], incomplete }: {
  kind: 'issue' | 'ticket', id: string, messageID: string, references?: Ticket[], incomplete: boolean
}) {
  const read = useRecord<WorkbenchRow>((kind === 'issue' ? 'issues/' : 'tickets/') + encodeURIComponent(id))
  const row = read.data
  return <>{read.error && <p className="path-error">{read.error}{row && ' · 快照已过时'}</p>}
    {row ? <><Fields fields={[['名称', row.title], ['ID', id], ['状态', <StatusToken compact status={row.status}/>], ...(kind === 'ticket'
      ? [['所属 Issue', row.issueId], ['引用消息', messageID]] as [string, ReactNode][]
      : [['引用本消息的 Ticket', references.length ? references.map(ticket => <p key={ticket.id}><WorkbenchLink kind="ticket" variant="object" href={viewHref('ticket', ticket.id)}>{ticket.title}</WorkbenchLink></p>) : incomplete ? '正在核对当前范围' : '暂无引用']] as [string, ReactNode][])]}/>
      <WorkbenchLink kind={kind} label={kind === 'issue' ? '查看此 Issue' : '查看此 Ticket'} href={viewHref(kind, id)}>{kind === 'issue' ? 'Issue' : 'Ticket'}</WorkbenchLink></> : !read.error && <p className="path-muted">正在读取记录…</p>}</>
}
