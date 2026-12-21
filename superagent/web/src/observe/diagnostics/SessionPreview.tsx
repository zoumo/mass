import { PageSize, useDisplayPage } from '../Pagination'
import { useEffect, useRef, useState } from 'react'
import { readObserver, savedCount, saveCount } from '../observer'
import { MarkdownBody, MarkdownText } from '../StructuredContent'
import { eventSource, type PreviewItem } from '../session-chat/protocol'
import { liveConnected, liveEnded, measureView, observerRequest } from '../telemetry'

type Item = PreviewItem & { settled?: boolean }
type HistoryPage = { events: Item[]; nextCursor?: string; observedAt: string }
type Frame = { kind: string; event?: Item }

const messages = new Set(['user.message', 'agent.message', 'agent.thinking'])
const chunks = new Set(['agent.message_chunk', 'agent.thinking_chunk'])

function messageKey(event: Item) {
  if (!event.messageId) return
  return JSON.stringify([event.type.replace(/_chunk$/, ''), event.messageId, eventSource(event)])
}

function updatePreview(rows: Item[], event: Item, saved: boolean) {
  const key = messageKey(event)
  if (saved) {
    if (event.type === 'user.message' && !eventSource(event)) return rows.filter(row => !chunks.has(row.type) || !!eventSource(row))
    return key ? rows.filter(row => messageKey(row) !== key) : rows
  }
  if (event.type === 'session.state_update' && (event.text === 'idle' || event.text === 'offline')) {
    const thread = JSON.stringify(eventSource(event))
    rows = rows.map(row => {
      if (!chunks.has(row.type) || (thread && JSON.stringify(eventSource(row)) !== thread)) return row
      return { ...row, settled: true }
    })
  }
  const index = key && chunks.has(event.type) ? rows.findIndex(row => !row.settled && messageKey(row) === key) : -1
  if (index < 0) return [...rows.filter(row => row.id !== event.id).slice(-19), event]
  const previous = rows[index]
  if (previous.truncated) return rows
  // Bound each assembled preview even for a stream that never finishes.
  const text = (previous.text ?? '') + (event.text ?? '')
  const { read } = new TextEncoder().encodeInto(text, new Uint8Array(16 * 1024))
  const next = rows.slice()
  next[index] = { ...previous, text: text.slice(0, read), truncated: event.truncated || text.length > read }
  return next
}

function Events({ events }: { events: Item[] }) {
  return (
    <ol>
      {events.map((e) => (
        <li key={e.id}>
          <time dateTime={e.at}>{e.at}</time> · {e.type}
          {e.replayed && ' · 回放'}
          {e.text && messages.has(e.type) && <MarkdownBody text={e.text}/>}
          {e.text && chunks.has(e.type) && <MarkdownText text={e.text} streaming={!e.settled}/>}
          {e.text && !messages.has(e.type) && !chunks.has(e.type) && <pre>{e.text}</pre>}
          {e.truncated && '预览已截断'}
        </li>
      ))}
    </ol>
  )
}
export default function SessionPreview({ sessionBindingId }: { sessionBindingId: string }) {
  const path = 'session-bindings/' + encodeURIComponent(sessionBindingId)
  const [history, setHistory] = useState<Item[]>([])
  const [live, setLive] = useState<Item[]>([])
  const [next, setNext] = useState('')
  const [observed, setObserved] = useState('')
  const [error, setError] = useState(false)
  const [busy, setBusy] = useState(false)
  const [connection, setConnection] = useState('正在连接')
  const [gap, setGap] = useState(false)
  const refresh = useRef<(append?: boolean) => void>(() => {})
  useEffect(() => {
    let stopped = false
    let cursors = new Set<string>()
    let pageCount = savedCount(path),
      continuation = ''
    let historyRequest: AbortController | undefined, stream: AbortController | undefined
    let retry: ReturnType<typeof setTimeout>, hint: ReturnType<typeof setTimeout> | undefined
    async function read(append = false) {
      if (append && !continuation) return
      historyRequest?.abort()
      const controller = new AbortController()
      historyRequest = controller
      const { signal } = controller
      let cursor = append ? continuation : ''
      const seen = new Set(append ? cursors : [])
      const rows: Item[] = []
      setBusy(true)
      try {
        let at = ''
        await measureView('diagnostics', signal, async parent => {
          for (let i = 0; i < (append ? 1 : pageCount); i++) {
            const page = await readObserver<HistoryPage>(
              path + '/history?' + new URLSearchParams(cursor ? { cursor } : {}),
              signal,
              parent,
            )
            rows.push(...page.events)
            cursor = page.nextCursor || ''
            at = page.observedAt
            if (!cursor) break
            if (seen.has(cursor)) throw new Error('分页游标重复')
            seen.add(cursor)
          }
        })
        if (signal.aborted) return
        setHistory((previous) => (append ? [...previous, ...rows] : rows))
        if (append) {
          pageCount++
          saveCount(path, pageCount)
        }
        cursors = seen
        continuation = cursor
        setNext(cursor)
        setObserved(at)
        setError(false)
      } catch {
        if (!signal.aborted) setError(true)
      } finally {
        if (!signal.aborted) setBusy(false)
      }
    }
    function disconnect() {
      clearTimeout(retry)
      stream?.abort()
      setConnection('连接已断开')
      setGap(true)
      setLive([])
    }
    const recent = new Set<string>()
    function receive(frame: Frame) {
      if (frame.kind === 'connected') setConnection('实时连接')
      if ((frame.kind === 'connected' || frame.kind === 'history_changed') && !hint) {
        hint = setTimeout(() => {
          hint = undefined
          void read()
        }, 300)
      }
      if ((frame.kind === 'preview' || frame.kind === 'history_changed') && frame.event) {
        const event = frame.event
        if (recent.has(event.id)) return
        recent.add(event.id)
        if (recent.size > 20) recent.delete(recent.values().next().value!)
        setLive(previous => updatePreview(previous, event, frame.kind === 'history_changed'))
      }
    }
    async function connect() {
      clearTimeout(retry)
      stream?.abort()
      if (!navigator.onLine) {
        disconnect()
        return
      }
      stream = new AbortController()
      const { signal } = stream
      recent.clear()
      setConnection('正在连接')
      let connected = false, failed = false
      try {
        const reader = await observerRequest(path + '/live', signal, response => {
          if (!response.ok || !response.body) throw new Error('实时观测不可用')
          return response.body.pipeThrough(new TextDecoderStream()).getReader()
        })
        connected = true
        liveConnected()
        try {
          let partial = ''
          while (!signal.aborted) {
            const { done, value } = await reader.read()
            if (done || signal.aborted) break
            const lines = (partial + value).split('\n')
            partial = lines.pop() || ''
            for (const line of lines) if (line) receive(JSON.parse(line) as Frame)
          }
        } finally {
          await reader.cancel().catch(() => undefined)
          reader.releaseLock()
        }
      } catch {
        failed = true
        /* Reconnection rereads the saved history. */
      } finally {
        liveEnded(connected, signal.aborted ? 'canceled' : failed ? 'error' : 'ok')
        if (!stopped && !signal.aborted) {
          disconnect()
          if (navigator.onLine) retry = setTimeout(connect, 2000)
        }
      }
    }
    refresh.current = read
    void read()
    void connect()
    window.addEventListener('online', connect)
    window.addEventListener('offline', disconnect)
    return () => {
      stopped = true
      historyRequest?.abort()
      stream?.abort()
      clearTimeout(retry)
      clearTimeout(hint)
      window.removeEventListener('online', connect)
      window.removeEventListener('offline', disconnect)
    }
  }, [path])
  const page = useDisplayPage(path, 50, history.length, {
    next, loading: busy, error: error ? '读取失败' : undefined, more: () => refresh.current(true),
  })
  return (
    <>
      <section className="paged-panel nested-page" aria-label="Session 历史">
        <h2>Session 历史</h2>
        <PageSize name="Session 历史" page={page.pagination}/>
        {observed && <p>读取时间 {observed}</p>}
        {error && <p role="status">无法读取历史。当前显示上次成功读取的记录。</p>}
        {observed && !history.length && <p>此 Session 暂无已保存的事件。</p>}
        <div className="page-body" key={page.pagination.size}><Events events={history.slice(0, page.shown)} /></div>
        {page.hasMore && (
          <button disabled={busy || page.busy} onClick={page.more}>
            加载更多 Session 历史
          </button>
        )}
        <button disabled={busy} onClick={() => refresh.current()}>
          刷新 Session 历史
        </button>
      </section>
      <section aria-label="Session 实时预览">
        <h2>Session 实时预览</h2>
        <span>{connection}</span>
        {gap && <p role="status">观测中断 · 断开期间的活动可能缺失。重新连接后会再次读取历史。</p>}
        <Events events={live} />
      </section>
    </>
  )
}
