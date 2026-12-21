import { useLayoutEffect, useMemo, useRef, type MouseEvent } from 'react'
import { Layers3, Search, Ticket } from 'lucide-react'
import { formatTime, type WorkbenchRow } from '../workbench'
import { navigate, usePages, viewHref, type ViewProps } from './observer'
import { currentPath } from './ObjectContext'
import { StatusToken, TypeLabel } from './WorkItemPresentation'
import './board.css'

type Item = WorkbenchRow & { id: string; title: string; status: string; createdAt: string; updatedAt?: string; issueId?: string }
type Parent = Pick<Item, 'id' | 'title'>
type WorkItem = Item & { type: 'issue' | 'ticket'; parent?: Parent }
type TicketStats = { total: number; completed: number }

type BoardPosition = {
  path: string
  card: string
  left: number
  tops: number[]
}

function rememberCard(event: MouseEvent<HTMLDivElement>) {
  const card = (event.target as Element).closest('a')
  if (!card || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return
  const container = event.currentTarget
  const observerBoard: BoardPosition = {
    path: currentPath(),
    card: card.pathname + card.search,
    left: container.scrollLeft,
    tops: Array.from(container.querySelectorAll('.lane-items, .board-column-items'), lane => lane.scrollTop),
  }
  // navigate copies this entry into the detail, including subsequent parent and Session visits.
  history.replaceState({ ...history.state, observerBoard }, '')
}

// Bound each poll even if Core keeps returning distinct cursors without a final page.
const maxBoardPages = 1000

const lanes = [
  { status: 'active', label: '进行中' },
  { status: 'blocked', label: '已阻塞' },
  { status: 'completed', label: '已完成' },
  { status: 'canceled', label: '已取消' },
]

function Card({ item, ticketCount, completedTickets }: { item: WorkItem; ticketCount?: number; completedTickets?: number }) {
  const href = viewHref(item.type, item.id)
  const progress = item.type === 'issue' && ticketCount ? Math.round(((completedTickets || 0) / ticketCount) * 100) : 0
  return <a className={'board-card board-card-' + item.type} href={href} data-status={item.status}>
    <div className="board-card-top"><TypeLabel kind={item.type}/><StatusToken compact status={item.status}/></div>
    <h3>{item.title || item.id}</h3>
    <div className="board-card-meta"><code>{item.id}</code><time dateTime={item.updatedAt || item.createdAt}>{formatTime(item.updatedAt || item.createdAt)}</time></div>
    {item.type === 'ticket' && item.parent && <p className="board-parent"><Layers3 size={14}/> {item.parent.title || item.parent.id}</p>}
    {item.type === 'issue' && ticketCount !== undefined && <div className="board-progress" aria-label={`${completedTickets || 0} 个 Ticket 已完成，共 ${ticketCount} 个`}><span><Ticket size={14}/> {ticketCount} 个 Ticket</span><strong>{progress}%</strong><i><b style={{ width: `${progress}%` }}/></i></div>}
  </a>
}

function LaneCard({ item, stats }: { item: WorkItem; stats?: TicketStats }) {
  const timestamp = item.updatedAt || item.createdAt
  return <a className="lane-card" href={viewHref(item.type, item.id)}>
    <div className="board-card-top">
      <TypeLabel kind={item.type}/>
      <StatusToken compact status={item.status}/>
    </div>
    <span className="lane-card-id">{item.id.toUpperCase()}</span>
    <strong className="lane-card-title">{item.title || item.id}</strong>
    {item.parent && <span className="lane-card-parent">属于 {item.parent.title || item.parent.id}</span>}
    <span className="lane-card-footer">
      {stats
        ? <span aria-label={`${stats.completed} 个 Ticket 已完成，共 ${stats.total} 个`}>{stats.completed}/{stats.total}</span>
        : <time dateTime={timestamp}>{formatTime(timestamp)}</time>}
    </span>
  </a>
}

function Lane({ status, label, items, ticketStats, incomplete }: {
  status: string
  label: string
  items: WorkItem[]
  ticketStats: Map<string, TicketStats>
  incomplete: boolean
}) {
  const heading = 'lane-' + status
  return <section className="board-lane" aria-labelledby={heading}>
    <header>
      <h2 id={heading}><span className={'lane-marker lane-marker-' + status} aria-hidden="true"/>{label}</h2>
      <span>{incomplete && !items.length ? '—' : items.length}</span>
    </header>
    <div className="lane-items">
      {items.map(item => <LaneCard
        key={item.type + '-' + item.id}
        item={item}
        stats={item.type === 'issue' ? ticketStats.get(item.id) : undefined}
      />)}
    </div>
  </section>
}

export default function BoardView({ query }: ViewProps) {
  const showCompleted = query.get('completed') !== '0'
  const mode = query.get('filter') || 'current'
  const search = query.get('search') || ''
  const legacy = query.get('prototype') === 'legacy'
  const autoPageLimit = legacy ? undefined : maxBoardPages
  const issues = usePages<Item>('issues?limit=100&order=newest&preview=true', autoPageLimit)
  const tickets = usePages<Item>('tickets?limit=100&order=newest&preview=true', autoPageLimit)
  const issueRows = issues.data || []
  const ticketRows = tickets.data || []
  const issueById = new Map(issueRows.map(issue => [issue.id, issue]))
  const parentForTicket = (ticket: Item): Parent | undefined => {
    if (!ticket.issueId) return undefined
    const title = typeof ticket.issueTitle === 'string' ? ticket.issueTitle : ticket.issueId
    return issueById.get(ticket.issueId) || { id: ticket.issueId, title }
  }
  const items = useMemo(() => {
    const lower = search.trim().toLocaleLowerCase()
    const matches = (item: WorkItem) => !lower || [item.title, item.id, item.parent?.title, item.parent?.id].filter(Boolean).some(value => String(value).toLocaleLowerCase().includes(lower))
    const allowed = (item: WorkItem) => {
      if (!lanes.some(lane => lane.status === item.status)) return false
      if (mode === 'all') return true
      if (mode === 'attention') return item.status === 'blocked' || (item.type === 'issue' && item.status === 'active')
      return showCompleted || !['completed', 'canceled'].includes(item.status)
    }
    const visibleIssues = issueRows.filter(issue => {
      const item = { ...issue, type: 'issue' as const }
      return allowed(item) && matches(item)
    })
    const visibleTickets = ticketRows.filter(ticket => {
      const parent = parentForTicket(ticket)
      const item = { ...ticket, type: 'ticket' as const, parent }
      return allowed(item) && matches(item)
    })
    return { issues: visibleIssues.map(issue => ({ ...issue, type: 'issue' as const })), tickets: visibleTickets.map(ticket => ({
      ...ticket,
      type: 'ticket' as const,
      parent: parentForTicket(ticket),
    })) }
  }, [issueRows, ticketRows, issueById, mode, search, showCompleted])
  const ticketStats = new Map<string, TicketStats>()
  for (const ticket of ticketRows) {
    if (!ticket.issueId) continue
    const current = ticketStats.get(ticket.issueId) || { total: 0, completed: 0 }
    current.total += 1
    if (ticket.status === 'completed') current.completed += 1
    ticketStats.set(ticket.issueId, current)
  }
  const visibleItems = [...items.issues, ...items.tickets]
  const columns = lanes.map(lane => ({
    ...lane,
    items: visibleItems.filter(item => item.status === lane.status),
  }))
  const board = useRef<HTMLDivElement>(null)
  const ready = Boolean(issues.data && tickets.data)
  useLayoutEffect(() => {
    // Position the initial view once, without moving the board on polling updates.
    const container = board.current
    if (!ready || !container) return
    const position: BoardPosition | undefined = history.state?.observerBoard
    if (position?.path === currentPath()) {
      container.scrollLeft = position.left
      container.querySelectorAll('.lane-items, .board-column-items').forEach((lane, index) => {
        lane.scrollTop = position.tops[index] || 0
      })
      const card = container.querySelector<HTMLAnchorElement>(`a[href="${CSS.escape(position.card)}"]`)
      card?.focus({ preventScroll: true })
      card?.scrollIntoView({ block: 'nearest', inline: 'nearest' })
      return
    }
    if (container.scrollLeft !== 0) return
    const first = container.querySelector('.lane-card')?.closest('.board-lane')
    if (!first) return
    const lane = first.getBoundingClientRect()
    const viewport = container.getBoundingClientRect()
    if (lane.right > viewport.right) container.scrollLeft = lane.left - viewport.left
  }, [ready, legacy])

  if (!legacy) {
    const failures = [issues.error && `Issue ${issues.error}`, tickets.error && `Ticket ${tickets.error}`].filter(Boolean)
    return <div className="board-viewport">
      {failures.length > 0 && <p className="read-error" role="alert">
        看板读取失败 · {failures.join('、')} · {ready ? '失败项保留上次数据' : '数据不完整'}
      </p>}
      <div ref={board} onClick={rememberCard} className="board-lanes" aria-label="Issue 与 Ticket 看板">
        {columns.map(column => <Lane key={column.status} {...column} ticketStats={ticketStats}
          incomplete={!ready && failures.length > 0}/>)}
      </div>
    </div>
  }

  function setQuery(next: Record<string, string>) {
    const nextQuery = new URLSearchParams(query)
    for (const [key, value] of Object.entries(next)) value ? nextQuery.set(key, value) : nextQuery.delete(key)
    navigate(viewHref('board') + (nextQuery.size ? '?' + nextQuery : ''))
  }
  return <div className="board" aria-label="Issue 与 Ticket 看板">
    <section className="panel board-toolbar">
      <div className="board-toolbar-main"><div className="board-search"><Search size={16}/><input aria-label="搜索 Issue 或 Ticket" value={search} onChange={event => setQuery({ search: event.target.value })} placeholder="搜索 Issue 或 Ticket"/></div><span className="board-count">{items.issues.length} 个 Issue · {items.tickets.length} 个 Ticket</span></div>
      <div className="board-filters" aria-label="看板筛选">{[['current','当前工作'],['all','全部状态'],['attention','需要关注']].map(([value,label]) => <a key={value} href={viewHref('board', '', { filter: value === 'current' ? '' : value, search, completed: showCompleted ? '1' : '0' })} aria-current={mode === value ? 'true' : undefined}>{label}</a>)}<label><input type="checkbox" checked={showCompleted} onChange={event => setQuery({ completed: event.target.checked ? '1' : '0' })}/> 显示已完成和已取消</label></div>
    </section>
    <div ref={board} onClick={rememberCard} className="board-columns">{columns.filter(column => column.items.length > 0).map(column => <section className="board-column" key={column.status} aria-labelledby={'board-column-' + column.status}><header><h2 id={'board-column-' + column.status}><StatusToken compact status={column.status}/></h2><span>{column.items.length}</span></header><div className="board-column-items">{column.items.map(item => { const stats = item.type === 'issue' ? ticketStats.get(item.id) : undefined; return <Card key={item.type + '-' + item.id} item={item} ticketCount={stats?.total} completedTickets={stats?.completed}/> })}</div></section>)}</div>
    {(issues.next || tickets.next) && <div className="board-pagination" aria-label="加载更多看板记录">
      {issues.next && <button type="button" disabled={issues.loading} onClick={() => void issues.more()}>加载更多 Issue</button>}
      {tickets.next && <button type="button" disabled={tickets.loading} onClick={() => void tickets.more()}>加载更多 Ticket</button>}
    </div>}
    {(issues.error || tickets.error) && <p className="read-error" role="alert">看板读取失败 · {issues.error || tickets.error}</p>}
    {!issues.data && !tickets.data && !issues.error && !tickets.error && <p className="panel empty">正在读取看板…</p>}
  </div>
}
