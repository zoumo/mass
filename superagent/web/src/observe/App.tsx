import { lazy, Suspense, useEffect, useState, type ComponentType, type MouseEvent } from 'react'
import { Activity, BarChart3, Boxes, CircleDot, GitBranch, ListTree, Mail, MessagesSquare, Pause, Play, Radio, RefreshCw, ShieldCheck, type LucideIcon } from 'lucide-react'
import { RefreshContext, navigate, observerHome, observerView, perspectiveFromPath, useObserverLocation, viewHref, type Perspective, type ViewProps } from './observer'
import MessageView from './MessageView'
import RouterView from './RouterView'
import IssueView from './IssueView'
import IssueConversation from './IssueConversation'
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
  'issue-conversation': { title: 'Issue 会话', icon: MessagesSquare, component: IssueConversation },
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

function ObserverApp({ route }: { route: URL }) {
  const query = route.searchParams
  const view = observerView(route)
  const diagnostics = view === 'diagnostics'
  const boardPrototype = view === 'board' && query.get('prototype') !== 'legacy'
  const { component: View, title } = diagnostics ? { component: Diagnostics, title: '诊断' } : views[view]
  const [paused, setPaused] = useState(() => sessionStorage.getItem('observer-paused') === 'true')
  const [online, setOnline] = useState(navigator.onLine)
  const [revision, setRevision] = useState(0)
  const pauseLabel = paused ? '恢复自动刷新' : '暂停自动刷新'
  const refreshMs = !diagnostics && view === 'metrics' ? 30000 : 5000
  const refresh = () => setRevision((tick) => tick + 1)
  useEffect(() => {
    const update = () => setOnline(navigator.onLine)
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
    const url = new URL(link.href)
    if (url.origin !== location.origin || (url.pathname !== observerHome && !perspectiveFromPath(url.pathname))) return
    event.preventDefault()
    navigate(url.pathname + url.search)
  }
  return (
    <RefreshContext.Provider value={{ revision, online, view }}>
      <div className={'observer' + (query.get('id') && (view === 'issue' || view === 'ticket') ? ' detail-mode' : '') + (boardPrototype ? ' prototype-mode' : '')} onClick={follow}>
        <aside className="nav-rail" aria-label="主导航">
          <a className="rail-brand" href={observerHome} aria-label="Superagent Web 首页"><span className="brand-mark"><Activity size={17} /><i /><i /></span></a>
          <nav className="rail-links" aria-label="观察视角">
            {(['board', 'sessions', 'router', 'message', 'trace', 'metrics', 'issue', 'ticket', 'issue-conversation'] as const).map(name => <RailItem key={name} name={name} view={view} diagnostics={diagnostics} />)}
          </nav>
          <div className="rail-tools">
            {!boardPrototype && <>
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
                {paused ? <Play size={16}/> : <Pause size={16}/>}
              </button>
              <button type="button" className="rail-item" title="刷新" aria-label="刷新" onClick={refresh} disabled={!online}>
                <RefreshCw size={16}/>
              </button>
            </>}
            <a className="rail-item" title="诊断" href={observerHome + '?view=internal-events'} aria-current={diagnostics ? 'page' : undefined}>
              <Activity size={16}/>
            </a>
          </div>
        </aside>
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

function RailItem({ name, view, diagnostics }: { name: Perspective; view: Perspective | 'diagnostics'; diagnostics: boolean }) {
  const NavIcon = views[name].icon
  return <a className="rail-item" title={views[name].title} href={viewHref(name)} aria-current={!diagnostics && name === view ? 'page' : undefined}><NavIcon size={17}/></a>
}
