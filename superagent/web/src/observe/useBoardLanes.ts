import { useEffect, useLayoutEffect, useRef, useState } from 'react'
import type { Context } from '@opentelemetry/api'
import { errorText, ObserverReadError, readObserver, useRefresh, viewHref, type BoardPosition } from './observer'
import type { BoardScroll } from './boardScroll'
import { measureView } from './telemetry'

export const boardLanes = [
  { status: 'active', label: '进行中' },
  { status: 'blocked', label: '已阻塞' },
  { status: 'completed', label: '已完成' },
  { status: 'canceled', label: '已取消' },
] as const

type Status = typeof boardLanes[number]['status']
type LaneMap<T> = Partial<Record<Status, T>>
type Preview = { id: string; title: string; status: string; createdAt: string; updatedAt?: string }
export type BoardItem = Preview & (
  | { type: 'issue'; ticketCount: number; completedTickets: number }
  | { type: 'ticket'; issueId: string; issueTitle: string }
)
type LanePage = { revision: string; total: number; baseTotal: number; items: BoardItem[]; nextCursor?: string }
export type BoardLane = LanePage & { pages: number; cursors: ReadonlySet<string> }
type BoardSnapshot = { revision: string; lanes: LaneMap<BoardLane> }
type LaneRequest = { loading?: boolean; error?: string; retry?: 'page' | 'board' }
type SavedPosition = BoardScroll | BoardPosition | null | undefined
type RestoreMatches = ReadonlyMap<string, 'missing' | 'unlocated'>
type BoardState = {
  snapshot?: BoardSnapshot
  lanes: LaneMap<BoardLane>
  requests: LaneMap<LaneRequest>
  error?: string
  partial?: boolean
  restoring?: boolean
  restoreMatches?: RestoreMatches
}

const empty: BoardState = { lanes: {}, requests: {} }
const cache = new Map<string, BoardSnapshot>()
const cacheSize = 8
const retryDelays = [0, 150, 300]
const restoreExtraPages = 2

function cacheBoard(query: string, snapshot: BoardSnapshot) {
  cache.delete(query)
  cache.set(query, snapshot)
  if (cache.size > cacheSize) {
    const oldest = cache.keys().next()
    if (!oldest.done) cache.delete(oldest.value)
  }
}

class BoardRevisionChanged extends Error {
  constructor() { super('看板在读取期间发生变化') }
}

function revisionChanged(reason: unknown) {
  return reason instanceof BoardRevisionChanged || (reason instanceof ObserverReadError && reason.status === 409)
}

function canContinue(state: BoardState) {
  return !state.error || Boolean(state.partial)
}

function createBoardReader(
  query: string,
  position: SavedPosition,
  publish: (state: BoardState) => void,
  beforeReplace: () => void,
) {
  const controller = new AbortController()
  const { signal } = controller
  const cached = cache.get(query)
  const selection = position && 'card' in position ? position : undefined
  let restore = boardLanes.map((_, index) => {
    const lane = position?.lanes?.[index]
    const cards = new Set<string>()
    if (lane?.anchor) cards.add(lane.anchor.card)
    if (selection?.selection?.lane === index) cards.add(selection.card)
    return { pages: lane?.pages ?? 1, cards }
  })
  function unlocatedCards(lanes: LaneMap<BoardLane>) {
    const cards = new Set(restore.flatMap(target => Array.from(target.cards)))
    for (const lane of Object.values(lanes)) {
      for (const item of lane.items) {
        if (!cards.size) return cards
        cards.delete(viewHref(item.type, item.id))
      }
    }
    return cards
  }
  function needsRestore(lanes: LaneMap<BoardLane>) {
    return boardLanes.some(({ status }, index) => {
      const lane = lanes[status]
      return lane?.nextCursor && lane.pages < (restore[index]?.pages ?? 1)
    }) || (Object.values(lanes).some(lane => lane.nextCursor) && unlocatedCards(lanes).size > 0)
  }
  let state = cached ? { ...empty, lanes: cached.lanes, snapshot: cached, restoring: needsRestore(cached.lanes) } : empty
  let refreshing = false
  let queuedRefresh = false
  let rebuildFailed = false
  const continuing = new Set<Status>()
  const queuedMore = new Set<Status>()
  const wanted: LaneMap<number> = {}

  function update(changes: Partial<BoardState>) {
    if (signal.aborted) return
    state = { ...state, ...changes }
    publish(state)
  }

  function setRequest(status: Status, request: LaneRequest) {
    update({ requests: { ...state.requests, [status]: request } })
  }

  function commit(snapshot: BoardSnapshot, replace: boolean, restoreMatches?: RestoreMatches) {
    if (signal.aborted) return
    if (replace && state.snapshot) beforeReplace()
    cacheBoard(query, snapshot)
    update({ snapshot, lanes: snapshot.lanes, ...(replace && {
      requests: {}, error: undefined, partial: false, restoring: false, restoreMatches,
    }) })
  }

  async function page(status: Status, cursor: string | undefined, parent?: Context) {
    const params = new URLSearchParams(query)
    params.set('status', status)
    if (cursor) params.set('cursor', cursor)
    return readObserver<LanePage>('board/lane?' + params, signal, parent)
  }

  function append(previous: BoardLane | undefined, next: LanePage): BoardLane {
    if (previous && previous.revision !== next.revision) throw new BoardRevisionChanged()
    const cursors = new Set(previous?.cursors)
    if (next.nextCursor) {
      if (cursors.has(next.nextCursor)) throw new Error('分页游标重复')
      cursors.add(next.nextCursor)
    }
    return {
      ...next,
      items: previous ? [...previous.items, ...next.items] : next.items,
      pages: (previous?.pages ?? 0) + 1,
      cursors,
    }
  }

  async function locateMissing(lanes: LaneMap<BoardLane>, revision: string): Promise<RestoreMatches> {
    const unlocated = Array.from(unlocatedCards(lanes))
    if (!unlocated.length) return new Map()
    if (Object.values(lanes).every(lane => !lane.nextCursor)) {
      return new Map(unlocated.map(card => [card, 'missing']))
    }
    // A complete current lane proves absence from the filtered snapshot even if other lanes have more pages.
    const checked = await Promise.all(unlocated.map(async card => {
      const href = new URL(card, location.origin)
      const id = href.searchParams.get('id')
      const kind = href.pathname.split('/').at(-1)
      if (id && (kind === 'issue' || kind === 'ticket')) {
        try {
          const { status } = await readObserver<{ status: Status }>(`${kind}s/${encodeURIComponent(id)}`, signal)
          if (Object.hasOwn(lanes, status) && !lanes[status]?.nextCursor) return [card, 'missing'] as const
        } catch (reason) {
          if (reason instanceof ObserverReadError && reason.status === 404) return [card, 'missing'] as const
        }
      }
      return [card, 'unlocated'] as const
    }))
    try {
      const latest = await readObserver<{ revision: string }>('board/revision', signal)
      if (latest.revision === revision) return new Map(checked)
    } catch {
      // Keep the snapshot even if absence could not be confirmed at its revision.
    }
    return new Map(unlocated.map(card => [card, 'unlocated']))
  }

  async function rebuild() {
    rebuildFailed = true
    const targetDepth = boardLanes.map(({ status }, index) =>
      Math.max(restore[index]?.pages || 1, state.lanes[status]?.pages || 1, wanted[status] || 1))
    for (const delay of retryDelays) {
      if (delay) await new Promise<void>(resolve => setTimeout(resolve, delay))
      if (signal.aborted) return
      let expected: string | undefined
      const results = await measureView('board', signal, parent => Promise.allSettled(boardLanes.map(async ({ status }, index) => {
        const missing = new Set(restore[index]?.cards)
        const depth = targetDepth[index]
        let lane: BoardLane | undefined
        do {
          const next = await page(status, lane?.nextCursor, parent)
          expected ??= next.revision
          if (next.revision !== expected) throw new BoardRevisionChanged()
          lane = append(lane, next)
          if (missing.size) for (const item of next.items) missing.delete(viewHref(item.type, item.id))
          const provisional = Object.values(state.lanes).every(existing => existing.revision === expected)
          if (!state.snapshot && provisional) update({ lanes: { ...state.lanes, [status]: lane } })
        } while (lane.nextCursor && (lane.pages < depth || (missing.size && lane.pages < depth + restoreExtraPages)))
        return lane
      })))
      if (signal.aborted) return
      if (results.some(result => result.status === 'rejected' && revisionChanged(result.reason))) continue
      const lanes: LaneMap<BoardLane> = {}
      const requests: LaneMap<LaneRequest> = {}
      boardLanes.forEach(({ status }, index) => {
        const result = results[index]
        if (result.status === 'fulfilled') lanes[status] = result.value
        else requests[status] = { error: errorText(result.reason), retry: 'board' }
      })
      if (expected !== undefined && !Object.keys(requests).length) {
        const restoreMatches = await locateMissing(lanes, expected)
        if (signal.aborted) return
        for (const { status } of boardLanes) delete wanted[status]
        rebuildFailed = false
        restore = []
        commit({ revision: expected, lanes }, true, restoreMatches)
      } else {
        update({ requests, error: '数据不完整', partial: !state.snapshot })
      }
      return
    }
    update({ requests: {}, error: '看板在读取期间发生变化，请重试', partial: false })
  }

  function drain() {
    if (signal.aborted || refreshing || continuing.size) return
    // A stale cursor requires a rebuild. Other polls can wait for pending user reads.
    if (!Object.keys(wanted).length && queuedMore.size) {
      const pending = Array.from(queuedMore)
      queuedMore.clear()
      for (const status of pending) void more(status)
      if (continuing.size) return
    }
    if (queuedRefresh) {
      queuedRefresh = false
      void refresh()
    }
  }

  async function refresh() {
    if (signal.aborted) return
    if (refreshing || continuing.size) {
      queuedRefresh = true
      return
    }
    refreshing = true
    try {
      if (state.snapshot && !rebuildFailed && !needsRestore(state.lanes) && !Object.keys(wanted).length) {
        const latest = await measureView('board', signal, parent =>
          readObserver<{ revision: string }>('board/revision', signal, parent))
        if (latest.revision === state.snapshot.revision) {
          restore = []
          if (state.error) update({ error: undefined })
          return
        }
      }
      if (!signal.aborted) await rebuild()
    } catch (reason) {
      update({ error: errorText(reason), partial: false })
    } finally {
      refreshing = false
      drain()
    }
  }

  async function more(status: Status) {
    const previous = state.lanes[status]
    if (signal.aborted || !canContinue(state) || !previous?.nextCursor || continuing.has(status)) return
    if (refreshing) {
      queuedMore.add(status)
      return
    }
    if (wanted[status]) {
      await refresh()
      return
    }
    continuing.add(status)
    setRequest(status, { loading: true })
    try {
      const next = await measureView('board', signal, parent => page(status, previous.nextCursor, parent))
      const lane = append(previous, next)
      const lanes = { ...state.lanes, [status]: lane }
      if (state.snapshot) commit({ ...state.snapshot, lanes }, false)
      else update({ lanes })
      setRequest(status, {})
    } catch (reason) {
      if (revisionChanged(reason)) {
        wanted[status] = previous.pages + 1
        queuedRefresh = true
      } else {
        setRequest(status, { error: errorText(reason), retry: 'page' })
      }
    } finally {
      continuing.delete(status)
      drain()
    }
  }

  publish(state)
  return { refresh, more, abort: () => controller.abort() }
}

export function useBoardLanes(query: string, position: SavedPosition, beforeReplace: () => void) {
  const { revision, online } = useRefresh()
  const [read, setRead] = useState<{ query: string; state: BoardState }>()
  const initial = useRef({ position, beforeReplace })
  useLayoutEffect(() => { initial.current = { position, beforeReplace } })
  const reader = useRef<ReturnType<typeof createBoardReader> | null>(null)
  const previousRevision = useRef(revision)
  useEffect(() => {
    if (!online) return
    const active = createBoardReader(query, initial.current.position,
      state => setRead({ query, state }), () => initial.current.beforeReplace())
    reader.current = active
    void active.refresh()
    return () => {
      active.abort()
      reader.current = null
    }
  }, [query, online])
  useEffect(() => {
    if (previousRevision.current !== revision) {
      previousRevision.current = revision
      void reader.current?.refresh()
    }
  }, [revision])
  const state = read?.query === query ? read.state : empty
  return {
    ...state,
    online,
    canContinue: online && canContinue(state),
    more: (status: Status) => void reader.current?.more(status),
    retry: () => void reader.current?.refresh(),
  }
}
