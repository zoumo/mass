import { useLayoutEffect, useMemo, useRef, useState, type DragEvent, type MouseEvent } from 'react'
import { Layers3, Search, Ticket } from 'lucide-react'
import { formatTime, type WorkbenchRow } from '../workbench'
import { maxCollectionPages, navigate, usePages, useRefresh, viewHref, type BoardPosition, type ViewProps } from './observer'
import { currentPath } from './ObjectContext'
import { StatusToken, TypeLabel } from './WorkItemPresentation'
import BoardSearch from './BoardSearch'
import './board.css'

type Item = WorkbenchRow & { id: string; title: string; status: string; revision: number; createdAt: string; updatedAt?: string; issueId?: string }
type Parent = Pick<Item, 'id' | 'title'>
type WorkItem = Item & { type: 'issue' | 'ticket'; parent?: Parent }
type TicketStats = { total: number; completed: number }
type DropStatus = 'active' | 'blocked' | 'completed' | 'canceled'
type BoardMove = {
  type: WorkItem['type']
  id: string
  body: { targetStatus: DropStatus; expectedRevision: number; operationId: string; confirmation?: string }
}

function canDrop(item: WorkItem, target: string): target is DropStatus {
  if (target === item.status) return false
  if (item.status === 'completed' || item.status === 'canceled') return target === 'active'
  if (target !== 'active' && target !== 'blocked' && target !== 'completed' && target !== 'canceled') return false
  return item.status === 'active' || item.status === 'blocked' || (item.type === 'ticket' && item.status === 'pending')
}

type BoardScroll = Pick<BoardPosition, 'left' | 'viewportTop' | 'tops'>

function readScroll(container: HTMLDivElement): BoardScroll {
  return {
    left: container.scrollLeft,
    viewportTop: container.closest('.board-viewport')?.scrollTop,
    tops: Array.from(container.querySelectorAll('.lane-items, .board-column-items'), lane => lane.scrollTop),
  }
}

function restoreScroll(container: HTMLDivElement, scroll: BoardScroll) {
  const viewport = container.closest('.board-viewport')
  if (viewport) viewport.scrollTop = scroll.viewportTop ?? 0
  container.scrollLeft = scroll.left
  container.querySelectorAll('.lane-items, .board-column-items').forEach((lane, index) => {
    lane.scrollTop = scroll.tops[index] || 0
  })
}

function rememberCard(event: MouseEvent<HTMLDivElement>) {
  const card = (event.target as Element).closest('a')
  if (!card || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return
  const observerBoard: BoardPosition = {
    path: currentPath(),
    card: card.pathname + card.search,
    ...readScroll(event.currentTarget),
  }
  // navigate copies this entry into the detail, including subsequent parent and Session visits.
  history.replaceState({ ...history.state, observerBoard }, '')
}

const lanes = [
  { status: 'pending', label: '待处理' },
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

function LaneCard({ item, stats, onDragStart, onDragEnd }: {
  item: WorkItem; stats?: TicketStats; onDragStart?: (event: DragEvent<HTMLAnchorElement>) => void; onDragEnd: () => void
}) {
  const timestamp = item.updatedAt || item.createdAt
  return <a className="lane-card" href={viewHref(item.type, item.id)} draggable={!!onDragStart}
    onDragStart={onDragStart} onDragEnd={onDragEnd}>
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

function Lane({ status, label, items, ticketStats, incomplete, writable, dragged, startDrag, endDrag, drop }: {
  status: string
  label: string
  items: WorkItem[]
  ticketStats: Map<string, TicketStats>
  incomplete: boolean
  writable: boolean
  dragged: WorkItem | null
  startDrag: (event: DragEvent<HTMLAnchorElement>, item: WorkItem) => void
  endDrag: () => void
  drop: (item: WorkItem, target: DropStatus) => void
}) {
  const heading = 'lane-' + status
  const canReceive = writable && dragged && canDrop(dragged, status)
  return <section className="board-lane" aria-labelledby={heading} data-drop-target={canReceive || undefined}
    onDragOver={event => {
      if (!canReceive) return
      event.preventDefault()
      event.dataTransfer.dropEffect = 'move'
    }}
    onDrop={event => {
      if (!writable || !dragged || !canDrop(dragged, status)) return
      event.preventDefault()
      drop(dragged, status)
    }}>
    <header>
      <h2 id={heading}><span className={'lane-marker lane-marker-' + status} aria-hidden="true"/>{label}</h2>
      <span>{incomplete && !items.length ? '—' : items.length}</span>
    </header>
    <div className="lane-items">
      {items.map(item => <LaneCard
        key={item.type + '-' + item.id}
        item={item}
        stats={item.type === 'issue' ? ticketStats.get(item.id) : undefined}
        onDragStart={writable && item.revision > 0 ? event => startDrag(event, item) : undefined}
        onDragEnd={endDrag}
      />)}
    </div>
  </section>
}

export default function BoardView({ query }: ViewProps) {
  const showCompleted = query.get('completed') !== '0'
  const mode = query.get('filter') || 'current'
  const search = query.get('search') || ''
  const legacy = query.get('prototype') === 'legacy'
  const rawKind = query.get('kind')
  const kind = !legacy && (rawKind === 'issue' || rawKind === 'ticket') ? rawKind : 'all'
  const term = search.trim().toLowerCase()
  const filtered = Boolean(term) || kind !== 'all'
  const autoPageLimit = legacy ? undefined : maxCollectionPages
  const issues = usePages<Item>('issues?limit=100&order=newest&preview=true', autoPageLimit)
  const tickets = usePages<Item>('tickets?limit=100&order=newest&preview=true', autoPageLimit)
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
  const visibleItems = candidates.filter(item => {
    if (kind !== 'all' && item.type !== kind) return false
    return !term || [item.title, item.id, item.parent?.title, item.parent?.id]
      .some(value => value?.toLowerCase().includes(term))
  })
  const columns = lanes.map(lane => ({
    ...lane,
    items: visibleItems.filter(item => item.status === lane.status),
  })).filter(lane => lane.status !== 'pending' || lane.items.length > 0)
  const board = useRef<HTMLDivElement>(null)
  const { online, refreshNow } = useRefresh()
  const [dragged, setDragged] = useState<WorkItem | null>(null)
  const [moving, setMoving] = useState(false)
  const posting = useRef(false)
  const [moveError, setMoveError] = useState<{ message: string; retry?: BoardMove }>()
  const ready = Boolean(issues.data && tickets.data)
  const savedScroll = useRef<BoardScroll | null>(null)
  const previousFilter = useRef({ term, kind })
  useLayoutEffect(() => {
    // Reposition on entry and filter edits only. Polling must leave the reader in place.
    const container = board.current
    if (!ready || !container) return
    const changed = previousFilter.current.term !== term || previousFilter.current.kind !== kind
    previousFilter.current = { term, kind }
    const position: BoardPosition | undefined = history.state?.observerBoard
    const returning = !changed && position?.path === currentPath()
    // A focused card owns the scroll position. Filter controls keep focus while results scroll into view.
    if (container.querySelector('a:focus')) return
    const card = returning ? container.querySelector<HTMLAnchorElement>(`a[href="${CSS.escape(position.card)}"]`) : null
    if (position && card) {
      restoreScroll(container, position)
      if (!container.closest('.board-viewport:focus-within')) card.focus({ preventScroll: true })
      card.scrollIntoView({ block: 'nearest', inline: 'nearest' })
      return
    }
    if (legacy) return
    if (!filtered && savedScroll.current) {
      restoreScroll(container, savedScroll.current)
      savedScroll.current = null
      return
    }
    if (!changed && !returning && container.scrollLeft !== 0) return
    if (changed) container.querySelectorAll('.lane-items').forEach(lane => { lane.scrollTop = 0 })
    const first = container.querySelector('.lane-card')?.closest('.board-lane')
    if (!first) return
    const lane = first.getBoundingClientRect()
    const viewport = container.getBoundingClientRect()
    if (lane.left < viewport.left || lane.right > viewport.right) {
      container.scrollLeft += lane.left - viewport.left
    }
  }, [ready, legacy, term, kind, filtered])

  function updateSearch(value: string, nextKind: 'all' | WorkItem['type']) {
    const container = board.current
    if (container && !filtered && (value.trim() || nextKind !== 'all')) {
      savedScroll.current = readScroll(container)
    }
    const url = new URL(location.href)
    if (value) url.searchParams.set('search', value)
    else url.searchParams.delete('search')
    if (nextKind === 'all') url.searchParams.delete('kind')
    else url.searchParams.set('kind', nextKind)
    if (url.href === location.href) return
    history.replaceState({ ...history.state, observerBoard: undefined }, '', url)
    window.dispatchEvent(new PopStateEvent('popstate'))
  }

  async function sendMove(move: BoardMove) {
    if (posting.current) return
    posting.current = true
    setMoving(true)
    setMoveError(undefined)
    try {
      const resource = '/apis/core/v1/' + move.type + 's/' + encodeURIComponent(move.id)
      const target = move.body.targetStatus
      if (move.type === 'issue' && (target === 'completed' || target === 'canceled') && !move.body.confirmation) {
        const preview = await fetch(resource + '/status-preview?' + new URLSearchParams({ targetStatus: target }), {
          credentials: 'omit', mode: 'same-origin', redirect: 'error', cache: 'no-store',
        })
        const snapshot = await preview.json().catch(() => undefined)
        if (!preview.ok || snapshot?.id !== move.id || snapshot?.targetStatus !== target ||
          snapshot?.revision !== move.body.expectedRevision || !Array.isArray(snapshot?.tickets) || typeof snapshot?.confirmation !== 'string') {
          setMoveError({ message: '无法确认影响范围，已刷新看板。请重新拖动。' })
          return
        }
        const label = target === 'completed' ? '完成' : '取消'
        if (snapshot.tickets.length > 0 && !window.confirm(`此操作将${label}该 Issue 及 ${snapshot.tickets.length} 个未终结 Ticket。确认继续？`)) return
        move = { ...move, body: { ...move.body, confirmation: snapshot.confirmation } }
      }
      const response = await fetch(resource + '/status', {
        method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(move.body),
        credentials: 'omit', mode: 'same-origin', redirect: 'error',
      })
      const body = await response.json().catch(() => undefined)
      if (!response.ok) {
        const message = body?.error?.message || 'HTTP ' + response.status
        setMoveError({
          message: response.status === 409 ? '状态未变更，正在刷新看板 · ' + message : '状态变更未确认 · ' + message,
          retry: response.status >= 500 || response.status === 429 ? move : undefined,
        })
      } else if (body?.id !== move.id || body?.status !== move.body.targetStatus ||
        body?.revision !== move.body.expectedRevision + 1 || typeof body?.eventId !== 'string') {
        setMoveError({ message: '无法确认状态变更，请按原请求重试。', retry: move })
      }
    } catch {
      setMoveError({ message: '无法确认状态变更，请按原请求重试。', retry: move })
    } finally {
      posting.current = false
      setMoving(false)
      refreshNow?.()
    }
  }

  function drop(item: WorkItem, targetStatus: DropStatus) {
    setDragged(null)
    void sendMove({
      type: item.type, id: item.id,
      body: { targetStatus, expectedRevision: item.revision, operationId: crypto.getRandomValues(new Uint32Array(4)).join('-') },
    })
  }

  if (!legacy) {
    const failures = [issues.error && `Issue ${issues.error}`, tickets.error && `Ticket ${tickets.error}`].filter(Boolean)
    const count = filtered && ready && !failures.length ? visibleItems.length : undefined
    return <div className="board-viewport">
      <BoardSearch search={search} kind={kind} count={count} total={candidates.length} onChange={updateSearch}/>
      {count === 0 && <p className="board-filter-empty" role="status">没有匹配的工作项</p>}
      {failures.length > 0 && <p className="read-error" role="alert">
        看板读取失败 · {failures.join('、')} · {ready ? '失败项保留上次数据' : '数据不完整'}
      </p>}
      {moving && <p className="board-description" role="status">正在保存看板状态…</p>}
      {moveError && <div className="read-error" role="alert">{moveError.message}{moveError.retry &&
        <button type="button" disabled={!online} onClick={() => void sendMove(moveError.retry!)}>按原请求重试</button>}
      </div>}
      <div ref={board} onClick={rememberCard} className="board-lanes" aria-label="Issue 与 Ticket 看板">
        {columns.map(column => <Lane key={column.status} {...column} ticketStats={ticketStats}
          incomplete={!ready && failures.length > 0} writable={online && !moving} dragged={dragged}
          startDrag={(event, item) => {
            event.dataTransfer.effectAllowed = 'move'
            event.dataTransfer.setData('text/plain', item.id)
            setDragged(item)
          }} endDrag={() => setDragged(null)} drop={drop}/>)}
      </div>
    </div>
  }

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
