import { useEffect, useLayoutEffect, useRef, useState } from 'react'
import { flushSync } from 'react-dom'
import type { Context } from '@opentelemetry/api'
import { errorText, ObserverReadError, readObserver, useRefresh, viewHref } from './observer'
import type { BoardScroll } from './boardScroll'
import { measureView } from './telemetry'

export const boardLanes = [
  { status: 'active', label: '进行中' },
  { status: 'blocked', label: '已阻塞' },
  { status: 'completed', label: '已完成' },
  { status: 'canceled', label: '已取消' },
  { status: 'pending', label: '待处理' },
] as const

type Status = typeof boardLanes[number]['status']
type LaneMap<T> = Partial<Record<Status, T>>
type Preview = { id: string; revision: number; title: string; status: string; createdAt: string; updatedAt?: string }
export type BoardItem = Preview & (
  | { type: 'issue'; ticketCount: number; completedTickets: number }
  | { type: 'ticket'; issueId: string; issueTitle: string }
)
type LanePage = { revision: string; total: number; baseTotal: number; items: BoardItem[]; nextCursor?: string }
export type BoardLane = LanePage & { pages: number; cursors: ReadonlySet<string> }
type BoardSnapshot = { revision: string; lanes: LaneMap<BoardLane> }
type LaneRequest = { loading?: boolean; error?: string; retry?: 'page' | 'board' }
type RestorePosition = BoardScroll & { card?: string }
type BoardReplacement = { position: RestorePosition; saveScroll: () => void }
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

function unlocatedCards(position: RestorePosition | null | undefined, lanes: LaneMap<BoardLane>) {
  const cards = new Set<string>()
  if (position?.card) cards.add(position.card)
  for (const lane of position?.lanes ?? []) {
    if (lane.anchor) cards.add(lane.anchor.card)
  }
  for (const lane of Object.values(lanes)) {
    for (const item of lane.items) {
      if (!cards.size) return cards
      cards.delete(viewHref(item.type, item.id))
    }
  }
  return cards
}

function createBoardReader(
  query: string,
  position: RestorePosition | null | undefined,
  publish: (state: BoardState) => void,
  captureReplacement: () => BoardReplacement | undefined,
) {
  const controller = new AbortController()
  const { signal } = controller
  const cached = cache.get(query)
  let restore = position

  function needsRestore(lanes: LaneMap<BoardLane>) {
    return boardLanes.some(({ status }, index) => {
      const lane = lanes[status]
      return lane?.nextCursor && lane.pages < (restore?.lanes?.[index]?.pages ?? 1)
    }) || (Object.values(lanes).some(lane => lane.nextCursor) && unlocatedCards(restore, lanes).size > 0)
  }
  let state = cached ? { ...empty, lanes: cached.lanes, snapshot: cached, restoring: needsRestore(cached.lanes) } : empty
  let refreshing = false
  let queuedRefresh: 'poll' | 'rebuild' | undefined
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

  function commit(snapshot: BoardSnapshot, replacement?: { matches: RestoreMatches; saveScroll?: () => void }) {
    if (signal.aborted) return
    cacheBoard(query, snapshot)
    const publishSnapshot = () => update({ snapshot, lanes: snapshot.lanes, ...(replacement && {
      requests: {}, error: undefined, partial: false, restoring: false, restoreMatches: replacement.matches,
    }) })
    if (replacement?.saveScroll) {
      replacement.saveScroll()
      // Commit against the same focus and scroll state that determined the recovery targets.
      flushSync(publishSnapshot)
    } else {
      publishSnapshot()
    }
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

  async function recoverCards(
    cards: Set<string>,
    lanes: LaneMap<BoardLane>,
    revision: string,
    matches: Map<string, 'missing' | 'unlocated'>,
    parent?: Context,
  ) {
    if (Object.values(lanes).every(lane => !lane.nextCursor)) {
      for (const card of cards) matches.set(card, 'missing')
      return
    }

    const byLane: LaneMap<Set<string>> = {}
    const details = await Promise.allSettled(Array.from(cards, async card => {
      const href = new URL(card, location.origin)
      const id = href.searchParams.get('id')
      const kind = href.pathname.split('/').at(-1)
      if (id && (kind === 'issue' || kind === 'ticket')) {
        try {
          const { status } = await readObserver<{ status: Status }>(`${kind}s/${encodeURIComponent(id)}`, signal, parent)
          if (Object.hasOwn(lanes, status)) {
            (byLane[status] ??= new Set()).add(card)
            return
          }
        } catch (reason) {
          if (revisionChanged(reason) || signal.aborted) throw reason
          if (reason instanceof ObserverReadError && reason.status === 404) {
            matches.set(card, 'missing')
            return
          }
        }
      }
      matches.set(card, 'unlocated')
    }))
    for (const result of details) if (result.status === 'rejected') throw result.reason

    const continuations = await Promise.allSettled(boardLanes.map(async ({ status }) => {
      const missing = byLane[status]
      if (!missing) return
      let lane = lanes[status]!
      while (lane.nextCursor && missing.size) {
        const next = await page(status, lane.nextCursor, parent)
        lane = append(lane, next)
        for (const item of next.items) missing.delete(viewHref(item.type, item.id))
      }
      lanes[status] = lane
      for (const card of missing) matches.set(card, 'missing')
    }))
    const stale = continuations.find(result => result.status === 'rejected' && revisionChanged(result.reason))
    if (stale?.status === 'rejected') throw stale.reason
    for (const result of continuations) if (result.status === 'rejected') throw result.reason

    // Detail reads do not carry a board revision, so confirm after reading them and their lanes.
    const latest = await readObserver<{ revision: string }>('board/revision', signal, parent)
    if (latest.revision !== revision) throw new BoardRevisionChanged()
  }

  async function recoverAndCommit(snapshot: BoardSnapshot) {
    const matches = new Map<string, 'missing' | 'unlocated'>()
    while (!signal.aborted) {
      const replacement = captureReplacement()
      const cards = unlocatedCards(replacement?.position ?? restore, snapshot.lanes)
      for (const card of matches.keys()) cards.delete(card)
      if (!cards.size) {
        for (const { status } of boardLanes) delete wanted[status]
        rebuildFailed = false
        restore = undefined
        commit(snapshot, { matches, saveScroll: replacement?.saveScroll })
        return
      }
      await measureView('board', signal, parent =>
        recoverCards(cards, snapshot.lanes, snapshot.revision, matches, parent))
      // The visible board remains interactive while its new revision is read.
    }
  }

  async function rebuild() {
    rebuildFailed = true
    const targetDepth = boardLanes.map(({ status }, index) =>
      Math.max(restore?.lanes?.[index]?.pages ?? 1, state.lanes[status]?.pages ?? 1, wanted[status] ?? 1))
    for (const delay of retryDelays) {
      if (delay) await new Promise<void>(resolve => setTimeout(resolve, delay))
      if (signal.aborted) return
      let expected: string | undefined
      const results = await measureView('board', signal, parent => Promise.allSettled(boardLanes.map(async ({ status }, index) => {
        const depth = targetDepth[index]
        let lane: BoardLane | undefined
        do {
          const next = await page(status, lane?.nextCursor, parent)
          expected ??= next.revision
          if (next.revision !== expected) throw new BoardRevisionChanged()
          lane = append(lane, next)
          const provisional = Object.values(state.lanes).every(existing => existing.revision === expected)
          if (!state.snapshot && provisional) update({ lanes: { ...state.lanes, [status]: lane } })
        } while (lane.nextCursor && lane.pages < depth)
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
        try {
          await recoverAndCommit({ revision: expected, lanes })
        } catch (reason) {
          if (revisionChanged(reason)) continue
          throw reason
        }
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
      const mode = queuedRefresh
      queuedRefresh = undefined
      void refresh(mode)
    }
  }

  async function refresh(mode: 'poll' | 'rebuild' = 'poll') {
    if (signal.aborted) return
    if (refreshing || continuing.size) {
      if (queuedRefresh !== 'rebuild') queuedRefresh = mode
      return
    }
    refreshing = true
    try {
      if (mode === 'poll' && state.snapshot && !rebuildFailed && !needsRestore(state.lanes) && !Object.keys(wanted).length) {
        const latest = await measureView('board', signal, parent =>
          readObserver<{ revision: string }>('board/revision', signal, parent))
        if (latest.revision === state.snapshot.revision) {
          restore = undefined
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
      if (state.snapshot) commit({ ...state.snapshot, lanes })
      else update({ lanes })
      setRequest(status, {})
    } catch (reason) {
      if (revisionChanged(reason)) {
        wanted[status] = previous.pages + 1
        queuedRefresh = 'rebuild'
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

export function useBoardLanes(
  query: string,
  position: RestorePosition | null | undefined,
  captureReplacement: () => BoardReplacement | undefined,
) {
  const { revision, online } = useRefresh()
  const [read, setRead] = useState<{ query: string; state: BoardState }>()
  const initial = useRef({ query, position, captureReplacement })
  useLayoutEffect(() => { initial.current = { query, position, captureReplacement } })
  const reader = useRef<ReturnType<typeof createBoardReader> | null>(null)
  const previousRevision = useRef(revision)
  useEffect(() => {
    if (!online) return
    const active = createBoardReader(query, initial.current.position,
      state => setRead({ query, state }),
      () => initial.current.query === query ? initial.current.captureReplacement() : undefined)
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
    retry: () => void reader.current?.refresh('rebuild'),
  }
}
