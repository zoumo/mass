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

export type BoardPosition = { path: string; card: string; left: number; tops: number[] }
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

export const RefreshContext = createContext<{ revision: number; online: boolean; view: Perspective | 'diagnostics' }>({
  revision: 0,
  online: true,
  view: defaultPerspective,
})
export const useRefresh = () => useContext(RefreshContext)

class ObserverReadError extends Error {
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

function errorText(reason: unknown) {
  return reason instanceof TypeError ? '无法连接 Core' : reason instanceof Error ? reason.message : '读取失败'
}

// Each scope owns its in-flight read. A background refresh cannot interrupt a
// slow page or an explicit "load more", while navigation/offline cancels both.
function useReadScope(path: string, online: boolean, autoPageLimit?: number) {
  const scope = useRef<{ signal: AbortSignal, busy: boolean } | null>(null)
  useEffect(() => {
    if (!path || !online) { scope.current = null; return }
    const controller = new AbortController()
    scope.current = { signal: controller.signal, busy: false }
    return () => controller.abort()
  }, [path, online, autoPageLimit])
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

type Pages<T> = ReadState<T[]> & { collection: string; next?: string; ends: number[]; cursors?: ReadonlySet<string> }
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
    observerListPages: { ...history.state?.observerListPages, [path]: 1 },
  }
}

// Keep each collection's size and expansion in the same history entry as its cursors.
export function useBatch(key: string, initial: number) {
  const [, render] = useReducer(value => value + 1, 0)
  const saved = history.state?.observerBatches?.[key]
  const size: number = saved?.size ?? initial
  const shown: number = saved?.shown ?? size
  function save(size: number, shown: number, resetPath?: string) {
    const observerBatches = { ...history.state?.observerBatches, [key]: { size, shown } }
    history.replaceState({ ...history.state, observerBatches, ...(resetPath && firstPage(resetPath)) }, '')
    render()
  }
  return { size, shown, save }
}

// Bound each complete collection read even if Core keeps returning distinct cursors.
export const maxCollectionPages = 1000

export function usePages<T>(source: string, autoPageLimit?: number) {
  const query = new URL(source, location.origin + '/')
  const initial = Number(query.searchParams.get('limit'))
  query.searchParams.delete('limit')
  const collection = query.pathname + query.search
  const batch = useBatch(source, initial)
  function sizedPath(size: number) {
    if (!source || autoPageLimit !== undefined || size === initial) return source
    const url = new URL(source, location.origin + '/')
    url.searchParams.set('limit', String(size))
    return url.pathname.slice(1) + url.search
  }
  const path = sizedPath(batch.size)
  const pagination = {
    size: batch.size, initial,
    change: (size: number) => batch.save(size, size, sizedPath(size)),
  }
  const { revision, online, view } = useRefresh()
  const [state, set] = useState<Pages<T>>({ path, collection, loading: true, ends: [] })
  const scope = useReadScope(path, online, autoPageLimit)
  function pendingPage(old: Pages<T>): Pages<T> {
    if (old.path === path) return { ...old, loading: true }
    // A size change can retain rows, but cursors belong to the exact query.
    const data = old.collection === collection ? old.data : undefined
    return { path, collection, data, loading: true, ends: [] }
  }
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
  useEffect(() => {
    const request = scope.current
    if (!request || request.busy) return
    request.busy = true
    const { signal } = request
    set(pendingPage)
    measureView(view, signal, async parent => {
      const items: T[] = []
      let next = ''
      const ends: number[] = []
      const desired = autoPageLimit ?? savedCount(path)
      const cursors = new Set<string>()
      do {
        const page = await readPage(next, cursors, signal, parent)
        items.push(...page.items)
        next = page.nextCursor || ''
        ends.push(items.length)
        if (autoPageLimit !== undefined && next && ends.length >= desired) throw new Error('分页超出上限')
      } while (next && ends.length < desired)
      if (!signal.aborted) set({ path, collection, data: items, next, ends, cursors, loading: false })
    }).catch(reason => {
      if (!signal.aborted) set(old => ({ ...old, loading: false, error: errorText(reason) }))
    }).finally(() => { request.busy = false })
  }, [path, collection, revision, online, scope, view, autoPageLimit])
  // A list size change resets only that list. A diagram can still need
  // more source pages, which the list can later reveal without another read.
  const visiblePages: number | undefined = autoPageLimit === undefined ? history.state?.observerListPages?.[path] : undefined
  function reveal(count: number) {
    history.replaceState({ ...history.state, observerListPages: { ...history.state?.observerListPages, [path]: count } }, '')
  }
  async function append(forList: boolean) {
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
      const ends = [...state.ends, data.length]
      saveCount(path, ends.length)
      if (forList && visiblePages !== undefined) reveal(ends.length)
      set({ path, collection, data, next: page.nextCursor, ends, cursors, loading: false })
    } catch (reason) {
      if (!signal.aborted) set(old => ({ ...old, loading: false, error: errorText(reason) }))
    } finally {
      request.busy = false
    }
  }
  const current = state.path === path ? state : pendingPage(state)
  const flow = { ...current, more: () => append(false) }
  if (visiblePages !== undefined && visiblePages < current.ends.length) {
    const data = current.data?.slice(0, current.ends[visiblePages - 1])
    const next = Array.from(current.cursors || [])[visiblePages - 1]
    return { ...current, data, next, pagination, flow, more() {
      reveal(visiblePages + 1)
      set(old => ({ ...old }))
    } }
  }
  return { ...current, more: () => append(true), pagination, flow }
}
