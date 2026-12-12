export type SessionEvent = {
  eventId: string
  sessionId: string
  namespace: string
  sessionName: string
  type: string
  time: string
  itemId?: string
  replay?: { loadId: string; nativeRecordId?: string; nativeParentId?: string }
  payload: Record<string, unknown>
}

export type Binding = {
  id: string
  role: string
  ownerId: string
  namespace: string
  name: string
  sessionId?: string
  sessionUid?: string
  state: string
  lastError?: string
  issueResumeStatus?: string
  issueRebuildStatus?: string
  previousSessionBindingId?: string
}

export type SessionWorkspaceEntry = Binding & {
  role: 'router' | 'issue' | 'ticket'
  ownerTitle: string
  issueId: string
  issueTitle: string
  current: boolean
  activityAt: string
}

export const eventLabels: Record<string, string> = {
  'user.message': '用户',
  'agent.message': 'Agent',
  'agent.message_chunk': '回复片段',
  'agent.thinking': '思考',
  'agent.thinking_chunk': '思考片段',
  'agent.tool_call': '工具调用',
  'agent.tool_call_chunk': '工具片段',
  'agent.tool_result': '工具结果',
  'session.state_update': '工作状态',
  'session.error': 'Session 错误',
  'session.unsupported_native_event': '未映射的原生事件',
  'session.info_update': 'Session 信息',
  'session.config_option_update': '配置快照',
  'session.available_commands_update': '可用命令',
  'session.usage_update': '用量',
  'session.interaction_requested': '交互请求',
  'session.interaction_closed': '交互结算',
}

export const workLabels: Record<string, string> = { idle: '空闲', running: '运行中', requires_action: '等待交互', offline: '离线', closing: '正在回收' }
export const text = (value: unknown) => typeof value === 'string' ? value : ''
export const record = (value: unknown) => value && typeof value === 'object' ? value as Record<string, unknown> : {}
export const list = (value: unknown) => Array.isArray(value) ? value.map(record) : []

const persistentTypes = new Set(['user.message', 'agent.message', 'agent.thinking', 'agent.tool_call', 'agent.tool_result'])
export const isPersistentEvent = (event: SessionEvent) => persistentTypes.has(event.type)

function recordKey(event: SessionEvent) {
  return isPersistentEvent(event) && event.itemId
    ? JSON.stringify([event.sessionId, event.type, event.itemId])
    : event.eventId
}

export function mergeEvents(history: SessionEvent[], live: SessionEvent[]) {
  const deliveries = new Set<string>()
  const rows = new Map<string, SessionEvent>()
  for (const event of [...history, ...live]) {
    if (deliveries.has(event.eventId)) continue
    deliveries.add(event.eventId)
    rows.set(recordKey(event), event)
  }
  return [...rows.values()]
}

export class SessionHistory {
  private rows = new Map<string, SessionEvent>()
  private pending = new Map<string, SessionEvent>()
  private deliveries = new Set<string>()

  receive(event: SessionEvent) {
    if (this.deliveries.has(event.eventId)) return
    this.deliveries.add(event.eventId)
    const key = recordKey(event)
    if (!this.rows.has(key)) {
      this.pending.set(key, event)
      return
    }
    this.rows.set(key, event)
    return [...this.rows.values()]
  }

  page(events: SessionEvent[], prepend = false) {
    const rows = prepend ? new Map<string, SessionEvent>() : this.rows
    for (const event of events) {
      const key = recordKey(event)
      if (this.rows.has(key) && (prepend || this.deliveries.has(event.eventId))) continue
      this.deliveries.add(event.eventId)
      rows.set(key, this.pending.get(key) ?? event)
      this.pending.delete(key)
    }
    if (prepend) this.rows = new Map([...rows, ...this.rows])
    return [...this.rows.values()]
  }
}

export function conversationEventKey(event: SessionEvent) {
  const kind = event.type.startsWith('agent.tool_') ? 'tool' : event.type.replace(/_chunk$/, '')
  const id = kind === 'tool' ? text(event.payload.toolCallId)
    : kind === 'agent.message' || kind === 'agent.thinking' ? text(event.payload.messageId) : ''
  return id ? JSON.stringify([event.sessionId, kind, id]) : recordKey(event)
}

export function conversationRows(events: SessionEvent[]) {
  const rows: SessionEvent[][] = []
  const groups = new Map<string, SessionEvent[]>()
  for (const event of events) {
    const key = conversationEventKey(event)
    const group = groups.get(key)
    if (group) group.push(event)
    else {
      const row = [event]
      groups.set(key, row)
      rows.push(row)
    }
  }
  return rows
}

type Frame = { kind: 'connected'; state: string } | { kind: 'event'; event: SessionEvent } | { kind: 'heartbeat' }
type PreviewItem = { id: string; at: string; type: string; itemId?: string; messageId?: string; toolCallId?: string; text?: string; truncated?: boolean }
type PreviewFrame = { kind: 'connected' | 'heartbeat' | 'history_changed' } | { kind: 'preview'; event: PreviewItem }
type HistoryOrder = 'asc' | 'desc'
type HistoryPage = { events: SessionEvent[]; next?: string; resumeAfter?: string }

export class SessionIdentityError extends Error {}

function historyQuery(order: HistoryOrder, cursor?: string) {
  const query = new URLSearchParams({ order })
  if (cursor) query.set('cursor', cursor)
  return query
}

const rawJSON = (JSON as typeof JSON & { rawJSON?: (source: string) => object }).rawJSON

function readFrame(data: string): Frame {
  const frame = JSON.parse(data) as Frame
  if (frame.kind === 'event' && frame.event.type === 'session.unsupported_native_event' && rawJSON) {
    // Preserve numeric tokens across JSON.parse and the expanded JSON preview.
    return JSON.parse(data, (_key, value: unknown, context?: { source?: string }) =>
      typeof value === 'number' && context?.source ? rawJSON(context.source) : value)
  }
  return frame
}

async function* readFrames<T>(body: NonNullable<Response['body']>, parse: (line: string) => T) {
  const reader = body.pipeThrough(new TextDecoderStream()).getReader()
  try {
    let partial = ''
    for (;;) {
      const { done, value } = await reader.read()
      if (done) return
      const lines = (partial + value).split('\n')
      partial = lines.pop() || ''
      for (const line of lines) if (line) yield parse(line)
    }
  } finally {
    await reader.cancel().catch(() => undefined)
    reader.releaseLock()
  }
}

export function liveSession(binding: Binding, onEvent: (event: SessionEvent) => void, onEnd: (reason: string) => void) {
  const path = '/apis/core/v1/session-bindings/' + encodeURIComponent(binding.id) + '/chat'
  const controller = new AbortController()
  const { signal } = controller
  const matches = (e: SessionEvent) => e.sessionId === binding.sessionId && e.namespace === binding.namespace && e.sessionName === binding.name
  async function request(suffix: string, command?: Record<string, unknown>) {
    const response = await fetch(path + suffix, {
      method: command ? 'POST' : 'GET', signal, credentials: 'omit', mode: 'same-origin', redirect: 'error',
      ...(command && { headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(command) }),
    })
    if (!response.ok) {
      const error = await response.json().catch(() => ({}))
      const message = error.error?.message || `Session 请求失败（HTTP ${response.status}）`
      if (!command && [403, 404, 409].includes(response.status)) throw new SessionIdentityError(message)
      throw new Error(message)
    }
    return response
  }
  async function control(command: Record<string, unknown>) {
    const response = await request('', command)
    return response.json()
  }
  async function observe(frames: AsyncGenerator<Frame>) {
    let reason = '事件流已中断'
    try {
      for await (const frame of frames) {
        if (frame.kind !== 'event') continue
        if (!matches(frame.event)) throw new Error('收到其他 Session 的事件，已关闭连接')
        onEvent(frame.event)
      }
    } catch (error) {
      if (error instanceof Error) reason = error.message
    } finally {
      if (!signal.aborted) onEnd(reason)
    }
  }
  return {
    async connect() {
      const response = await request('/live')
      if (!response.body) throw new Error('实时事件流不可用')
      const frames = readFrames(response.body, readFrame)
      const first = (await frames.next()).value
      if (!first || first.kind !== 'connected') {
        await frames.return(undefined)
        throw new Error('未收到 Session 订阅确认')
      }
      void observe(frames)
      return first.state
    },
    async history(order: HistoryOrder, cursor?: string): Promise<HistoryPage> {
      const response = await request('/history?' + historyQuery(order, cursor))
      const page = await response.json() as HistoryPage
      if (!page.events.every(matches)) throw new Error('历史包含其他 Session 的事件')
      return page
    },
    prompt: (value: string) => control({ action: 'prompt', text: value }),
    cancel: () => control({ action: 'cancel' }),
    answer: (interaction: string, answer: unknown) => control({ action: 'answer', interaction, answer }),
    close: () => controller.abort(),
  }
}

export function readOnlySession(binding: Binding, live: boolean, onEvent: (event: SessionEvent) => void,
  onEnd: (reason: string) => void, onHistoryChanged: () => void) {
  const path = '/apis/core/v1/session-bindings/' + encodeURIComponent(binding.id)
  const controller = new AbortController()
  const { signal } = controller
  const project = (item: PreviewItem): SessionEvent => ({
    eventId: item.id, time: item.at, type: item.type, itemId: item.itemId,
    namespace: binding.namespace, sessionName: binding.name, sessionId: binding.sessionId!,
    payload: item.type === 'session.state_update' ? { state: item.text }
      : item.type === 'agent.tool_call' ? { toolCallId: item.toolCallId, toolName: item.text }
      : { messageId: item.messageId, toolCallId: item.toolCallId,
        content: item.text ? [{ type: 'text', text: item.text + (item.truncated ? '\n\n（预览已截断）' : '') }] : [] },
  })
  async function request(view: 'history' | 'live', history?: URLSearchParams) {
    const query = new URLSearchParams({ view: 'workspace', sessionId: binding.sessionId!, sessionUid: binding.sessionUid! })
    history?.forEach((value, key) => query.set(key, value))
    const response = await fetch(`${path}/${view}?${query}`, { signal, credentials: 'omit', mode: 'same-origin', redirect: 'error' })
    if (!response.ok) {
      const error = await response.json().catch(() => ({}))
      const message = '无法确认此绑定的 Session 历史。'
      if ([403, 404, 409].includes(response.status) || (response.status === 503 && error.error?.retryable === false)) {
        throw new SessionIdentityError(message)
      }
      throw new Error(message)
    }
    return response
  }
  async function observe(frames: AsyncGenerator<PreviewFrame>) {
    let reason = '实时观测已断开'
    try {
      for await (const frame of frames) {
        if (signal.aborted) return
        if (frame.kind === 'preview') onEvent(project(frame.event))
        if (frame.kind === 'history_changed') onHistoryChanged()
      }
    } catch (error) {
      if (error instanceof Error) reason = error.message
    } finally {
      if (!signal.aborted) onEnd(reason)
    }
  }
  return {
    async connect() {
      if (!live) return ''
      const response = await request('live')
      if (!response.body) throw new Error('实时观测不可用')
      const frames = readFrames<PreviewFrame>(response.body, JSON.parse)
      const first = (await frames.next()).value
      if (!first || first.kind !== 'connected') {
        await frames.return(undefined)
        throw new Error('未收到 Session 订阅确认')
      }
      void observe(frames)
      return ''
    },
    async history(order: HistoryOrder, cursor?: string): Promise<HistoryPage> {
      const response = await request('history', historyQuery(order, cursor))
      const page = await response.json() as { events: PreviewItem[]; nextCursor?: string; resumeAfter?: string }
      return { events: page.events.map(project), next: page.nextCursor || undefined, resumeAfter: page.resumeAfter }
    },
    close: () => controller.abort(),
  }
}
