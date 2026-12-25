import PaneResizer from './PaneResizer'
import { lazy, Suspense, useEffect, useLayoutEffect, useRef, useState, type ComponentType, type MouseEvent } from 'react'
import { Activity, BarChart3, Boxes, CircleDot, GitBranch, ListTree, Mail, MessagesSquare, Pause, Play, Radio, RefreshCw, ShieldCheck, type LucideIcon } from 'lucide-react'
import { RefreshContext, boardReturnHref, consoleRoute, navigate, navigationViews, observerHome, observerView, useObserverLocation, viewHref, type Perspective, type ViewProps } from './observer'
import MessageView from './MessageView'
import RouterView from './RouterView'
import IssueView from './IssueView'
import TicketView from './TicketView'
import Diagnostics from './diagnostics/Diagnostics'
import TraceView from './TraceView'
import MetricsView from './MetricsView'
import WatchdogView from './WatchdogView'
import BoardView from './BoardView'

const SessionChat = lazy(() => import('./session-chat/SessionChat'))
const SessionsWorkspace = lazy(() => import('./SessionsWorkspace'))

const views = {
  board: { title: '看板', icon: Boxes, component: BoardView },
  sessions: { title: 'Sessions', icon: MessagesSquare, component: SessionsWorkspace },
  message: { title: 'Message', icon: Mail, component: MessageView },
  router: { title: 'Router', icon: GitBranch, component: RouterView },
  issue: { title: 'Issue', icon: Boxes, component: IssueView },
  ticket: { title: 'Ticket', icon: CircleDot, component: TicketView },
  trace: { title: 'Trace', icon: ListTree, component: TraceView },
  metrics: { title: 'Metrics', icon: BarChart3, component: MetricsView },
  watchdog: { title: 'Watchdog', icon: ShieldCheck, component: WatchdogView },
} satisfies Record<Perspective, { title: string; icon: LucideIcon; component: ComponentType<ViewProps> }>

export default function App() {
  const route = useObserverLocation()
  const query = route.searchParams
  const chat = query.get('chat')
  const demo = import.meta.env.DEV && query.get('prototype') === 'session-chat'
  if (route.pathname === observerHome && (chat === 'issue' || chat === 'ticket' || demo)) {
    return <Suspense fallback={null}><SessionChat query={query}/></Suspense>
  }
  return <ObserverApp route={route}/>
}

// The card and row focus rings are inset. Account for fractional scroll positions.
function fullyVisible(target: Element) {
  const box = target.getBoundingClientRect()
  for (let parent = target.parentElement; parent; parent = parent.parentElement) {
    const style = getComputedStyle(parent)
    const bounds = parent.getBoundingClientRect()
    if (style.overflowY !== 'visible' && (box.top < bounds.top - 0.5 || box.bottom > bounds.bottom + 0.5)) return false
    if (style.overflowX !== 'visible' && (box.left < bounds.left - 0.5 || box.right > bounds.right + 0.5)) return false
  }
  return box.top >= 0 && box.bottom <= innerHeight && box.left >= 0 && box.right <= innerWidth
}

function ObserverApp({ route }: { route: URL }) {
  const query = route.searchParams
  const view = observerView(route)
  const diagnostics = view === 'diagnostics'
  const detail = view === 'issue' || view === 'ticket'
  const boardPrototype = view === 'board' && query.get('prototype') !== 'legacy'
  const { component: View, title } = diagnostics ? { component: Diagnostics, title: '诊断' } : views[view]
  const [paused, setPaused] = useState(() => sessionStorage.getItem('observer-paused') === 'true')
  const [online, setOnline] = useState(navigator.onLine)
  const [revision, setRevision] = useState(0)
  const [manualRevision, setManualRevision] = useState(0)
  const pauseLabel = paused ? '恢复自动刷新' : '暂停自动刷新'
  const refreshMs = !diagnostics && view === 'metrics' ? 30000 : 5000
  const refresh = () => setRevision((tick) => tick + 1)
  const refreshNow = () => { setManualRevision(value => value + 1); refresh() }
  const visibleFocus = useRef<Element | null>(null)
  useLayoutEffect(() => {
    const target = visibleFocus.current
    visibleFocus.current = null
    if (target && target === document.activeElement && !fullyVisible(target)) {
      target.scrollIntoView({ block: 'nearest', inline: 'nearest' })
    }
  }, [online])
  useEffect(() => {
    const update = () => {
      // Preserve deliberate scrolling away from a focused item.
      const target = document.activeElement
      visibleFocus.current = target?.matches(':is(.lane-card, .message-row):focus-visible') && fullyVisible(target) ? target : null
      setOnline(navigator.onLine)
    }
    window.addEventListener('online', update)
    window.addEventListener('offline', update)
    const timer = window.setInterval(() => {
      if (!paused && !document.hidden && navigator.onLine) refresh()
    }, refreshMs)
    return () => {
      clearInterval(timer)
      window.removeEventListener('online', update)
      window.removeEventListener('offline', update)
    }
  }, [paused, refreshMs])
  function follow(event: MouseEvent) {
    const link = (event.target as Element).closest('a')
    if (
      !link ||
      event.defaultPrevented ||
      event.button ||
      event.metaKey ||
      event.ctrlKey ||
      event.altKey ||
      event.shiftKey ||
      link.target ||
      link.hasAttribute('download')
    )
      return
    const url = consoleRoute(link.href)
    if (!url) return
    event.preventDefault()
    navigate(url.pathname + url.search)
  }
  return (
    <RefreshContext.Provider value={{ revision, manualRevision, online, view, refreshNow }}>
      <div className={'observer' + (detail ? ' detail-mode' : '') + (boardPrototype ? ' prototype-mode' : '')} onClick={follow}>
        <aside className="nav-rail" aria-label="主导航">
          <div className="rail-scroll">
            <a className="rail-brand" href={observerHome} aria-label="Superagent Web 首页"><span className="brand-mark"><Activity size={17} /><i /><i /></span></a>
            <nav className="rail-links" aria-label="观察视角">
              {navigationViews.map(name => <RailItem key={name} name={name} view={view} />)}
            </nav>
            <div className="rail-tools">
              <button
                type="button"
                className="rail-item"
                title={pauseLabel}
                aria-label={pauseLabel}
                onClick={() => {
                  sessionStorage.setItem('observer-paused', String(!paused))
                  setPaused(!paused)
                }}
              >
                {paused ? <><Play size={16}/><span className="rail-paused">已暂停</span></> : <Pause size={16}/>}
                <span className="rail-label">{pauseLabel}</span>
              </button>
              <button type="button" className="rail-item" title="刷新" aria-label="刷新" onClick={refreshNow} disabled={!online}>
                <RefreshCw size={16}/><span className="rail-label">刷新</span>
              </button>
              <a className="rail-item" title="诊断" href={observerHome + '?view=internal-events'} aria-current={diagnostics ? 'page' : undefined}>
                <Activity size={16}/><span className="rail-label">诊断</span>
              </a>
            </div>
          </div>
        </aside>
        <PaneResizer pane="navigation" label="调整主导航宽度" side="left" min={56} initial={56} max={240}/>
        <div className="main-column">
          <main className="workspace">
            <h1 className="sr-only">{title}</h1>
            {!online && !(diagnostics && query.get('id')) && (
              <div className="read-error" role="alert">
                <Radio size={16} />
                浏览器已离线 · 快照已过时
              </div>
            )}
            <Suspense fallback={null}><View query={query} /></Suspense>
          </main>
        </div>
      </div>
    </RefreshContext.Provider>
  )
}

function RailItem({ name, view }: { name: typeof navigationViews[number]; view: Perspective | 'diagnostics' }) {
  const fromDetail = name === 'board' && (view === 'issue' || view === 'ticket')
  const NavIcon = views[name].icon
  return <a className="rail-item" title={views[name].title} href={fromDetail ? boardReturnHref() : viewHref(name)}
    aria-current={fromDetail || name === view ? 'page' : undefined}>
    <NavIcon size={17}/><span className="rail-label">{views[name].title}</span>
  </a>
}
