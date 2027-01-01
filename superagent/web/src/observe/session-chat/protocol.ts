import type { BindingConfiguration } from '../../workbench'

type SessionRef = { namespace: string; name: string }
type AgentOrigin = { runtimeName: string; sessionId: string }

export type SessionEvent = {
  eventId: string
  sessionRef: SessionRef
  agent?: AgentOrigin
  type: string
  time: string
  itemId?: string
  _meta?: { codex?: { sourceThreadId?: string; parentThreadId?: string }; claude?: { agentId?: string; parentToolUseId?: string } }
  replay?: { loadId: string; nativeRecordId?: string; nativeParentId?: string }
  native?: { agentType: string; raw: Record<string, unknown> }
  payload: Record<string, unknown>
}

export type Binding = {
  id: string
  role: string
  ownerId: string
  namespace: string
  name: string
  sessionId?: string
  generation: number
  state: string
  lastError?: string
  recovery?: { status: string; resume?: { classification: string }; closeExpectedVersion?: string }
  handoffPending?: boolean
  retiredReason?: string
  previousSessionBindingId?: string
}

function sessionTarget(binding: Binding) {
  return { namespace: binding.namespace, name: binding.name, sessionId: binding.sessionId!, bindingGeneration: binding.generation }
}

export function sessionTargetQuery(binding: Binding) {
  const { bindingGeneration, ...target } = sessionTarget(binding)
  return new URLSearchParams({ ...target, bindingGeneration: String(bindingGeneration) })
}

export function canOpenChat(binding: Binding) {
  return binding.state === 'ready' || (binding.state === 'pending' && binding.lastError === 'session_archived')
}

export type SessionWorkspaceEntry = Binding & BindingConfiguration & {
  role: 'router' | 'issue' | 'ticket'
  ownerTitle: string
  issueId: string
  issueTitle: string
  current: boolean
  activityAt: string
}

export const eventLabels: Record<string, string> = {
  'user.message': '用户',
  'dialogue.user': '用户侧输入',
  'session.history_coverage': '原生历史覆盖',
  'agent.message': 'Agent',
  'agent.message_chunk': '回复片段',
  'agent.thinking': '思考',
  'agent.thinking_chunk': '思考片段',
  'agent.tool_call': '工具调用',
  'agent.tool_call_chunk': '工具片段',
  'agent.tool_result': '工具结果',
  'session.state_update': '工作状态',
  'session.error': 'Session 错误',
  'session.native_event': '原生事件',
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

const persistentTypes = new Set(['user.message', 'dialogue.user', 'agent.message', 'agent.thinking', 'agent.tool_call', 'agent.tool_result', 'session.history_coverage'])
export const isPersistentEvent = (event: SessionEvent) => persistentTypes.has(event.type)
export const isUserEvent = (event: SessionEvent) => event.type === 'dialogue.user' || event.type === 'user.message'

export function userEventLabel(event: SessionEvent) {
  if (event.type !== 'dialogue.user') return '用户'
  const { kind, conflict, ambiguous, source, evidence } = event.payload
  if (kind === 'unverified' || conflict || ambiguous) return '原生输入 · 归属待核'
  if (kind !== 'human') return '非用户主线输入'
  if (source === 'local') return evidence === 'accepted' ? '用户 · 原生已接纳' : '用户 · 已写出'
  return event.payload.author === 'unknown' ? '用户 · 作者未知' : '用户'
}

export function recordKey(event: SessionEvent) {
  return isPersistentEvent(event) && event.itemId
    ? JSON.stringify([...observationKey(event), event.type, event.itemId])
    : event.eventId
}

export function indexEvents(history: SessionEvent[], live: SessionEvent[]) {
  const deliveries = new Set<string>()
  const rows = new Map<string, SessionEvent>()
  for (const event of [...history, ...live]) {
    if (deliveries.has(event.eventId)) continue
    deliveries.add(event.eventId)
    rows.set(recordKey(event), event)
  }
  return { deliveries, rows }
}

export function mergeEvents(history: SessionEvent[], live: SessionEvent[]) {
  return [...indexEvents(history, live).rows.values()]
}

export function streamEvents(history: SessionEvent[], live: SessionEvent[]) {
  const historyVersions = new Map(history.map(event => [recordKey(event), event.eventId]))
  const deliveries = new Map<string, SessionEvent>()
  for (const event of live) {
    // Keep the selected version of an ordinary business item, plus every
    // delivery that carries live-only native details.
    const version = historyVersions.get(recordKey(event))
    if (!event.native && version !== undefined && version !== event.eventId) continue
    deliveries.set(event.eventId, event)
  }
  const overlap = history.findIndex(event => deliveries.has(event.eventId))
  if (overlap < 0) return [...history, ...deliveries.values()]

  // Earlier history precedes the live stream. Within the overlap, shared
  // IDs anchor history-only rows while the live stream supplies each event
  // and its position, including native details that history cannot provide.
  const merged = history.slice(0, overlap)
  const beforeDelivery = new Map<string, SessionEvent[]>()
  let historical: SessionEvent[] = []
  for (const event of history.slice(overlap + 1)) {
    if (deliveries.has(event.eventId)) {
      beforeDelivery.set(event.eventId, historical)
      historical = []
    } else {
      historical.push(event)
    }
  }
  for (const [id, event] of deliveries) {
    for (const row of beforeDelivery.get(id) ?? []) merged.push(row)
    merged.push(event)
  }
  return [...merged, ...historical]
}

function liveCorrelations() {
  return { calls: new Map<string, string>(), chunks: new Map<string, SessionEvent[]>() }
}

export class SessionHistory {
  private rows = new Map<string, SessionEvent>()
  private pending = new Map<string, SessionEvent>()
  private deliveries = new Map<string, 'page' | 'live'>()
  private sourced = liveCorrelations()
  private unattributed = liveCorrelations()
  private previews: SessionEvent[] = []
  private pendingPreviews = new WeakMap<SessionEvent, { announced?: boolean; candidate?: string }>()
  private liveDuringRefresh = new Set<string>()
  readonly targets = new WeakMap<SessionEvent, string>()

  get size() {
    return this.rows.size
  }

  has(event: SessionEvent) {
    return this.rows.has(recordKey(event))
  }

  hasKey(key: string) {
    return this.rows.has(key)
  }

  hasDelivery(eventId: string) {
    return this.deliveries.has(eventId)
  }

  earliestKey(): string | undefined {
    return this.rows.keys().next().value
  }

  beginRefresh() {
    this.liveDuringRefresh.clear()
  }

  refresh(events: SessionEvent[]) {
    let changed = false
    const changedKeys: string[] = []
    for (const event of events) {
      const key = recordKey(event)
      if (!this.rows.has(key) || this.deliveries.has(event.eventId) || this.liveDuringRefresh.has(key)) continue
      this.deliveries.set(event.eventId, 'page')
      this.rows.set(key, event)
      changed = true
      changedKeys.push(key)
    }
    return { events: changed ? [...this.rows.values()] : undefined, changedKeys }
  }

  reconnect() {
    this.pending.clear()
    this.liveDuringRefresh.clear()
    this.sourced = liveCorrelations()
    this.unattributed = liveCorrelations()
    this.previews = []
  }

  preview(event: SessionEvent) {
    this.previews = [...this.previews.slice(-49), event]
    if (correlationKey(event)) this.pendingPreviews.set(event, {})
    return this.previews
  }

  historyChanged(event?: SessionEvent) {
    const correlation = event && correlationKey(event)
    for (const preview of this.previews) {
      const pending = this.pendingPreviews.get(preview)
      if (!pending) continue
      if (!event) {
        pending.announced = true
      } else if (isUserEvent(event) && !eventSource(event) && !eventSource(preview)) {
        this.targets.set(preview, JSON.stringify([event.eventId, correlationKey(preview)]))
        this.pendingPreviews.delete(preview)
      } else if (correlation && correlationKey(preview) === correlation) {
        this.targets.set(preview, recordKey(event))
        this.pendingPreviews.delete(preview)
      }
    }
    return [...this.previews]
  }

  hasPendingPreviewMatch() {
    return this.previews.some(preview => {
      const pending = this.pendingPreviews.get(preview)
      return pending?.announced && pending.candidate
    })
  }

  chunk(event: SessionEvent) {
    const key = correlationKey(event)
    if (!key) return
    const scope = eventSource(event) ? this.sourced : this.unattributed
    const call = scope.calls.get(key)
    if (call) this.targets.set(event, call)
    else {
      const chunks = scope.chunks.get(key) ?? []
      chunks.push(event)
      scope.chunks.set(key, chunks)
    }
  }

  receive(event: SessionEvent) {
    const delivery = this.deliveries.get(event.eventId)
    if (delivery === 'live') return
    this.deliveries.set(event.eventId, 'live')
    const key = recordKey(event)
    if (isUserEvent(event) && !eventSource(event)) {
      for (const [correlation, chunks] of this.unattributed.chunks) {
        const target = JSON.stringify([event.eventId, correlation])
        for (const chunk of chunks) this.targets.set(chunk, target)
      }
      this.unattributed = liveCorrelations()
    }
    const correlation = correlationKey(event)
    if (correlation) {
      const scope = eventSource(event) ? this.sourced : this.unattributed
      for (const chunk of scope.chunks.get(correlation) ?? []) this.targets.set(chunk, key)
      scope.chunks.delete(correlation)
      if (event.type === 'agent.tool_call') scope.calls.set(correlation, key)
      if (event.type === 'agent.tool_result') scope.calls.delete(correlation)
    }
    if (delivery === 'page') return [...this.rows.values()]
    if (!this.rows.has(key)) {
      this.pending.set(key, event)
      return
    }
    this.liveDuringRefresh.add(key)
    this.rows.set(key, event)
    return [...this.rows.values()]
  }

  page(events: SessionEvent[], prepend = false) {
    const rows = prepend ? new Map<string, SessionEvent>() : this.rows
    for (const event of events) {
      const key = recordKey(event)
      if (this.rows.has(key) && (prepend || this.deliveries.has(event.eventId))) continue
      const selected = this.pending.get(key) ?? event
      if (!prepend && this.previews.length) {
        const correlation = correlationKey(selected)
        for (const preview of this.previews) {
          const pending = this.pendingPreviews.get(preview)
          if (pending && correlation && correlationKey(preview) === correlation) pending.candidate = key
        }
      }
      if (!this.deliveries.has(selected.eventId)) this.deliveries.set(selected.eventId, 'page')
      rows.set(key, selected)
      this.pending.delete(key)
    }
    if (!prepend) {
      for (const preview of this.previews) {
        const pending = this.pendingPreviews.get(preview)
        if (!pending?.announced || !pending.candidate) continue
        this.targets.set(preview, pending.candidate)
        this.pendingPreviews.delete(preview)
      }
    }
    if (prepend) this.rows = new Map([...rows, ...this.rows])
    return [...this.rows.values()]
  }
}

export function eventSource(event: Pick<SessionEvent, '_meta'>) {
  const { codex, claude } = event._meta ?? {}
  if (codex?.sourceThreadId) return ['codex', codex.sourceThreadId]
  if (claude?.agentId || claude?.parentToolUseId) return ['claude', claude.agentId, claude.parentToolUseId]
}

function observationKey(event: SessionEvent) {
  return [event.sessionRef.namespace, event.sessionRef.name, event.agent?.runtimeName, event.agent?.sessionId, eventSource(event)]
}

export function correlationKey(event: SessionEvent) {
  const kind = event.type.startsWith('agent.tool_') ? 'tool' : event.type.replace(/_chunk$/, '')
  const id = kind === 'tool' ? text(event.payload.toolCallId)
    : kind === 'agent.message' || kind === 'agent.thinking' ? text(event.payload.messageId) : ''
  return id ? JSON.stringify([...observationKey(event), kind, id]) : undefined
}

function rowCorrelations() {
  return { groups: new Map<string, SessionEvent[]>(), calls: new Map<string, SessionEvent[]>() }
}

export function groupConversation(events: SessionEvent[], targets?: WeakMap<SessionEvent, string>) {
  const rows: SessionEvent[][] = []
  const sourced = rowCorrelations()
  let unattributed = rowCorrelations()
  const records = new Map<string, SessionEvent[]>()
  for (const event of events) {
    const target = targets?.get(event)
    const linked = target && records.get(target)
    if (linked) {
      linked.push(event)
      continue
    }
    const source = eventSource(event)
    if (isUserEvent(event) && !source) unattributed = rowCorrelations()
    const { groups, calls } = source ? sourced : unattributed
    const key = target ?? correlationKey(event)
    const callKey = key && event.itemId && JSON.stringify([key, event.itemId])
    const result = event.type === 'agent.tool_result'
    let group = key ? groups.get(key) : undefined
    if (result && callKey) group = calls.get(callKey) ?? group
    if (!group || (!event.type.endsWith('_chunk') && group.some(item => item.type === event.type))) {
      group = []
      rows.push(group)
    }
    group.push(event)
    if (key && isPersistentEvent(event)) records.set(recordKey(event), group)
    if (key) {
      if (event.type === 'agent.message' || event.type === 'agent.thinking') groups.delete(key)
      else groups.set(key, group)
    }
    if (callKey && event.type === 'agent.tool_call') calls.set(callKey, group)
  }
  return { rows, sourced: sourced.groups, unattributed: unattributed.groups }
}

export function conversationRows(events: SessionEvent[], targets?: WeakMap<SessionEvent, string>) {
  return groupConversation(events, targets).rows
}

type Frame = { kind: 'connected'; state: string } | { kind: 'event'; event: SessionEvent } | { kind: 'heartbeat' }
export type PreviewItem = {
  id: string; at: string; type: string; itemId?: string; messageId?: string; toolCallId?: string
  sessionRef: SessionRef; agent?: AgentOrigin
  _meta?: SessionEvent['_meta']; text?: string; truncated?: boolean; replayed?: boolean
}
type PreviewFrame = { kind: 'connected' | 'heartbeat' } | { kind: 'history_changed'; event?: PreviewItem } | { kind: 'preview'; event: PreviewItem }
type HistoryOrder = 'asc' | 'desc'
type HistoryPage = { events: SessionEvent[]; next?: string; resumeAfter?: string }

export class SessionIdentityError extends Error {}

type Evidence = 'yes' | 'no' | 'unknown'
type ControlReceipt = { evidence: { sent: Evidence; accepted: Evidence } } & (
  { promptId: string; submission?: string } | { result?: string } | { interaction: string }
)

export class SessionControlError extends Error {
  constructor(message: string, readonly receipt?: ControlReceipt) {
    super(message)
    this.name = 'SessionControlError'
  }
}

function matchesSession(binding: Binding, sessionRef?: SessionRef) {
  return sessionRef?.namespace === binding.namespace && sessionRef?.name === binding.name
}

export async function checkSessionRead(response: Response, message: string) {
  if (response.ok) return
  const body = response.status === 503 ? await response.json().catch(() => null) : null
  if ([403, 404, 409].includes(response.status) || body?.error?.retryable === false) {
    throw new SessionIdentityError(message)
  }
  throw new Error(message)
}

function historyQuery(order: HistoryOrder, cursor?: string) {
  const query = new URLSearchParams({ order })
  if (cursor) query.set('cursor', cursor)
  return query
}

const rawJSON = (JSON as typeof JSON & { rawJSON?: (source: string) => object }).rawJSON

function readFrame(data: string): Frame {
  const frame = JSON.parse(data) as Frame
  if (frame.kind === 'event' && frame.event.native) {
    frame.event.native.raw = JSON.parse(data, (_key, value: unknown, context?: { source?: string }) =>
      typeof value === 'number' && !Number.isSafeInteger(value) && context?.source
        ? rawJSON?.(context.source) ?? context.source : value,
    ).event.native.raw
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
  const matches = (event: SessionEvent) => matchesSession(binding, event.sessionRef)
  async function request(suffix: string, command?: Record<string, unknown>) {
    const response = await fetch(path + suffix, {
      method: command ? 'POST' : 'GET', signal, credentials: 'omit', mode: 'same-origin', redirect: 'error',
      ...(command && { headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(command) }),
    })
    if (!response.ok) {
      const error = await response.json().catch(() => ({}))
      const message = error.error?.message || `Session 请求失败（HTTP ${response.status}）`
      if (command) throw new SessionControlError(message, error.receipt)
      if ([403, 404, 409].includes(response.status)) throw new SessionIdentityError(message)
      throw new Error(message)
    }
    return response
  }
  async function control(command: Record<string, unknown>) {
    const response = await request('', { ...command, target: sessionTarget(binding) })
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
    prompt: (value: string, promptId: string) => control({ action: 'prompt', text: value, promptId }),
    cancel: () => control({ action: 'cancel' }),
    answer: (interaction: string, answer: unknown) => control({ action: 'answer', interaction, answer }),
    close: () => controller.abort(),
  }
}

export function readOnlySession(binding: Binding, live: boolean, onEvent: (event: SessionEvent) => void,
  onEnd: (reason: string) => void, onHistoryChanged: (event?: SessionEvent) => void) {
  const path = '/apis/core/v1/session-bindings/' + encodeURIComponent(binding.id)
  const controller = new AbortController()
  const { signal } = controller
  function project(item: PreviewItem): SessionEvent {
    if (!matchesSession(binding, item.sessionRef)) throw new SessionIdentityError('观测事件不属于当前 Session')
    return {
      eventId: item.id, time: item.at, type: item.type, itemId: item.itemId, _meta: item._meta,
      sessionRef: item.sessionRef, agent: item.agent,
      payload: item.type === 'session.state_update' ? { state: item.text }
        : item.type === 'agent.tool_call' ? { toolCallId: item.toolCallId, toolName: item.text }
        : { messageId: item.messageId, toolCallId: item.toolCallId,
          content: item.text ? [{ type: 'text', text: item.text + (item.truncated ? '\n\n（预览已截断）' : '') }] : [] },
    }
  }
  async function request(view: 'history' | 'live', history?: URLSearchParams) {
    const query = sessionTargetQuery(binding)
    query.set('view', 'workspace')
    history?.forEach((value, key) => query.set(key, value))
    const response = await fetch(`${path}/${view}?${query}`, { signal, credentials: 'omit', mode: 'same-origin', redirect: 'error' })
    await checkSessionRead(response, '无法确认此绑定的 Session 历史。')
    return response
  }
  async function observe(frames: AsyncGenerator<PreviewFrame>) {
    let reason = '实时观测已断开'
    try {
      for await (const frame of frames) {
        if (signal.aborted) return
        if (frame.kind === 'preview') onEvent(project(frame.event))
        if (frame.kind === 'history_changed') onHistoryChanged(frame.event && project(frame.event))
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
