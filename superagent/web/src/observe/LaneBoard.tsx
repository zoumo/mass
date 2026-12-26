import { useEffect, useLayoutEffect, useRef, useState, type DragEvent } from 'react'
import { formatTime } from '../workbench'
import { currentPath } from './ObjectContext'
import { viewHref, type BoardPosition, type BoardSelection, type ViewProps } from './observer'
import { StatusToken, TypeLabel } from './WorkItemPresentation'
import BoardSearch from './BoardSearch'
import { boardLanes, useBoardLanes, type BoardItem, type BoardLane } from './useBoardLanes'
import { findCard, neighborCard, readScroll, readSelection, rememberCard, restoreScroll, type BoardScroll } from './boardScroll'

type DropStatus = 'active' | 'blocked' | 'completed' | 'canceled'
type BoardMove = {
  type: BoardItem['type']
  id: string
  body: { targetStatus: DropStatus; expectedRevision: number; operationId: string; confirmation?: string }
}

function canDrop(item: BoardItem, target: string): target is DropStatus {
  if (target === item.status) return false
  if (item.status === 'completed' || item.status === 'canceled') return target === 'active'
  if (target !== 'active' && target !== 'blocked' && target !== 'completed' && target !== 'canceled') return false
  return item.status === 'active' || item.status === 'blocked' || (item.type === 'ticket' && item.status === 'pending')
}

function useBoardDrag(online: boolean, refresh: () => void) {
  const [dragged, setDragged] = useState<BoardItem | null>(null)
  const [moving, setMoving] = useState(false)
  const posting = useRef(false)
  const [moveError, setMoveError] = useState<{ message: string; retry?: BoardMove }>()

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
      refresh()
    }
  }

  function drop(item: BoardItem, targetStatus: DropStatus) {
    setDragged(null)
    void sendMove({
      type: item.type, id: item.id,
      body: { targetStatus, expectedRevision: item.revision, operationId: crypto.getRandomValues(new Uint32Array(4)).join('-') },
    })
  }

  function start(event: DragEvent<HTMLAnchorElement>, item: BoardItem) {
    event.dataTransfer.effectAllowed = 'move'
    event.dataTransfer.setData('text/plain', item.id)
    setDragged(item)
  }

  return {
    moving, moveError, sendMove,
    drag: { dragged, writable: online && !moving, start, end: () => setDragged(null), drop },
  }
}

type BoardDrag = ReturnType<typeof useBoardDrag>['drag']

function LaneCard({ item, drag }: { item: BoardItem; drag: BoardDrag }) {
  const draggable = drag.writable && item.revision > 0
  const timestamp = item.updatedAt || item.createdAt
  return <a className="lane-card" href={viewHref(item.type, item.id)} draggable={draggable}
    onDragStart={draggable ? event => drag.start(event, item) : undefined} onDragEnd={drag.end}>
    <div className="board-card-top">
      <TypeLabel kind={item.type}/>
      <StatusToken compact status={item.status}/>
    </div>
    <span className="lane-card-id">{item.id.toUpperCase()}</span>
    <strong className="lane-card-title">{item.title || item.id}</strong>
    {item.type === 'ticket' && item.issueId && <span className="lane-card-parent">属于 {item.issueTitle || item.issueId}</span>}
    <span className="lane-card-footer">
      {item.type === 'issue' && item.ticketCount > 0
        ? <span aria-label={`${item.completedTickets} 个 Ticket 已完成，共 ${item.ticketCount} 个`}>{item.completedTickets}/{item.ticketCount}</span>
        : <time dateTime={timestamp}>{formatTime(timestamp)}</time>}
    </span>
  </a>
}

function Lane({ status, label, lane, error, loading, canMore, more, retry, drag }: {
  drag: BoardDrag
  status: string
  label: string
  lane?: BoardLane
  error?: string
  loading?: boolean
  canMore: boolean
  more: () => void
  retry: () => void
}) {
  const heading = 'lane-' + status
  const list = useRef<HTMLDivElement>(null)
  const sentinel = useRef<HTMLDivElement>(null)
  const requestMore = useRef(more)
  useLayoutEffect(() => { requestMore.current = more })
  const cursor = lane?.nextCursor
  useEffect(() => {
    if (!cursor || !canMore || error || loading || !list.current || !sentinel.current) return
    const observer = new IntersectionObserver(entries => {
      if (entries.some(entry => entry.isIntersecting)) requestMore.current()
    }, { root: list.current })
    observer.observe(sentinel.current)
    return () => observer.disconnect()
  }, [cursor, canMore, error, loading])
  const { dragged } = drag
  const canReceive = drag.writable && dragged && canDrop(dragged, status)
  return <section className="board-lane" aria-labelledby={heading} data-drop-target={canReceive || undefined}
    onDragOver={event => {
      if (!canReceive) return
      event.preventDefault()
      event.dataTransfer.dropEffect = 'move'
    }}
    onDrop={event => {
      if (!drag.writable || !dragged || !canDrop(dragged, status)) return
      event.preventDefault()
      drag.drop(dragged, status)
    }}>
    <header>
      <h2 id={heading}><span className={'lane-marker lane-marker-' + status} aria-hidden="true"/>{label}</h2>
      <span>{lane?.total ?? '—'}</span>
    </header>
    <div className="lane-items" ref={list} data-pages={lane?.pages}>
      {lane?.items.map(item => <LaneCard key={item.type + '-' + item.id} item={item} drag={drag}/>)}
      {error && <div className="lane-read-status" role="alert">
        {error} <button type="button" onClick={retry}>重试{label}</button>
      </div>}
      {loading && <div className="lane-read-status" role="status">正在加载…</div>}
      {cursor && <div className="lane-sentinel" ref={sentinel} aria-hidden="true"/>}
    </div>
  </section>
}

export default function LaneBoard({ query }: ViewProps) {
  const search = query.get('search') || ''
  const term = search.trim()
  const rawKind = query.get('kind')
  const kind = rawKind === 'issue' || rawKind === 'ticket' ? rawKind : 'all'
  const rawMode = query.get('filter')
  const mode = rawMode === 'all' || rawMode === 'attention' ? rawMode : 'current'
  const filtered = Boolean(term) || kind !== 'all'
  const queryKey = new URLSearchParams({ filter: mode, completed: query.get('completed') === '0' ? '0' : '1', kind, search: term }).toString()
  const board = useRef<HTMLDivElement>(null)
  const overview = useRef<BoardScroll | null>(null)
  const refreshScroll = useRef<{ scroll: BoardScroll; focus?: HTMLAnchorElement; selection?: BoardSelection; visible?: boolean } | null>(null)
  const queryPosition = useRef<{ key: string; applied: boolean } | null>(null)
  const position: BoardPosition | undefined = history.state?.observerBoard
  const returning = position?.path === currentPath() ? position : undefined
  const restore = returning || (!filtered ? overview.current : null)
  const data = useBoardLanes(queryKey, restore, () => {
    const container = board.current
    if (!container || queryPosition.current?.key !== queryKey || !queryPosition.current.applied) return
    const focus = container.querySelector<HTMLAnchorElement>('.lane-card:focus') ?? undefined
    const card = focus?.getBoundingClientRect()
    const viewport = container.getBoundingClientRect()
    const list = focus?.parentElement?.getBoundingClientRect()
    const captured = {
      scroll: readScroll(container),
      focus,
      selection: focus && readSelection(container, focus),
      visible: card && list && card.top >= list.top && card.bottom <= list.bottom && card.right > viewport.left && card.left < viewport.right,
    }
    return {
      position: { ...captured.scroll, card: focus && focus.pathname + focus.search },
      saveScroll: () => { refreshScroll.current = captured },
    }
  })

  useLayoutEffect(() => {
    const container = board.current
    if (queryPosition.current && queryPosition.current.key !== queryKey) {
      queryPosition.current = { key: queryKey, applied: false }
    }
    if (!container || !data.snapshot || data.restoring) return
    const { lanes } = data.snapshot
    const canUseNeighbor = (card: string) => {
      const match = data.restoreMatches?.get(card)
      return match ? match === 'missing' : Object.values(lanes).every(lane => !lane.nextCursor)
    }
    const restoreCard = (href: string, selection?: BoardSelection) => findCard(container, href)
      || (selection && canUseNeighbor(href) ? neighborCard(container, selection) : undefined)
    const captured = refreshScroll.current
    refreshScroll.current = null
    if (queryPosition.current?.applied) {
      if (captured) {
        restoreScroll(container, captured.scroll, canUseNeighbor)
        if (captured.focus && document.activeElement === document.body) {
          const replacement = restoreCard(captured.focus.pathname + captured.focus.search, captured.selection)
          replacement?.focus({ preventScroll: true })
          if (captured.visible) replacement?.scrollIntoView({ block: 'nearest', inline: 'nearest' })
        } else if (captured.visible && document.activeElement === captured.focus) {
          captured.focus?.scrollIntoView({ block: 'nearest', inline: 'nearest' })
        }
      }
      return
    }

    const changed = queryPosition.current !== null
    queryPosition.current = { key: queryKey, applied: true }
    if (container.querySelector('.lane-card:focus')) return
    if (restore) restoreScroll(container, restore, canUseNeighbor)
    else if (changed) container.querySelectorAll('.lane-items').forEach(lane => { lane.scrollTop = 0 })
    if (returning) {
      const card = restoreCard(returning.card, returning.selection)
      if (card) {
        if (!container.closest('.board-viewport:focus-within')) card.focus({ preventScroll: true })
        card.scrollIntoView({ block: 'nearest', inline: 'nearest' })
        return
      }
    }
    if (!filtered && overview.current) {
      overview.current = null
      return
    }
    const first = container.querySelector('.lane-card')?.closest('.board-lane')
    if (!first) return
    const lane = first.getBoundingClientRect()
    const viewport = container.getBoundingClientRect()
    if (lane.left < viewport.left || lane.right > viewport.right) container.scrollLeft += lane.left - viewport.left
  }, [data.snapshot, data.restoring, data.restoreMatches, queryKey, filtered, restore, returning])

  function updateSearch(value: string, nextKind: 'all' | BoardItem['type']) {
    const container = board.current
    if (container && !filtered && (value.trim() || nextKind !== 'all')) overview.current = readScroll(container)
    const url = new URL(location.href)
    if (value) url.searchParams.set('search', value)
    else url.searchParams.delete('search')
    if (nextKind === 'all') url.searchParams.delete('kind')
    else url.searchParams.set('kind', nextKind)
    if (url.href === location.href) return
    history.replaceState({ ...history.state, observerBoard: undefined }, '', url)
    window.dispatchEvent(new PopStateEvent('popstate'))
  }

  const { drag, moving, moveError, sendMove } = useBoardDrag(data.online, data.retry)
  const complete = data.snapshot && !data.error
  const lanes = Object.values(data.lanes)
  const count = complete ? lanes.reduce((sum, lane) => sum + lane.total, 0) : undefined
  const total = lanes.reduce((sum, lane) => sum + lane.baseTotal, 0)
  return <div className="board-viewport">
    <BoardSearch search={search} kind={kind} count={count} total={total} onChange={updateSearch}/>
    {filtered && count === 0 && <p className="board-filter-empty" role="status">没有匹配的工作项</p>}
    {data.error && <div className="read-error board-read-error" role="alert">
      看板读取失败 · {data.error} <button type="button" onClick={data.retry}>重试看板</button>
    </div>}
    {moving && <p className="board-description" role="status">正在保存看板状态…</p>}
    {moveError && <div className="read-error" role="alert">{moveError.message}{moveError.retry &&
      <button type="button" disabled={!data.online} onClick={() => void sendMove(moveError.retry!)}>按原请求重试</button>}
    </div>}
    <div ref={board} onClick={rememberCard} className="board-lanes" aria-label="Issue 与 Ticket 看板">
      {boardLanes.map(column => {
        const status = column.status
        const request = data.requests[status]
        if (status === 'pending' && !data.lanes[status]?.total && !request?.error) return null
        return <Lane key={status} drag={drag} {...column} lane={data.lanes[status]} error={request?.error} loading={data.online && request?.loading}
          canMore={data.canContinue} more={() => data.more(status)}
          retry={() => request?.retry === 'page' ? data.more(status) : data.retry()}/>
      })}
    </div>
  </div>
}
