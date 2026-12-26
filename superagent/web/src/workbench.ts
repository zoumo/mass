import type { TraceAssociation } from './observe/TraceLinks'
import { markdownPreview } from './observe/markdownPreview'

export type RoutingRelation = {
 id: string
 issueId: string
 action: string
 reason?: string
 status?: string
 returned?: boolean
 decisionId?: string
 messageId?: string
 createdAt?: string
}

export type BindingConfiguration = {
  runtimeRef: string
  config: { model?: string; effort?: string }
  configRevision: number
  configChange?: { status: 'outcome_unknown'; field: 'model' | 'effort'; value: string }
}

export type WorkbenchRow = {
 traceAssociations?: TraceAssociation[]
 id?: string; key?: string; title?: string; text?: string; actor?: string; source?: string
 issueId?: string; messageId?: string; threadId?: string; createdAt?: string; receivedAt?: string
 status?: string; kind?: string; at?: string; updatedAt?: string; summary?: import('./observe/StructuredContent').StructuredBody
 acceptance?: string
 currentSessionBindingId?: string; sessionBindingId?: string
 reason?: string; decisionId?: string; action?: string
 statusContent?: import('./observe/StructuredContent').StructuredBody
 ticketSession?: { sessionBindingId: string; state: string; observedAt?: string; observationGap?: string }
 startup?: { status: string }
 targets?: { issueId: string; messageIds: string[]; create?: { title: string } }[]
 messageIds?: string[]
 relations?: RoutingRelation[]
 routing?: RoutingStatus
 [key: string]: unknown
}
export type Page<T = WorkbenchRow> = { items: T[]; nextCursor?: string }

export type WorkItemKind = 'issue' | 'ticket'

export type WorkItemParent = {
  kind: 'issue'
  id: string
  title?: string
}

/**
 * The display boundary shared by the Issue-first views.
 * API records remain open-ended in WorkbenchRow, while views consume this
 * stable projection for identity, hierarchy, status and recency.
 */
export type WorkItem = {
  kind: WorkItemKind
  id: string
  title: string
  status: string
  parent?: WorkItemParent
  createdAt?: string
  updatedAt?: string
  recentActivityAt?: string
  recentActivitySummary?: string
  sessionBindingId?: string
}

export function workItemFromRow(row: WorkbenchRow, kind: WorkItemKind): WorkItem | undefined {
  if (typeof row.id !== 'string' || !row.id) return undefined
  const parent = kind === 'ticket' && typeof row.issueId === 'string' && row.issueId
    ? { kind: 'issue' as const, id: row.issueId, title: typeof row.issueTitle === 'string' ? row.issueTitle : undefined }
    : undefined
  const createdAt = typeof row.createdAt === 'string' ? row.createdAt : undefined
  const updatedAt = typeof row.updatedAt === 'string' ? row.updatedAt : undefined
  const recentActivityAt = updatedAt || (typeof row.lastMessageAt === 'string' ? row.lastMessageAt : createdAt)
  return {
    kind,
    id: row.id,
    title: typeof row.title === 'string' && row.title ? row.title : row.id,
    status: typeof row.status === 'string' && row.status ? row.status : 'unknown',
    parent,
    createdAt,
    updatedAt,
    recentActivityAt,
    recentActivitySummary: typeof row.recentActivitySummary === 'string'
      ? row.recentActivitySummary
      : typeof row.summary === 'string' ? row.summary : undefined,
    sessionBindingId: typeof row.currentSessionBindingId === 'string'
      ? row.currentSessionBindingId
      : typeof row.sessionBindingId === 'string' ? row.sessionBindingId : undefined,
  }
}

export type StatusTone = 'neutral' | 'active' | 'success' | 'warning' | 'danger' | 'muted'
export type StatusTokenDefinition = { label: string; tone: StatusTone }

const statusTokenDefinitions: Record<string, StatusTokenDefinition> = {
  active: { label: '进行中', tone: 'active' },
  running: { label: '运行中', tone: 'active' },
  connecting: { label: '正在连接', tone: 'active' },
  connected: { label: '已连接', tone: 'active' },
  busy: { label: '忙碌', tone: 'active' },
  completed: { label: '已完成', tone: 'success' },
  accepted: { label: '已接收', tone: 'success' },
  sent: { label: '已送达', tone: 'success' },
  delivered: { label: '已投递', tone: 'success' },
  observed: { label: '已观测', tone: 'success' },
  ready: { label: '已就绪', tone: 'success' },
  blocked: { label: '受阻', tone: 'danger' },
  failed: { label: '失败', tone: 'danger' },
  admission_failed: { label: '接收失败', tone: 'danger' },
  permanent_failure: { label: '永久失败', tone: 'danger' },
  canceled: { label: '已取消', tone: 'muted' },
  stopped: { label: '已停止', tone: 'muted' },
  disconnected: { label: '已断开', tone: 'muted' },
  stale: { label: '已过期', tone: 'muted' },
  ignored: { label: '已忽略', tone: 'muted' },
  pending: { label: '待处理', tone: 'warning' },
  unassigned: { label: '待派发', tone: 'warning' },
  waiting: { label: '等待接收', tone: 'warning' },
  requested: { label: '已请求', tone: 'warning' },
  reconciling: { label: '核对中', tone: 'warning' },
  sending: { label: '发送中', tone: 'warning' },
  preparing: { label: '准备中', tone: 'warning' },
  unknown: { label: '未知', tone: 'neutral' },
}

export function statusToken(state?: string): StatusTokenDefinition & { key: string } {
  const key = state && state.trim() ? state.trim() : 'unknown'
  const known = statusTokenDefinitions[key]
  return known ? { key, ...known } : { key, label: stateLabel(key), tone: 'neutral' }
}

export const workItemKindLabel = (kind: WorkItemKind) => kind === 'issue' ? 'Issue' : 'Ticket'

const dateTime = new Intl.DateTimeFormat('zh-CN', {
 month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit', hourCycle: 'h23',
})
export function formatTime(at?: string) {
 const time = Date.parse(at || '')
 return Number.isFinite(time) ? dateTime.format(time) : '未记录时间'
}

const statusLabels: Record<string, string> = {
 unconfirmed: '执行未确认', active: '进行中', completed: '已完成', blocked: '受阻', canceled: '已取消', reopened: '已重开',
 ready: '已就绪', pending: '待处理', sent: '已送达', failed: '失败', unknown: '未知',
 accepted: '已接收', ignored: '已忽略', routed: '已路由', received: '已收到', returned: '已退回',
 route: '路由', ignore: '忽略', route_request: '路由请求', routed_message: 'Issue 消息', progress: '进展',
 dispatching: '投递中', delivered: '已投递', blocked_unknown: '原生执行结果未确认',
 transport_unknown: '传输结果未确认', superseded: '已替代', reconciling: '核对中', sending: '发送中',
 not_started: '未启动', connecting: '正在连接', connected: '已连接', disconnected: '已断开', stale: '已过期',
 unavailable: '不可用', waiting: '等待接收', buffer_full: '缓冲区已满', admission_failed: '接收失败',
 scheduled: '已安排', dormant: '已休眠', unassigned: '待派发', revoked: '已撤销', open: '待执行',
 running: '运行中', busy: '忙碌', idle: '空闲', stopped: '已停止', preparing: '准备中',
 noActiveWork: '无活跃任务', requested: '已请求', observed: '已观测',
 router: 'Router Session', issue: 'Issue Session', ticket: 'Ticket Session',
 send: '发送', query: '查询', started: '已开始', task: '已登记渠道任务', skipped: '已跳过',
 ambiguous: '结果不明', permanent_failure: '永久失败',
}
export function stateLabel(state?: string) {
 if (!state) return '未知'
 return Object.hasOwn(statusLabels, state) ? statusLabels[state]! : state
}

export type RoutingStatus = { state: string; origin?: 'core' | 'router'; requestStatus?: string; ignoreReason?: string }

export function routingResultLabel(routing?: RoutingStatus | null) {
 switch (routing?.state) {
  case 'pending': return '待决策'
  case 'routed': return routing.origin === 'core' ? 'Core 直投' : '已分发'
  case 'ignored': return '已忽略'
  default: return '状态未记录'
 }
}

export function routeRequestDeliveryLabel(status: string) {
 return status === 'pending' ? '路由请求待投递' : '路由请求 · ' + eventStatusLabel(status)
}

export function eventStatusLabel(state?: string) {
 switch (state) {
  case 'pending': return '已登记事件'
  case 'sent': return 'Session 已受理'
  case 'superseded': return '已被替代'
  default: return stateLabel(state)
 }
}

export function messageTitle(row: WorkbenchRow) {
 const firstLine = markdownPreview(messageBody(row).trim(), true)
 if (!firstLine) return '无正文消息'
 const subject = firstLine.split(/[。！？]|[.!?](?=\s|$)/, 1)[0]?.trim() || firstLine
 const characters = Array.from(subject)
 return characters.length > 88 ? characters.slice(0, 87).join('').trimEnd() + '…' : subject
}

export function messageText(row: WorkbenchRow) {
 if (!Array.isArray(row.content)) return row.text || ''
 const blocks = row.content as { type: string; text?: string }[]
 return blocks.filter(block => block.type === 'text').map(block => block.text || '').join('\n')
}

export function messageBody(row: WorkbenchRow) {
 const text = messageText(row)
 if (!Array.isArray(row.content)) return text
 if (text.trim()) return text
 const blocks = row.content as { type: string }[]
 const types = [...new Set(blocks.map(block => block.type))]
 return types.length ? '[' + types.join(',') + ']' : ''
}

export function sourceLabel(source?: string) {
 if (source === 'dws') return 'DWS'
 if (source === 'core:scheduled-task') return 'Core 定时任务'
 return source || '未记录来源'
}
