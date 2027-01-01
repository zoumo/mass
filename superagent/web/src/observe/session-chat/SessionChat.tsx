import WorkbenchLink from '../WorkbenchLink'
import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type FormEvent, type ReactNode } from 'react'
import { ArrowLeft, ArrowUp, Bot, ChevronUp, FlaskConical, Info, List, LockKeyhole, MessageSquare, Square } from 'lucide-react'
import { Button } from '../../components/ui/button'
import { observerHome, RefreshContext, sessionChatDemoHref, useRecord, viewHref, type ViewProps } from '../observer'
import { demoBindings, demoSession } from './demo'
import { SessionUsage, useSessionUsage } from './SessionUsage'
import { Conversation, EventRows, json } from './EventRows'
import { canOpenChat, eventLabels, indexEvents, isPersistentEvent, liveSession, readOnlySession, record, recordKey, SessionControlError, SessionHistory, SessionIdentityError, streamEvents, text, workLabels, type Binding, type SessionEvent } from './protocol'
import './session-chat.css'

const targetLabel = (role: string) => role === 'router' ? 'Router Session' : role === 'issue' ? 'Issue Session' : 'Ticket Session'
const sessionRetryMs = 2000
const historyPollMs = 10_000
const repeatTapGuardMs = 350

function recoveryHint(binding: Binding) {
  const recovery = binding.state === 'pending' ? binding.recovery : undefined
  if (recovery?.closeExpectedVersion) return '原 Session 已确认不可恢复，正在重建新的 Session。'
  switch (recovery?.resume?.classification) {
    case 'attempting':
      return '正在恢复原 Session。'
    case 'waiting_online':
      return '原 Session 已接纳恢复，正在等待连接上线。'
    case 'temporarily_unavailable':
      return '原 Session 暂时无法恢复，系统将自动重试。'
    case 'owner_conflict':
      return '原 Session 已有控制者或仍有操作未结算，请联系管理员核验。'
    case 'recovery_material_missing':
      return '缺少原 Session 的恢复材料，请联系管理员核验。'
    case 'outcome_unknown':
      return '无法确认原 Session 的恢复结果，请联系管理员核验。'
    case 'failed':
      return '原 Session 恢复失败，原因未分类，请联系管理员核验。'
  }
  switch (binding.lastError) {
    case 'session_configuration_conflict':
    case 'remote_computer_configuration_changed':
      return '原 Session 的配置与绑定不匹配，请联系管理员核验。'
    case 'session_missing':
      return '找不到原 Session，请联系管理员核验。'
    default:
      return 'Session 绑定已阻塞，请联系管理员核验。'
  }
}

export default function SessionChat({ query }: ViewProps) {
  const demo = import.meta.env.DEV && !query.has('chat')
  const role = query.get('chat') === 'ticket' ? 'ticket' : 'issue'
  const [revision, setRevision] = useState(0)
  const [available, setAvailable] = useState(false)
  useEffect(() => {
    if (demo || available) return
    const timer = window.setInterval(() => {
      if (!document.hidden) setRevision(value => value + 1)
    }, sessionRetryMs)
    return () => window.clearInterval(timer)
  }, [available, demo])
  return <RefreshContext.Provider value={{
    revision,
    online: navigator.onLine,
    view: role,
  }}>
    <SessionChatRecords query={query} demo={demo} role={role} onAvailable={setAvailable}/>
  </RefreshContext.Provider>
}

function SessionChatRecords({ query, demo, role, onAvailable }: {
  query: URLSearchParams
  demo: boolean
  role: 'issue' | 'ticket'
  onAvailable: (available: boolean) => void
}) {
  const ownerID = query.get('id') || ''
  const owner = useRecord<{ title: string; issueId?: string; issueTitle?: string; sessionBindingId?: string; currentSessionBindingId?: string }>(
    !demo && ownerID ? `${role}s/${encodeURIComponent(ownerID)}` : '',
  )
  const bindingID = role === 'ticket' ? owner.data?.currentSessionBindingId : owner.data?.sessionBindingId
  const parentIssue = useRecord<{ title: string }>(role === 'ticket' && owner.data?.issueId ? 'issues/' + encodeURIComponent(owner.data.issueId) : '')
  const binding = useRecord<Binding>(bindingID ? 'session-bindings/' + encodeURIComponent(bindingID) : '')
  const [demoIndex, setDemoIndex] = useState(0)
  const target = demo ? demoBindings[demoIndex] : binding.data
  const back = demo ? viewHref('issue') : viewHref(role, ownerID)
  const title = demo ? demoIndex === 0 ? '发布评审' : '检查 README' : owner.data?.title || target?.name
  const issueID = role === 'issue' ? ownerID : owner.data?.issueId
  const issueTitle = role === 'issue' ? title : owner.data?.issueTitle || parentIssue.data?.title || issueID
  const path = demo ? undefined : { issueID, issueTitle, ticketID: role === 'ticket' ? ownerID : undefined, ticketTitle: role === 'ticket' ? title : undefined }
  const readFailed = Boolean(owner.error || binding.error)
  const current = demo || (target?.id === bindingID && target?.ownerId === ownerID && target.role === role)
  const ready = !readFailed && current && target && canOpenChat(target) && target.sessionId && target.generation
  useEffect(() => { onAvailable(Boolean(ready)) }, [onAvailable, ready])

  let unavailable = '当前没有 Session 绑定'
  let blockedID: string | undefined
  if (readFailed || (target && !current)) {
    unavailable = '无法读取 Session 绑定，正在重试。'
  } else if ((ownerID && owner.loading && !owner.data) || (bindingID && binding.loading && !target)) {
    unavailable = '正在读取 Session 绑定…'
  } else if (target?.state === 'dormant') {
    unavailable = '会话已暂停，可查看历史记录。'
  } else if (target?.handoffPending) {
    unavailable = '正在等待确认原执行进程已释放。'
    blockedID = target.id
  } else if (target?.state === 'blocked' || (target?.state === 'pending' && target.recovery?.status === 'observing')) {
    unavailable = recoveryHint(target)
    blockedID = target.id
  } else if (bindingID && target?.state !== 'revoked') {
    unavailable = '正在等待 Session 就绪…'
  }
  const navigation = <>
    <a href={back} className="sc-back" aria-label="返回" title="返回"><ArrowLeft size={17}/></a>
    {demo ? <nav className="sc-selector" aria-label="演示目标">
      {demoBindings.map((entry, index) => <Button key={entry.id} size="sm" variant="ghost"
        aria-label={targetLabel(entry.role)} aria-pressed={demoIndex === index}
        onClick={() => setDemoIndex(index)}>{entry.role === 'issue' ? 'Issue' : 'Ticket'}</Button>)}
    </nav> : import.meta.env.DEV && <a href={sessionChatDemoHref} className="sc-demo-link" aria-label="交互演示" title="交互演示">
      <FlaskConical size={15}/>
    </a>}
  </>
  return <div className="observer sc-observer">
    <main className="sc-main">
      {target && ready ? <>
          {role === 'issue' && target.previousSessionBindingId && (
            <p className="panel sc-rebuilt" role="status">
              已在新的 Session 上恢复，可继续对话。
              {' '}原会话记录仍可查：
              <WorkbenchLink kind="session" label="查看原会话绑定" href={observerHome + '?' + new URLSearchParams({ view: 'session-bindings', id: target.previousSessionBindingId })}>原会话绑定</WorkbenchLink>
            </p>
          )}
          <Chat key={JSON.stringify([target.id, target.sessionId, target.generation, target.namespace, target.name])}
            binding={target} navigation={navigation} title={title || target.name} demo={demo} path={path}/>
        </>
        : <div className="panel sc-unavailable">
          {navigation}
          <p role="status">{unavailable}
            {blockedID && <> 绑定 ID <code>{blockedID}</code></>}
          </p>
        </div>}
    </main>
  </div>
}

type Client = ReturnType<typeof liveSession> | ReturnType<typeof readOnlySession>
type Demo = ReturnType<typeof demoSession>
type Action = 'prompt' | 'cancel' | 'answer'
type Receipt = { action: Action; value: unknown; error?: string; draft?: string; promptId?: string }
type HistoryRow = { id: string; kind: 'event' | 'activity' | 'tool-result' }
type PrependView = { expanded: HistoryRow[]; anchor?: { row: HistoryRow; offset: number } }
const emptyLive: { events: SessionEvent[]; tail: SessionEvent[] } = { events: [], tail: [] }

async function readHistory(client: Client | Demo, order: 'asc' | 'desc', cursor?: string) {
  const page = await client.history(order, cursor)
  return { ...page, events: page.events.filter(isPersistentEvent) }
}

function historyRow(element: HTMLElement): HistoryRow {
  if (element.dataset.historyResult) return { id: element.dataset.historyResult, kind: 'tool-result' }
  return { id: element.dataset.eventId!, kind: element.hasAttribute('data-activity-anchor') ? 'activity' : 'event' }
}

function findHistoryRow(view: HTMLElement, { id, kind }: HistoryRow) {
  const escaped = CSS.escape(id)
  if (kind === 'tool-result') return view.querySelector(`[data-history-result="${escaped}"]`)
  const activity = kind === 'activity' ? '[data-activity-anchor]' : ':not([data-activity-anchor])'
  return view.querySelector(`[data-event-id="${escaped}"]${activity}`) ||
    view.querySelector(`[data-event-ids~="${escaped}"]${activity}`)
}

const receiptLabels: Record<string, string> = {
  controlAcknowledged: '已确认取消请求，等待状态更新',
  noActiveWork: '当前没有可取消的工作',
}
const actionLabels: Record<Action, string> = { prompt: '发送', cancel: '取消', answer: '回答' }

export function Chat({ binding, title, demo = false, access = 'control', verified = true, renderWorkspace, path, navigation }: {
  navigation?: ReactNode
  binding: Binding; title: string; demo?: boolean; access?: 'control' | 'observe' | 'history'; verified?: boolean
  renderWorkspace?: (chat: ReactNode, streamToggle: ReactNode, details: ReactNode) => ReactNode
  path?: { issueID?: string; issueTitle?: string; ticketID?: string; ticketTitle?: string }
}) {
  const readOnly = access !== 'control'
  const [connection, setConnection] = useState<'connecting' | 'ready' | 'ended'>('connecting')
  const [reason, setReason] = useState('')
  const [attempt, setAttempt] = useState(0)
  const usage = useSessionUsage(binding, verified && !demo, access === 'history', attempt)
  const [initialWork, setInitialWork] = useState('')
  const [history, setHistory] = useState<SessionEvent[]>([])
  const [{ events: live, tail }, setLive] = useState(emptyLive)
  const [next, setNext] = useState<string>()
  const [historyError, setHistoryError] = useState('')
  const [olderError, setOlderError] = useState('')
  const [historyLoaded, setHistoryLoaded] = useState(false)
  const [loading, setLoading] = useState(false)
  const [loadingOlder, setLoadingOlder] = useState(false)
  const [prependView, setPrependView] = useState<PrependView>()
  const [draft, setDraft] = useState('')
  const pendingInput = useRef<{ value: string; id: string } | undefined>(undefined)
  const [raw, setRaw] = useState(false)
  const [receipt, setReceipt] = useState<Receipt>()
  const [pending, setPending] = useState<Record<string, boolean>>({})
  const [answered, setAnswered] = useState<Record<string, boolean>>({})
  const [cancelAcknowledgedAt, setCancelAcknowledgedAt] = useState<string>()
  const client = useRef<Client | Demo | null>(null)
  const viewport = useRef<HTMLDivElement>(null)
  const demoMenu = useRef<HTMLDetailsElement>(null)
  const follow = useRef(true)
  const locks = useRef(new Set<string>())
  const ignorePointerCancelUntil = useRef(0)
  const historyProgress = useRef<{ resumeAfter?: string }>(undefined)
  const timeline = useRef(new SessionHistory())
  const refreshAll = useRef(false)
  const refreshKeys = useRef(new Map<string, string>())
  const announcements = useRef(new Map<string, string>())
  const verification = useRef<{ verified: boolean; resume?: () => void }>({ verified })
  const olderReading = useRef(false)
  const suspended = !verified && readOnly
  const rawTail = raw ? tail : emptyLive.tail
  const selection = useMemo(() => {
    if (raw) return { events: streamEvents(history, [...live, ...rawTail]) }
    const index = indexEvents(history, live.filter(event =>
      event.type !== 'session.native_event' && (demo || !isPersistentEvent(event))))
    return { events: [...index.rows.values()], index }
  }, [raw, history, live, rawTail, demo])
  const { events } = selection
  const hasEvents = events.length > 0 || (!raw && tail.some(event => event.type !== 'session.native_event'))
  const { stateUpdate, foregroundUpdate } = useMemo(() => {
    let stateUpdate: SessionEvent | undefined
    let foregroundUpdate: SessionEvent | undefined
    for (let position = live.length - 1; position >= 0; position--) {
      const event = live[position]
      if (event.type !== 'session.state_update') continue
      stateUpdate ??= event
      if (event.payload.state !== event.payload.previousState) {
        foregroundUpdate = event
        break
      }
    }
    return { stateUpdate, foregroundUpdate }
  }, [live])
  const work = stateUpdate ? text(stateUpdate.payload.state) : initialWork
  const ready = verified && connection === 'ready'
  const workStateKey = foregroundUpdate?.eventId || `connection-${attempt}`
  const running = ready && work === 'running'
  const hasDraft = Boolean(draft.trim())
  const canCancel = running && !pending.cancel && cancelAcknowledgedAt !== workStateKey
  const closed = useMemo(() => Object.fromEntries(live.filter(event => event.type === 'session.interaction_closed').map(event =>
    [text(event.payload.interaction), { closed: true, answered: false, outcome: text(event.payload.outcome) }])), [live])
  const answers = useMemo(() => {
    const answers = { ...closed }
    for (const interaction of Object.keys({ ...answered, ...pending })) {
      if (!answers[interaction] && (answered[interaction] || pending[interaction])) {
        answers[interaction] = { answered: true, closed: false, outcome: '' }
      }
    }
    return answers
  }, [closed, answered, pending])
  const hasBlockingInteraction = useMemo(() => work === 'requires_action' &&
    live.some(event => event.type === 'session.interaction_requested' &&
      event.payload.blocking !== false && !answers[text(event.payload.interaction)]?.closed),
  [work, live, answers])

  function invalidateHistory(current: Client | Demo, error: SessionIdentityError) {
    usage.invalidate.current()
    client.current = null
    current.close()
    historyProgress.current = undefined
    timeline.current = new SessionHistory()
    refreshAll.current = false
    refreshKeys.current.clear()
    announcements.current.clear()
    setHistory([])
    setLive(emptyLive)
    setNext(undefined)
    setHistoryLoaded(false)
    setLoading(false)
    setLoadingOlder(false)
    setOlderError('')
    setHistoryError(error.message)
    setReason(error.message)
    setConnection('ended')
  }

  async function readOlder(current: Client | Demo, cursor: string) {
    if (olderReading.current) return
    olderReading.current = true
    setLoadingOlder(true)
    setOlderError('')
    try {
      const page = await readHistory(current, 'desc', cursor)
      if (client.current !== current) return
      const node = viewport.current
      if (node) {
        const { top, bottom } = node.getBoundingClientRect()
        const rows = Array.from(node.querySelectorAll<HTMLElement>('[data-event-id], [data-history-result]'))
        const first = !follow.current && (rows.find(row => {
          const rect = row.getBoundingClientRect()
          return rect.height > 0 && rect.bottom > top && rect.top < bottom
        }) ?? rows.reverse().find(row => {
          const details = row.parentElement
          return details instanceof HTMLDetailsElement && details.open &&
            row.getBoundingClientRect().top < top && details.getBoundingClientRect().bottom > top
        }))
        setPrependView({
          expanded: Array.from(node.querySelectorAll<HTMLElement>('details[open] > summary[data-event-id]'), historyRow),
          anchor: first ? { row: historyRow(first), offset: first.getBoundingClientRect().top - top } : undefined,
        })
      }
      const older = page.events.slice().reverse()
      setHistory(timeline.current.page(older, true))
      setNext(page.next)
    } catch (error) {
      if (client.current === current) {
        if (error instanceof SessionIdentityError) invalidateHistory(current, error)
        else setOlderError((error as Error).message)
      }
    } finally {
      if (client.current === current) {
        setLoadingOlder(false)
        olderReading.current = false
      }
    }
  }

  useLayoutEffect(() => {
    const recovered = verified && !verification.current.verified
    verification.current.verified = verified
    if (recovered) verification.current.resume?.()
  }, [verified])

  useEffect(() => {
    setConnection('connecting')
    if (suspended) return
    setReason('')
    setInitialWork('')
    timeline.current.reconnect()
    if (historyProgress.current && !demo && access !== 'history' && timeline.current.size > 0) {
      refreshAll.current = true
    }
    setLive(previous => demo ? { ...emptyLive, events: previous.events.filter(isPersistentEvent) } : emptyLive)
    setPending({})
    setAnswered({})
    locks.current.clear()
    olderReading.current = false
    setLoadingOlder(false)
    let poll: number | undefined
    let connected = false
    let disconnected = false
    let syncing = false
    let requested = false
    const canSync = () => connected && client.current === current
    const append = (event: SessionEvent) => setLive(previous => (
      !demo && (event.type === 'agent.message_chunk' || event.type === 'session.native_event')
        ? { events: previous.events, tail: [...previous.tail, event] }
        : { events: [...previous.events, ...previous.tail, event], tail: emptyLive.tail }
    ))
    const receive = (event: SessionEvent) => {
      if (client.current !== current) return
      if (event.type === 'session.usage_update') usage.sync.current()
      if (!demo && isPersistentEvent(event)) {
        const { native, ...business } = event
        append(event)
        const updated = timeline.current.receive(native ? business : event)
        if (updated) setHistory(updated)
        requestSync()
      } else if (readOnly) {
        setLive({ ...emptyLive, events: timeline.current.preview(event) })
      } else {
        if (!demo && event.type.endsWith('_chunk')) timeline.current.chunk(event)
        append(event)
      }
    }
    const end = (reason: string) => {
      if (client.current !== current) return
      connected = false
      disconnected = true
      window.clearInterval(poll)
      setLoading(false)
      setReason(reason)
      setConnection('ended')
      if (readOnly) setLive(emptyLive)
    }
    function requestSync() {
      requested = true
      if (canSync() && verification.current.verified && !syncing) void syncHistory()
    }
    const current = demo ? demoSession(binding, receive, end)
      : readOnly ? readOnlySession(binding, access === 'observe', receive, end, event => {
        if (client.current !== current) return
        setLive({ ...emptyLive, events: timeline.current.historyChanged(event) })
        if (event && event.eventId && isPersistentEvent(event) && event.itemId) {
          const key = recordKey(event)
          if (timeline.current.hasKey(key)) {
            if (!timeline.current.hasDelivery(event.eventId)) refreshKeys.current.set(key, event.eventId)
          } else {
            if (announcements.current.size >= 50 && !announcements.current.has(key)) {
              const oldest = announcements.current.keys().next().value
              if (oldest !== undefined) announcements.current.delete(oldest)
            }
            announcements.current.set(key, event.eventId)
          }
        }
        requestSync()
      })
      : liveSession(binding, receive, end)
    client.current = current
    if (!readOnly) verification.current.resume = requestSync
    function promoteAnnouncements() {
      for (const [key, eventId] of announcements.current) {
        if (timeline.current.hasDelivery(eventId)) {
          announcements.current.delete(key)
        } else if (timeline.current.hasKey(key)) {
          refreshKeys.current.set(key, eventId)
          announcements.current.delete(key)
        }
      }
    }
    async function refreshLoadedRange(): Promise<boolean> {
      for (const [key, eventId] of [...refreshKeys.current]) {
        if (timeline.current.hasDelivery(eventId)) refreshKeys.current.delete(key)
      }
      const needAll = refreshAll.current && timeline.current.size > 0
      const passTargets = new Map<string, string>()
      for (const [key, eventId] of refreshKeys.current) {
        if (timeline.current.hasKey(key)) passTargets.set(key, eventId)
      }
      if (!needAll && passTargets.size === 0) {
        if (refreshAll.current && timeline.current.size === 0) refreshAll.current = false
        return false
      }
      const earliestKey = needAll ? timeline.current.earliestKey() : undefined
      const remaining = new Set(passTargets.keys())
      let coveredAll = !earliestKey
      timeline.current.beginRefresh()
      let cursor: string | undefined
      const updatedKeys = new Set<string>()
      for (;;) {
        const page = await readHistory(current, 'desc', cursor)
        if (!canSync()) return false
        if (page.next && page.next === cursor) throw new Error('历史翻页没有有效的游标')
        const { events: updated, changedKeys } = timeline.current.refresh(page.events)
        if (updated) setHistory(updated)
        for (const key of changedKeys) updatedKeys.add(key)
        for (const event of page.events) {
          const key = recordKey(event)
          remaining.delete(key)
          if (earliestKey && key === earliestKey) coveredAll = true
        }
        if ((coveredAll && remaining.size === 0) || !page.next) break
        if (!verification.current.verified) return false
        cursor = page.next
      }
      if (needAll) refreshAll.current = false
      for (const [key, eventId] of passTargets) {
        if (refreshKeys.current.get(key) === eventId &&
            (timeline.current.hasDelivery(eventId) || updatedKeys.has(key))) {
          refreshKeys.current.delete(key)
        }
      }
      return true
    }
    async function syncHistory() {
      syncing = true
      try {
        if (!historyProgress.current || demo || access === 'history') {
          setLoading(true)
          const page = await readHistory(current, 'desc')
          if (!canSync()) return
          if (!demo && access !== 'history' && !page.resumeAfter) throw new Error('首屏没有补读游标')
          if (access !== 'history' || !historyProgress.current) {
            setHistory(demo ? page.events : timeline.current.page(page.events.slice().reverse()))
            setNext(page.next)
            setHistoryLoaded(true)
          }
          setHistoryError('')
          setLoading(false)
          historyProgress.current = access === 'history' ? {} : { resumeAfter: page.resumeAfter }
        }
        if (demo || access === 'history') return
        while (canSync() && verification.current.verified && requested) {
          requested = false
          let more: string | undefined
          do {
            const checkpoint: string | undefined = historyProgress.current.resumeAfter
            const page = await readHistory(current, 'asc', checkpoint)
            if (!canSync()) return
            if (!page.resumeAfter || (page.next && page.resumeAfter === checkpoint)) throw new Error('补读没有有效的游标')
            if (page.events.length || timeline.current.hasPendingPreviewMatch()) setHistory(timeline.current.page(page.events))
            promoteAnnouncements()
            historyProgress.current = { resumeAfter: page.resumeAfter }
            setHistoryError('')
            more = page.next
          } while (more && verification.current.verified)
          if (!canSync() || !verification.current.verified) return
          if (await refreshLoadedRange()) setHistoryError('')
        }
      } catch (error) {
        if (!canSync()) return
        if (error instanceof SessionIdentityError) {
          window.clearInterval(poll)
          invalidateHistory(current, error)
        } else {
          setHistoryError((error as Error).message)
          if (access === 'history') end((error as Error).message)
        }
      } finally {
        syncing = false
        if (canSync()) setLoading(false)
      }
    }
    async function connect() {
      const state = await current.connect()
      if (client.current !== current || disconnected) return
      connected = true
      setInitialWork(state)
      setConnection('ready')
      requestSync()
      if (!demo && access !== 'history') poll = window.setInterval(() => {
        requestSync()
        if (navigator.onLine) usage.sync.current()
      }, historyPollMs)
    }
    void connect().catch(error => {
      if (client.current !== current) return
      if (error instanceof SessionIdentityError) invalidateHistory(current, error)
      else end(error.message)
    })
    return () => {
      verification.current.resume = undefined
      client.current = null
      current.close()
      window.clearInterval(poll)
    }
  }, [attempt, binding.id, binding.namespace, binding.name, binding.sessionId, binding.generation, demo, access, readOnly, suspended])

  useLayoutEffect(() => {
    const node = viewport.current
    if (!node || !prependView) return
    for (const key of prependView.expanded) {
      const details = findHistoryRow(node, key)?.parentElement
      if (details instanceof HTMLDetailsElement) details.open = true
    }
    const { anchor } = prependView
    if (follow.current || !anchor) return
    const rect = findHistoryRow(node, anchor.row)?.getBoundingClientRect()
    if (rect?.height) node.scrollTop += rect.top - node.getBoundingClientRect().top - anchor.offset
  }, [prependView])

  useLayoutEffect(() => {
    const node = viewport.current
    if (node && follow.current) node.scrollTop = node.scrollHeight
  }, [history, live, tail, raw, work, reason, verified, connection])

  useLayoutEffect(() => {
    const node = viewport.current
    if (!node) return
    const observer = new ResizeObserver(() => {
      if (follow.current) node.scrollTop = node.scrollHeight
    })
    observer.observe(node)
    return () => observer.disconnect()
  }, [])

  const act = useCallback(async (action: Action, value?: unknown, interaction?: string) => {
    const current = client.current
    const key = interaction || action
    if (!current || !('prompt' in current) || readOnly || !ready || locks.current.has(key) || (action === 'cancel' && !canCancel)) return
    locks.current.add(key)
    setPending(previous => ({ ...previous, [key]: true }))
    const question = text(value)
    if (action === 'prompt' && pendingInput.current?.value !== question) {
      const id = Array.from(crypto.getRandomValues(new Uint8Array(16)), byte => byte.toString(16).padStart(2, '0')).join('')
      pendingInput.current = { value: question, id }
    }
    const input = action === 'prompt' ? pendingInput.current : undefined
    try {
      const result = input ? await current.prompt(question, input.id)
        : action === 'cancel' ? await current.cancel()
        : await current.answer(interaction!, value)
      if (client.current !== current) return
      if (input) {
        const resultReceipt = record(result)
        const evidence = record(resultReceipt.evidence)
        const matching = resultReceipt.promptId === input.id
        if (!matching || evidence.sent !== 'yes' || (evidence.accepted !== 'yes' && evidence.accepted !== 'unknown')) {
          setReceipt({
            action, value: matching ? result : undefined, promptId: input.id,
            error: '无法确认消息已写出；可对相同目标重试。',
          })
          return
        }
        pendingInput.current = undefined
      }
      setReceipt({ action, value: result, draft: input?.value, promptId: input?.id })
      if (action === 'cancel' && record(result).result === 'controlAcknowledged') setCancelAcknowledgedAt(workStateKey)
      if (action === 'prompt') setDraft(previous => previous === value ? '' : previous)
      if (interaction) setAnswered(previous => ({ ...previous, [interaction]: true }))
    } catch (error) {
      if (client.current === current) setReceipt({
        action, value: error instanceof SessionControlError ? error.receipt : undefined,
        error: (error as Error).message, promptId: input?.id,
      })
    } finally {
      if (client.current === current) {
        locks.current.delete(key)
        setPending(previous => ({ ...previous, [key]: false }))
      }
    }
  }, [canCancel, readOnly, ready, workStateKey])

  function submit(event: FormEvent) {
    event.preventDefault()
    if (hasDraft) void act('prompt', draft)
  }

  function showStream(enabled: boolean) {
    follow.current = !enabled
    if (enabled) viewport.current?.scrollTo({ top: 0 })
    setRaw(enabled)
  }

  const demoClient = demo ? client.current as Demo | null : null
  const result = text(record(receipt?.value).result)
  const workLabel = !verified ? '等待确认 Session 绑定'
    : ready ? workLabels[work] || work || '工作状态未知' : connection === 'connecting' ? '正在连接' : '已断开'
  const showWorkHint = !raw && !readOnly && ready && work !== 'idle' && !running && !hasBlockingInteraction
  const recovering = pending.prompt && ['offline', 'closing'].includes(work)
  const writtenUnconfirmed = receipt?.action === 'prompt' && !receipt.error &&
    record(record(receipt.value).evidence).accepted === 'unknown'
  const receiptText = receipt && (receipt.error || (receipt.action === 'prompt'
    ? writtenUnconfirmed ? '已写出，原生接纳未知' : '已提交'
    : receiptLabels[result] || result || '已收到回执'))
  const showReceipt = receipt && (receipt.error || writtenUnconfirmed || result === 'noActiveWork' ||
    (result === 'controlAcknowledged' && ready && work === 'running' && cancelAcknowledgedAt === workStateKey))
  const reply = useMemo(() => ({
    answers, allowAnswer: !readOnly && ready, answer: (interaction: string, value: unknown) => void act('answer', value, interaction),
  }), [act, answers, readOnly, ready])

  const streamToggle = <Button size="sm" variant="ghost" aria-pressed={raw} aria-label={raw ? '返回对话' : '查看事件流'} onClick={() => showStream(!raw)}>
    {raw ? <MessageSquare size={15}/> : <List size={15}/>}<span>{raw ? '返回对话' : '事件流'}</span>
  </Button>
  const statusRows = <>
    <div><dt>连接</dt><dd>{!verified ? '等待确认 Session 绑定' : access === 'history' ? '仅历史'
      : <>{demo ? '演示' : 'massd'} · {ready ? '已订阅' : connection === 'connecting' ? '正在连接' : '已断开'}</>}</dd></div>
    {access === 'control' && <div><dt>工作状态</dt><dd>{workLabel}</dd></div>}
    {!demo && <div><dt>历史</dt><dd>{historyError || olderError ? '读取失败' : loading || loadingOlder ? '读取中' : next ? '还有更早记录' : historyLoaded ? '已读取' : '未读取'}</dd></div>}
  </>
  const lastReceipt = receipt && <details><summary>最近回执 · {actionLabels[receipt.action]}</summary>
    <p>{receiptText}</p>
    {receipt.promptId && <p>输入 ID：<code>{receipt.promptId}</code></p>}
    {receipt.draft && <pre>{receipt.draft}</pre>}
    {receipt.value !== undefined && <pre>{json(receipt.value)}</pre>}
  </details>

  const observingCurrentWork = work === 'idle' || work === 'running' || work === 'requires_action'
  const usageStale = !ready || !usage.online || usage.snapshot.attempt !== attempt || access === 'history'
    || work === 'offline' || work === 'unknown' || work === 'closing' || (access === 'observe' && !observingCurrentWork)
  const usageControl = !demo && <SessionUsage snapshot={usage.snapshot} stale={usageStale} retry={() => usage.sync.current()}/>
  const chat = <section className="sc-chat" aria-label="Session 对话">
      <header className="sc-chat-header sc-width">
        {renderWorkspace ? <div className="sc-chat-title"><h2>{title}</h2></div> : <>
          {navigation ?? <div className="sc-avatar"><Bot size={19}/></div>}
          <div className="sc-chat-title"><h1>{title}</h1><p>{targetLabel(binding.role)}</p></div>
          {path && <nav className="sc-breadcrumb" aria-label="对象路径">
            {path.issueID && <a href={viewHref('issue', path.issueID)}><small>Issue</small>{' '}{path.issueTitle || path.issueID}</a>}
            {path.ticketID && <a href={viewHref('ticket', path.ticketID, path.issueID ? { issueId: path.issueID } : {})}><small>Ticket</small>{' '}{path.ticketTitle || path.ticketID}</a>}
            <span aria-current="page"><small>Session</small><strong>{binding.name}</strong></span>
          </nav>}
          <div className="sc-header-actions">
            {streamToggle}
            {demo && <details className="sc-menu" name="session-chat-menu" ref={demoMenu}>
              <summary aria-label="演示场景" title="演示场景"><FlaskConical size={16}/></summary>
              <div className="sc-popover">
                <h2>演示场景</h2>
                <div className="sc-scenarios">
                  <Button size="sm" variant="outline" disabled={!ready || work !== 'idle'} onClick={() => {
                    if (demoMenu.current) demoMenu.current.open = false
                    showStream(true)
                    demoClient?.publish()
                  }}>查看全部事件 <small>{Object.keys(eventLabels).length} 类</small></Button>
                  {Object.entries({ permission: '工具权限', form: 'Agent 提问', url: '外部流程' }).map(([kind, label]) =>
                    <Button key={kind} size="sm" variant="outline" disabled={!ready || work !== 'idle'} onClick={() => {
                      if (demoMenu.current) demoMenu.current.open = false
                      showStream(false)
                      demoClient?.request(kind)
                    }}>{label}</Button>)}
                  <Button size="sm" variant="ghost" disabled={!ready} onClick={() => {
                    if (demoMenu.current) demoMenu.current.open = false
                    demoClient?.disconnect()
                  }}>模拟断开连接</Button>
                </div>
              </div>
            </details>}
            <details className="sc-menu" name="session-chat-menu">
              <summary aria-label="Session 详情" title="Session 详情"><Info size={16}/></summary>
              <div className="sc-popover">
                <h2>Session 详情</h2>
                <dl>
                  <div><dt>名称</dt><dd><code>{binding.name}</code></dd></div>
                  <div><dt>Session ID</dt><dd><code>{binding.sessionId}</code></dd></div>
                  {statusRows}
                </dl>
                {lastReceipt}
              </div>
            </details>
          </div>
        </>}
      </header>
      <div className="sc-viewport" ref={viewport} aria-label={raw ? '事件流' : '对话记录'} tabIndex={0} onScroll={event => {
        const node = event.currentTarget
        follow.current = node.scrollHeight - node.scrollTop - node.clientHeight < 40
      }}>
        <div className="sc-width sc-scroll-body">
          {raw && <div className="sc-stream-title"><h2>事件流</h2><span>{events.length} 条事件</span></div>}
          {next && <div className="sc-history-more"><Button size="sm" variant="ghost"
            disabled={!verified || loadingOlder || (access === 'history' && (!ready || loading))}
            onClick={() => { if (client.current) void readOlder(client.current, next) }}><ChevronUp size={14}/> 加载更早记录</Button></div>}
          {(historyError || olderError) && <p className="sc-error" role="alert">{readOnly ? '不可查看 · ' : '历史读取失败 · '}{historyError || olderError}</p>}
          {!hasEvents && (raw || readOnly || !running) && !showWorkHint && (!readOnly || !historyError) && <div className="sc-empty">
            <MessageSquare size={24}/><strong>{loading ? '正在读取历史' : raw || readOnly ? '暂无事件' : '开始对话'}</strong>
            {!loading && !raw && !readOnly && <p>发一条消息给 {targetLabel(binding.role)}。</p>}
          </div>}
          {selection.index
            ? <Conversation events={events} index={selection.index} tail={tail} targets={timeline.current.targets} running={!readOnly && running} reply={reply}/>
            : <EventRows events={events} {...reply}/>}
          {showWorkHint && <p className="sc-subtle" role="status">{recovering ? '恢复中' : workLabel}</p>}
          {(!verified || reason || (readOnly && historyError)) && <div className="sc-feedback" role="status">
            <span className="sc-error">{verified ? reason : '暂时无法读取 Session 绑定，正在重新确认 Session 绑定。'}</span>
            {verified && connection === 'ended' && <Button size="sm" variant="ghost" onClick={() => setAttempt(previous => previous + 1)}>{access === 'history' ? '重新读取' : '重新连接'}</Button>}
          </div>}
        </div>
      </div>
      <div className="sc-width sc-dock">
        {showReceipt &&
          <p className={receipt.error ? 'sc-error' : 'sc-subtle'} role="status">{receiptText}</p>}
        {readOnly ? <div className="sc-subtle sc-readonly"><LockKeyhole size={14}/><span>{access === 'history' ? '仅查看 Session 历史' : 'Router Session，仅查看'}</span>{usageControl}</div> : <><form className="sc-composer" onSubmit={submit}>
          <textarea rows={2} aria-label="消息" placeholder="继续对话…" value={draft} onChange={event => setDraft(event.target.value)}
            onKeyDown={event => {
              if (event.key === 'Enter' && !event.shiftKey && !event.nativeEvent.isComposing) {
                event.preventDefault()
                if (hasDraft) ignorePointerCancelUntil.current = 0
                event.currentTarget.form?.requestSubmit()
              }
            }}/>
          <div className="sc-composer-footer">
            {usageControl}
            {running && !hasDraft
              ? <button type="button" className="sc-primary sc-cancel" aria-label="取消工作" title="取消工作" disabled={!canCancel}
                  onClick={event => {
                    if (event.detail > 0 && performance.now() < ignorePointerCancelUntil.current) return
                    void act('cancel')
                  }}><Square size={10} fill="currentColor" strokeWidth={1}/></button>
              : <button type="submit" className="sc-primary sc-send" aria-label="发送" title="发送" disabled={!ready || pending.prompt || !hasDraft}
                  onClick={event => {
                    ignorePointerCancelUntil.current = event.detail > 0 ? performance.now() + repeatTapGuardMs : 0
                  }}>
                  <ArrowUp size={19} strokeWidth={1.5}/>
                </button>}
          </div>
        </form>
        <div className="sc-composer-hint">
          {demo && <span>原型演示</span>}<span>Enter 发送 · Shift + Enter 换行</span>
        </div></>}
      </div>
  </section>

  if (!renderWorkspace) return chat
  return renderWorkspace(chat, streamToggle, <>
    <details className="session-summary-details" open>
      <summary aria-label="Session 详情">Session 详情</summary>
      <dl>{statusRows}</dl>
    </details>
    {lastReceipt}
  </>)
}
