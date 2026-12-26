import { createContext, useContext, useEffect, useReducer, useRef, useState, useSyncExternalStore } from 'react'
import type { Context } from '@opentelemetry/api'
import type { WorkbenchRow, Page } from '../workbench'
import { measureView, observerRequest } from './telemetry'

export const navigationViews = ['board', 'sessions', 'router', 'message', 'trace', 'metrics', 'watchdog'] as const
const perspectives = [...navigationViews, 'issue', 'ticket'] as const
export type Perspective = typeof perspectives[number]
const defaultPerspective = 'board'
export const observerHome = import.meta.env.BASE_URL
export type ViewProps = { query: URLSearchParams }
export type MessageRecord = WorkbenchRow & {
  id: string
  sourceMessageId?: string
  accountId?: string
  eventId?: string
}

export const sessionChatDemoHref = observerHome + '?prototype=session-chat'

export function perspectiveFromPath(path: string): Perspective | undefined {
  return perspectives.find(view => path === observerHome + view)
}

export function consoleRoute(href: string | null) {
  if (!href) return null
  const url = URL.parse(href, location.origin)
  if (!url || url.origin !== location.origin) return null
  const id = url.searchParams.get('id')
  if (url.pathname === observerHome + 'issue-conversation') {
    return new URL(viewHref('issue', id || ''), location.origin)
  }
  const view = perspectiveFromPath(url.pathname)
  if (!id && (view === 'issue' || view === 'ticket')) {
    return new URL(viewHref(view, '', { issueId: url.searchParams.get('issueId') || '' }), location.origin)
  }
  return url.pathname === observerHome || view ? url : null
}

export function observerView(url: URL): Perspective | 'diagnostics' {
  const fromPath = perspectiveFromPath(url.pathname)
  if (fromPath) return fromPath
  if (url.searchParams.get('mode') === 'records' || url.searchParams.get('view')) {
    return 'diagnostics'
  }
  return defaultPerspective
}

export function viewHref(view: Perspective, id = '', filters: Record<string, string> = {}): string {
  if (!id && (view === 'issue' || view === 'ticket')) {
    return view === 'ticket' && filters.issueId ? viewHref('issue', filters.issueId) : observerHome + 'board'
  }
  const query = new URLSearchParams()
  if (id) query.set('id', id)
  for (const [key, value] of Object.entries(filters)) if (value) query.set(key, value)
  return observerHome + view + (query.size ? '?' + query : '')
}

export type BoardLanePosition = { pages: number; anchor?: { card: string; index: number; offset: number } }
export type BoardSelection = { lane: number; index: number }
export type BoardPosition = {
  path: string; card: string; left: number; viewportTop?: number; tops: number[]
  lanes?: BoardLanePosition[]
  selection?: BoardSelection
}
let pendingBoardReturn: BoardPosition | undefined

export function boardReturnHref(): string {
  return history.state?.observerBoard?.path || viewHref('board')
}

export type WorkbenchFilter = 'current' | 'all' | 'blocked'
export type WorkbenchFilterState = {
  filter: WorkbenchFilter
  showCompleted: boolean
}

const workbenchFilters = new Set<WorkbenchFilter>(['current', 'all', 'blocked'])

export function readWorkbenchFilterState(query: URLSearchParams): WorkbenchFilterState {
  const raw = query.get('filter')
  const filter = raw && workbenchFilters.has(raw as WorkbenchFilter) ? raw as WorkbenchFilter : 'current'
  const showCompleted = query.get('showCompleted') === '1' || query.get('completed') === '1'
  return { filter, showCompleted }
}

export function withWorkbenchFilterState(query: URLSearchParams, state: WorkbenchFilterState) {
  const next = new URLSearchParams(query)
  next.set('filter', state.filter)
  if (state.showCompleted) next.set('showCompleted', '1')
  else {
    next.delete('showCompleted')
    next.delete('completed')
  }
  return next
}

/** Create a workbench URL while retaining the existing object/deep-link id. */
export function workbenchHref(view: Perspective, state: WorkbenchFilterState, id = '', query?: URLSearchParams) {
  const next = withWorkbenchFilterState(query || new URLSearchParams(), state)
  if (id) next.set('id', id)
  else next.delete('id')
  return observerHome + view + (next.size ? '?' + next : '')
}

export function navigate(href: string, resetPage?: string) {
  const current = location.pathname + location.search
  if (href === current) return
  if (href === history.state?.observerBoard?.path && href === history.state.observerPrevious) {
    pendingBoardReturn = history.state.observerBoard
    history.back()
    return
  }
  const target = new URL(href, location.origin)
  const previous = new URL(current, location.origin)
  const workspace = (url: URL) => {
    const view = observerView(url)
    return view === 'diagnostics' ? `diagnostics:${url.searchParams.get('view') || ''}` : view
  }
  const next = { ...history.state, observerPrevious: current }
  if (resetPage) Object.assign(next, firstPage(resetPage))
  // Keep the card position within the detail chain and its explicit return paths.
  const destination = workspace(target)
  if (destination !== 'router') delete next.observerRouterFlowLimit
  const detail = destination === 'issue' || destination === 'ticket'
  if (!detail && !target.searchParams.get('returnTo') && href !== next.observerBoard?.path) delete next.observerBoard
  history.pushState(next, '', href)
  if (destination !== workspace(previous)) window.scrollTo(0, 0)
  window.dispatchEvent(new PopStateEvent('popstate'))
}

const listenLocation = (onChange: () => void) => {
  function onPopState() {
    const board = pendingBoardReturn
    pendingBoardReturn = undefined
    // Back preserves Forward. Reconcile filter edits before React reads the restored entry.
    if (board && (location.pathname + location.search !== board.path || !history.state?.observerBoard)) {
      history.replaceState({ ...history.state, observerBoard: board }, '', board.path)
    }
    onChange()
  }
  window.addEventListener('popstate', onPopState)
  return () => window.removeEventListener('popstate', onPopState)
}
export function useObserverLocation() {
  return new URL(useSyncExternalStore(listenLocation, () => location.href))
}

export const RefreshContext = createContext<{ revision: number; manualRevision?: number; online: boolean; view: Perspective | 'diagnostics' }>({
  revision: 0,
  online: true,
  view: defaultPerspective,
})
export const useRefresh = () => useContext(RefreshContext)

export class ObserverReadError extends Error {
  constructor(readonly status: number) {
    super(status === 404 ? '记录缺失（404）' : `读取失败（HTTP ${status}）`)
  }
}

export async function readObserver<T>(path: string, signal: AbortSignal, parent?: Context): Promise<T> {
  return observerRequest(path, signal, response => {
    if (!response.ok) throw new ObserverReadError(response.status)
    return response.json() as Promise<T>
  }, parent)
}

export function errorText(reason: unknown) {
  return reason instanceof TypeError ? '无法连接 Core' : reason instanceof Error ? reason.message : '读取失败'
}

type ReadScope = {
  signal: AbortSignal
  busy: boolean
  manualRevision?: number
  pendingRefresh?: () => void
}

function finishPageRead(request: ReadScope) {
  request.busy = false
  const refresh = request.pendingRefresh
  request.pendingRefresh = undefined
  if (!request.signal.aborted) refresh?.()
}

// Each scope owns its in-flight read. A background refresh cannot interrupt a
// slow page or an explicit "load more", while navigation/offline cancels both.
function useReadScope(path: string, online: boolean, generation?: number) {
  const scope = useRef<ReadScope | null>(null)
  useEffect(() => {
    if (!path || !online) { scope.current = null; return }
    const controller = new AbortController()
    scope.current = { signal: controller.signal, busy: false }
    return () => controller.abort()
  }, [path, online, generation])
  return scope
}

type ReadState<T> = { path: string, data?: T, loading: boolean, error?: string }
export function useRecord<T>(path: string, keepDataOnError?: (status?: number) => boolean) {
  const { revision, online, view } = useRefresh()
  const [state, set] = useState<ReadState<T>>({ path, loading: true })
  const scope = useReadScope(path, online)
  useEffect(() => {
    const request = scope.current
    if (!request || request.busy) return
    request.busy = true
    set(old => old.path === path ? { ...old, loading: true } : { path, loading: true })
    measureView(view, request.signal, parent => readObserver<T>(path, request.signal, parent)).then(data => {
      if (!request.signal.aborted) set({ path, data, loading: false })
    }).catch(reason => {
      if (request.signal.aborted) return
      const keepData = !keepDataOnError || keepDataOnError(reason instanceof ObserverReadError ? reason.status : undefined)
      set(old => ({ path, data: keepData && old.path === path ? old.data : undefined, loading: false, error: errorText(reason) }))
    }).finally(() => { request.busy = false })
  }, [path, revision, online, scope, view, keepDataOnError])
  return state.path === path ? state : { path, loading: true, data: undefined, error: undefined }
}

type PageBoundary = { end: number; next?: string }
type Pages<T> = ReadState<T[]> & {
  next?: string; boundaries: PageBoundary[]; flowError?: string; snapshot: number; cursors?: ReadonlySet<string>
}
export function savedCount(path: string): number {
  return history.state?.observerPages?.[path] || 1
}

export function saveCount(path: string, count: number) {
  history.replaceState({ ...history.state, observerPages: { ...history.state?.observerPages, [path]: count } }, '')
}

function firstPage(path: string) {
  return {
    observerPages: { ...history.state?.observerPages, [path]: 1 },
    observerScroll: { ...history.state?.observerScroll, [path]: 0 },
  }
}

// Bound each complete collection read even if Core keeps returning distinct cursors.
export const maxCollectionPages = 1000

export function usePages<T>(path: string, autoPageLimit?: number) {
  const { revision, manualRevision = 0, online, view } = useRefresh()
  const empty: Pages<T> = { path, loading: true, boundaries: [], snapshot: manualRevision }
  const [state, set] = useState(empty)
  const scope = useReadScope(path, online, autoPageLimit)
  async function readPage(cursor: string, cursors: Set<string>, signal: AbortSignal, parent?: Context) {
    const url = new URL(path, location.origin + '/')
    if (cursor) url.searchParams.set('cursor', cursor)
    const page = await readObserver<Page<T>>(url.pathname.slice(1) + url.search, signal, parent)
    if (page.nextCursor) {
      if (cursors.has(page.nextCursor)) throw new Error('分页游标重复')
      cursors.add(page.nextCursor)
    }
    return page
  }
  useEffect(function refreshPages() {
    const request = scope.current
    if (!request) return
    if (request.busy) {
      // Coalesce explicit refreshes without cancelling a continuation or queuing polls.
      if (request.manualRevision !== manualRevision) request.pendingRefresh = refreshPages
      return
    }
    request.manualRevision = manualRevision
    request.busy = true
    const { signal } = request
    set(old => old.path === path ? { ...old, loading: true } : empty)
    measureView(view, signal, async parent => {
      const items: T[] = []
      const boundaries: PageBoundary[] = []
      let next = ''
      const desired = autoPageLimit ?? Math.max(savedCount(path), savedCount('flow/' + path))
      const cursors = new Set<string>()
      do {
        const page = await readPage(next, cursors, signal, parent)
        items.push(...page.items)
        next = page.nextCursor || ''
        boundaries.push({ end: items.length, next })
        if (autoPageLimit !== undefined && next && boundaries.length >= desired) throw new Error('分页超出上限')
      } while (next && boundaries.length < desired)
      if (!signal.aborted) set({ path, data: items, next, boundaries, snapshot: manualRevision, cursors, loading: false })
    }).catch(reason => {
      if (!signal.aborted) set(old => ({ ...old, loading: false, error: errorText(reason) }))
    }).finally(() => finishPageRead(request))
  }, [path, revision, manualRevision, online, scope, view, autoPageLimit])
  async function append(forFlow: boolean) {
    const request = scope.current
    const cursor = state.next
    if (!online || !cursor || !request || request.signal.aborted || state.loading || request.busy) return
    request.busy = true
    const { signal } = request
    set(old => ({ ...old, loading: true }))
    try {
      const cursors = new Set(state.cursors)
      const page = await measureView(view, signal, parent => readPage(cursor, cursors, signal, parent))
      if (signal.aborted) return
      const data = [...state.data || [], ...page.items]
      const boundaries = [...state.boundaries, { end: data.length, next: page.nextCursor }]
      saveCount(forFlow ? 'flow/' + path : path, boundaries.length)
      set({ path, data, next: page.nextCursor, boundaries, cursors, snapshot: state.snapshot, loading: false })
    } catch (reason) {
      const field = forFlow ? 'flowError' : 'error'
      if (!signal.aborted) set(old => ({ ...old, loading: false, [field]: errorText(reason) }))
    } finally {
      finishPageRead(request)
    }
  }
  const current = state.path === path ? state : empty
  return { ...current, more: () => append(false), moreForFlow: () => append(true) }
}

// Consumers share one cursor chain. A flow whose list can reset independently
// must also record the pages it consumes from the list's cache.
export function useFlowPages<T>(path: string, flowRange: 'shared' | 'independent' = 'shared') {
  const pages = usePages<T>(path)
  const [, render] = useReducer(value => value + 1, 0)

  function range(key: string, append: () => Promise<void>) {
    const count = savedCount(key)
    const boundary = count < pages.boundaries.length ? pages.boundaries[count - 1] : undefined
    return {
      data: boundary ? pages.data?.slice(0, boundary.end) : pages.data,
      next: boundary ? boundary.next : pages.next,
      async more() {
        if (!boundary) return append()
        saveCount(key, count + 1)
        render()
      },
    }
  }

  const flow = flowRange === 'independent'
    ? range('flow/' + path, pages.moreForFlow)
    : { more: pages.moreForFlow }
  return {
    ...pages,
    ...range(path, pages.more),
    flow: { ...pages, ...flow, path: path + '/' + pages.snapshot, error: pages.flowError },
  }
}
