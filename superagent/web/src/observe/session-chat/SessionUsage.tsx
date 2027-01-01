import { useEffect, useId, useRef, useState } from 'react'
import { Download, Upload } from 'lucide-react'
import { checkSessionRead, sessionTargetQuery, SessionIdentityError, type Binding } from './protocol'

type Usage = {
  sessionId: string
  namespace: string
  name: string
  bindingGeneration: number
  contextUsage?: { usedTokens: number; windowTokens?: number } | null
  tokenUsage?: { totalTokens: number; cacheReadTokens?: number; cacheWriteTokens?: number }
}

type Snapshot = { data?: Usage; attempt?: number; failed?: boolean; invalid?: boolean }

export function useSessionUsage(binding: Binding, enabled: boolean, history: boolean, attempt: number) {
  const { id, sessionId, namespace, name, generation } = binding
  const [snapshot, setSnapshot] = useState<Snapshot>({})
  const [online, setOnline] = useState(navigator.onLine)
  const sync = useRef<() => void>(() => {})
  const invalidate = useRef<() => void>(() => {})
  useEffect(() => {
    if (!enabled || !sessionId || !generation) return
    const query = sessionTargetQuery({ ...binding, id, sessionId, namespace, name, generation })
    const path = '/apis/core/v1/session-bindings/' + encodeURIComponent(id) + '/usage?' + query
    const controller = new AbortController()
    const { signal } = controller
    let reading = false
    let pending = false
    async function read() {
      if (signal.aborted || (!history && document.hidden)) return
      if (reading) {
        pending = true
        return
      }
      reading = true
      try {
        const response = await fetch(path, { signal, credentials: 'omit', mode: 'same-origin', redirect: 'error', cache: 'no-store' })
        await checkSessionRead(response, '无法确认此绑定的 Session 用量。')
        const data: Usage = await response.json()
        if (data.sessionId !== sessionId || data.namespace !== namespace || data.name !== name || data.bindingGeneration !== generation) throw new SessionIdentityError()
        if (!signal.aborted) setSnapshot({ data, attempt })
      } catch (error) {
        if (!signal.aborted) setSnapshot(previous => error instanceof SessionIdentityError
          ? { failed: true } : { ...previous, failed: true })
      } finally {
        reading = false
        if (pending) {
          pending = false
          void read()
        }
      }
    }
    sync.current = read
    invalidate.current = () => {
      controller.abort()
      setSnapshot({ invalid: true })
    }
    function offline() { setOnline(false) }
    function reconnect() {
      setOnline(true)
      void read()
    }
    void read()
    if (!history) {
      document.addEventListener('visibilitychange', read)
      setOnline(navigator.onLine)
      window.addEventListener('offline', offline)
      window.addEventListener('online', reconnect)
    }
    return () => {
      controller.abort()
      document.removeEventListener('visibilitychange', read)
      window.removeEventListener('offline', offline)
      window.removeEventListener('online', reconnect)
    }
  }, [id, sessionId, namespace, name, generation, enabled, history, attempt])
  return { snapshot, sync, invalidate, online }
}

const tokens = (value?: number) => value?.toLocaleString('en-US') ?? '—'

export function SessionUsage({ snapshot, stale, retry }: { snapshot: Snapshot; stale: boolean; retry: () => void }) {
  const panelId = useId()
  const root = useRef<HTMLDivElement>(null)
  const trigger = useRef<HTMLButtonElement>(null)
  const touch = useRef(false)
  const leaveTimer = useRef<number>(undefined)
  const [open, setOpen] = useState(false)
  const { data, failed } = snapshot
  const context = data?.contextUsage
  const total = data?.tokenUsage
  const percent = context?.windowTokens && context.windowTokens > 0
    ? Math.round(context.usedTokens / context.windowTokens * 1000) / 10 : undefined
  const fill = Math.min(100, Math.max(0, percent ?? 0))
  const rate = percent == null ? '—' : percent + '%'
  const missing = data ? '未上报' : '…'
  const ring = <svg aria-hidden="true" className="sc-usage-ring" viewBox="0 0 22 22" fill="none" strokeWidth="2.7">
    <circle cx="11" cy="11" r="8.5" stroke="#40414f"/>
    {fill > 0 && <circle cx="11" cy="11" r="8.5" stroke="currentColor" pathLength="100" strokeDasharray={fill + ' 100'} strokeLinecap="round"/>}
  </svg>

  function show() {
    window.clearTimeout(leaveTimer.current)
    setOpen(true)
  }

  useEffect(() => {
    if (!open) return
    function outside(event: PointerEvent) {
      if (!root.current?.contains(event.target as Node)) setOpen(false)
    }
    function escape(event: KeyboardEvent) {
      if (event.key !== 'Escape') return
      if (root.current?.contains(document.activeElement)) trigger.current?.focus()
      setOpen(false)
    }
    document.addEventListener('pointerdown', outside)
    document.addEventListener('keydown', escape)
    return () => {
      window.clearTimeout(leaveTimer.current)
      document.removeEventListener('pointerdown', outside)
      document.removeEventListener('keydown', escape)
    }
  }, [open])

  return <div ref={root} className="sc-usage-control" data-high={fill >= 90}
    onPointerEnter={event => { if (event.pointerType === 'mouse') show() }}
    onPointerLeave={event => {
      if (event.pointerType === 'mouse' && !root.current?.matches(':has(:focus-visible)')) {
        const movingUp = event.clientY <= event.currentTarget.getBoundingClientRect().top
        leaveTimer.current = window.setTimeout(() => setOpen(false), movingUp ? 750 : 220)
      }
    }}
    onBlur={event => { if (!event.currentTarget.contains(event.relatedTarget)) setOpen(false) }}>
    <button type="button" className="sc-usage-trigger" ref={trigger} aria-label={'Session 用量 · 上下文 ' + rate}
      aria-expanded={open} aria-controls={panelId} aria-describedby={panelId + '-details'}
      onPointerDown={event => { touch.current = event.pointerType !== 'mouse' }}
      onFocus={event => { if (event.currentTarget.matches(':focus-visible')) show() }}
      onClick={event => {
        if (open && (event.detail === 0 || touch.current)) setOpen(false)
        else show()
      }}>
      {ring}
    </button>
    <div hidden={!open} id={panelId} role="group" aria-label="Session 用量" className="sc-usage-panel">
      <div id={panelId + '-details'}>
        {data && <div className="sc-usage-notice">{stale || failed ? '上次记录' : '最近记录'}{failed && ' · 同步失败'}</div>}
        {snapshot.invalid ? '无法确认 Session 用量' : failed && !data ? '用量读取失败' : <>
          <div className="sc-usage-context">
            <div className="sc-usage-row">
              <span>{ring}上下文 {percent != null && <b>{rate}</b>}</span>
              <strong>{context ? tokens(context.usedTokens) : context === null ? '未知' : missing}
                {context && (percent == null ? ' tokens' : <span> / {tokens(context.windowTokens)}</span>)}
              </strong>
            </div>
            {percent != null && <div className="sc-usage-track"><div style={{ width: fill + '%' }}/></div>}
          </div>
          <div className="sc-usage-row" title="缺少原生总量时，按已上报回合估算。">
            <span>累计 tokens</span>
            <strong>{total ? tokens(total.totalTokens) : missing}</strong>
          </div>
          <div className="sc-usage-row"><span><Download aria-hidden="true" size={15}/>缓存读</span><strong>{tokens(total?.cacheReadTokens)}</strong></div>
          <div className="sc-usage-row" title="创建缓存使用的 token"><span><Upload aria-hidden="true" size={15}/>缓存写</span><strong>{tokens(total?.cacheWriteTokens)}</strong></div>
        </>}
        {total && <span className="sr-only">缺少原生总量时，按已上报回合估算。</span>}
      </div>
      {failed && <button type="button" onClick={() => {
        trigger.current?.focus()
        retry()
      }}>重试</button>}
    </div>
  </div>
}
