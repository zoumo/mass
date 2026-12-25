import { useLayoutEffect, useMemo, useRef } from 'react'
import { Layers3, Search, Ticket } from 'lucide-react'
import { formatTime, type WorkbenchRow } from '../workbench'
import { navigate, usePages, viewHref, type BoardPosition, type ViewProps } from './observer'
import { currentPath } from './ObjectContext'
import { StatusToken, TypeLabel } from './WorkItemPresentation'
import LaneBoard from './LaneBoard'
import { findCard, rememberCard, restoreScroll } from './boardScroll'
import { boardLanes as lanes } from './useBoardLanes'
import './board.css'

type Item = WorkbenchRow & { id: string; title: string; status: string; createdAt: string; updatedAt?: string; issueId?: string }
type Parent = Pick<Item, 'id' | 'title'>
type WorkItem = Item & { type: 'issue' | 'ticket'; parent?: Parent }
type TicketStats = { total: number; completed: number }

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

export default function BoardView({ query }: ViewProps) {
  return query.get('prototype') === 'legacy' ? <LegacyBoard query={query}/> : <LaneBoard query={query}/>
}

function LegacyBoard({ query }: ViewProps) {
  const showCompleted = query.get('completed') !== '0'
  const mode = query.get('filter') || 'current'
  const search = query.get('search') || ''
  const term = search.trim().toLowerCase()
  const issues = usePages<Item>('issues?limit=100&order=newest&preview=true')
  const tickets = usePages<Item>('tickets?limit=100&order=newest&preview=true')
  // Resolve parents and progress against complete snapshots, even when a filter hides them.
  const { items, ticketStats } = useMemo(() => {
    const issueRows = issues.data || []
    const ticketRows = tickets.data || []
    const issueById = new Map(issueRows.map(issue => [issue.id, issue]))
    const ticketStats = new Map<string, TicketStats>()
    const items: WorkItem[] = issueRows.map(issue => ({ ...issue, type: 'issue' }))
    for (const ticket of ticketRows) {
      let parent: Parent | undefined
      if (ticket.issueId) {
        const title = typeof ticket.issueTitle === 'string' ? ticket.issueTitle : ticket.issueId
        parent = issueById.get(ticket.issueId) || { id: ticket.issueId, title }
        const stats = ticketStats.get(ticket.issueId) || { total: 0, completed: 0 }
        stats.total++
        if (ticket.status === 'completed') stats.completed++
        ticketStats.set(ticket.issueId, stats)
      }
      items.push({ ...ticket, type: 'ticket', parent })
    }
    return { items, ticketStats }
  }, [issues.data, tickets.data])

  const candidates = items.filter(item => {
    if (!lanes.some(lane => lane.status === item.status)) return false
    if (mode === 'all') return true
    if (mode === 'attention') return item.status === 'blocked' || (item.type === 'issue' && item.status === 'active')
    return showCompleted || !['completed', 'canceled'].includes(item.status)
  })
  const visibleItems = candidates.filter(item => !term || [item.title, item.id, item.parent?.title, item.parent?.id]
    .some(value => value?.toLowerCase().includes(term)))
  const columns = lanes.map(lane => ({
    ...lane,
    items: visibleItems.filter(item => item.status === lane.status),
  }))
  const board = useRef<HTMLDivElement>(null)
  const ready = Boolean(issues.data && tickets.data)
  const previousFilter = useRef(term)
  useLayoutEffect(() => {
    // Reposition on entry and filter edits only. Polling must leave the reader in place.
    const container = board.current
    if (!ready || !container) return
    const changed = previousFilter.current !== term
    previousFilter.current = term
    const position: BoardPosition | undefined = history.state?.observerBoard
    const returning = !changed && position?.path === currentPath()
    // A focused card owns the scroll position. Filter controls keep focus while results scroll into view.
    if (container.querySelector('a:focus')) return
    const card = returning ? findCard(container, position.card) : null
    if (position && card) {
      restoreScroll(container, position)
      if (!container.closest('.board-viewport:focus-within')) card.focus({ preventScroll: true })
      card.scrollIntoView({ block: 'nearest', inline: 'nearest' })
      return
    }
  }, [ready, term])

  function setQuery(next: Record<string, string>) {
    const nextQuery = new URLSearchParams(query)
    for (const [key, value] of Object.entries(next)) value ? nextQuery.set(key, value) : nextQuery.delete(key)
    navigate(viewHref('board') + (nextQuery.size ? '?' + nextQuery : ''))
  }
  const issueCount = visibleItems.filter(item => item.type === 'issue').length
  return <div className="board" aria-label="Issue 与 Ticket 看板">
    <section className="panel board-toolbar">
      <div className="board-toolbar-main"><div className="board-search"><Search size={16}/><input aria-label="搜索 Issue 或 Ticket" value={search} onChange={event => setQuery({ search: event.target.value })} placeholder="搜索 Issue 或 Ticket"/></div><span className="board-count">{issueCount} 个 Issue · {visibleItems.length - issueCount} 个 Ticket</span></div>
      <div className="board-filters" aria-label="看板筛选">{[['current','当前工作'],['all','全部状态'],['attention','需要关注']].map(([value,label]) => <a key={value} href={viewHref('board', '', { prototype: 'legacy', filter: value === 'current' ? '' : value, search, completed: showCompleted ? '1' : '0' })} aria-current={mode === value ? 'true' : undefined}>{label}</a>)}<label><input type="checkbox" checked={showCompleted} onChange={event => setQuery({ completed: event.target.checked ? '1' : '0' })}/> 显示已完成和已取消</label></div>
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
