import WorkbenchLink from '../WorkbenchLink'
import { PageSize } from '../Pagination'
import { useEffect, useRef, type ReactNode } from 'react'
import { X } from 'lucide-react'
import { Button } from '../../components/ui/button'
import { StatusToken } from '../WorkItemPresentation'
import { stateLabel, eventStatusLabel } from '../../workbench'
import { eventAction } from '../EventFacts'
import ListSearch, { ListSearchEmpty } from '../ListSearch'
import { observerHome, navigate, observerView, usePages, useRecord, useRefresh, viewHref } from '../observer'
import RecordDetail from './RecordDetail'
import { markdownPreview } from '../markdownPreview'
import { TraceLinks } from '../TraceLinks'
import {
  identity,
  kinds,
  replyLabel,
  viewLabel,
  type DiagnosticRow,
  type Kind,
  type Filter,
  type OpenCollection,
} from './records'
import './diagnostics.css'

type Counts = Record<string, number>
type Health = {
  ingress: string
  router: string
  issueStates: Counts
  ticketStates: Counts
  eventStates: Counts
  outboxStates: Counts
  scheduledTaskStates: Counts | null
  unknownStops: number
}
const statusCounts = (counts: Counts | null, labels: Record<string, string> = {}) =>
  Object.entries(counts || {})
    .map(([k, v]) => v + ' ' + (labels[k] || stateLabel(k)))
    .join(' · ') || '无'
const workViews = { messages: 'message', tickets: 'ticket', issues: 'issue' } as const
function href(view: Kind, filterId = '', scope: Filter = 'issueId', id = '') {
  const q = new URLSearchParams({ view })
  if (id) q.set('id', id)
  if (filterId) q.set(scope, filterId)
  if (view in workViews) q.set('mode', 'records')
  return observerHome + '?' + q
}
function nameOf(kind: Kind, row: DiagnosticRow) {
  if (kind === 'messages') return markdownPreview(row.text) || identity(row)
  if (kind === 'internal-events' && row.kind) return eventAction(row.kind, row.sender?.kind)
  if (kind === 'outbox') return markdownPreview(row.preview) || identity(row)
  return (
    row.canonicalUrl ||
    row.title ||
    (row.role || row.action || row.kind ? stateLabel(row.role || row.action || row.kind) : identity(row))
  )
}
type Column = [string, (row: DiagnosticRow) => ReactNode]
const internalEventTrace: Column = ['Trace ID', row => <TraceLinks associations={row.traceAssociations} at={row.createdAt} label={false}/>]
function columns(kind: Kind): Column[] {
  switch (kind) {
    case 'messages':
      return [['来源', (r) => r.source]]
    case 'issues':
    case 'tickets':
      return [['业务状态', (r) => <StatusToken compact status={r.status}/>]]
    case 'outbox':
      return [['回复来源', r => r.authorKind === 'router' ? 'Router' : 'Issue · ' + r.authorId], ['发送状态', (r) => replyLabel(r.status)]]
    case 'session-bindings':
      return [
        ['状态', (r) => stateLabel(r.state)],
        ['启动输入', (r) => r.startup && eventStatusLabel(r.startup.status)],
        ['原因', (r) => r.lastError],
        ['所属记录', (r) => r.ownerId],
      ]
    case 'internal-events':
      return [['Session 投递', (r) => eventStatusLabel(r.status)], internalEventTrace]
    default:
      return []
  }
}
type Component = { status: string }
type StackStatus = { status: string; core: Health; massd: Component; triggers: { github: Component; dws: Component } }

function Overview({ stack }: { stack: StackStatus }) {
  const health = stack.core
  return (
    <section className="diag-health" aria-label="运行概况">
      <dl>
        <dt>整体状态</dt>
        <dd>{stateLabel(stack.status)}</dd>
        <dt>接收状态</dt>
        <dd>{health.ingress === 'ready' ? '核心服务已就绪' : stateLabel(health.ingress)}</dd>
        <dt>路由器准备状态</dt>
        <dd>{stateLabel(health.router)}</dd>
      </dl>
      <dl>
        <dt>Issue</dt>
        <dd>{statusCounts(health.issueStates)}</dd>
        <dt>Ticket</dt>
        <dd>{statusCounts(health.ticketStates)}</dd>
      </dl>
      <dl>
        <dt>待处理输入</dt>
        <dd>{(health.eventStates?.pending || 0) + (health.eventStates?.dispatching || 0)}</dd>
        <dt>Session 已受理</dt>
        <dd>{health.eventStates?.sent || 0}</dd>
        <dt>回执</dt>
        <dd>{statusCounts(health.outboxStates)}</dd>
      </dl>
      <dl>
        <dt>massd</dt>
        <dd>{stateLabel(stack.massd.status)}</dd>
        <dt>GitHub Trigger</dt>
        <dd>{stateLabel(stack.triggers.github.status)}</dd>
        <dt>DWS Trigger</dt>
        <dd>{stateLabel(stack.triggers.dws.status)}</dd>
        <dt>定时任务</dt>
        <dd>{statusCounts(health.scheduledTaskStates, { active: '生效中', paused: '已暂停' })}</dd>
        <dt>原生停止未知</dt>
        <dd>{health.unknownStops}</dd>
      </dl>
    </section>
  )
}
export default function Diagnostics({ query }: { query: URLSearchParams }) {
  const { online } = useRefresh()
  const kind: Kind = kinds.find(k => k === query.get('view')) || 'messages'
  const workView = workViews[kind as keyof typeof workViews]
  const id = query.get('id') || ''
  const scope = (['threadId', 'issueId', 'messageId', 'ticketId'] as const).find((key) => query.has(key))
  const filter = scope ? query.get(scope) || '' : ''
  const params = new URLSearchParams({ limit: '50', preview: 'true' })
  if (scope && filter) params.set(scope, filter)
  if (kind === 'internal-events') params.set('trace', 'true')
  const list = usePages<DiagnosticRow>(kind + '?' + params)
  const recordPath = id && kind + '/' + encodeURIComponent(id)
  const detail = useRecord<DiagnosticRow>(recordPath ? recordPath + '?trace=true' : '')
  const status = useRecord<StackStatus>('status')
  const threadId = kind === 'messages' && scope === 'threadId' ? filter : ''
  const rows = list.data || []
  const cols = columns(kind)
  const open: OpenCollection = (view, filterId, key, selected) => {
    navigate(href(view, filterId, key, selected))
  }
  const dialog = useRef<HTMLDialogElement>(null)
  useEffect(() => {
    if (recordPath && dialog.current) {
      if (!dialog.current.open) dialog.current.showModal()
      dialog.current.scrollTop = 0
      dialog.current.querySelector<HTMLButtonElement>('.diag-dialog-header button')?.focus({ preventScroll: true })
    }
    if (!recordPath && dialog.current?.open) dialog.current.close()
  }, [recordPath])
  function close() {
    const previous = history.state?.observerPrevious
    const fromWorkspace = previous && observerView(new URL(previous, location.origin)) !== 'diagnostics'
    if (previous === href(kind, filter, scope) || fromWorkspace) {
      history.back()
      return
    }
    history.replaceState(history.state, '', href(kind, filter, scope))
    window.dispatchEvent(new PopStateEvent('popstate'))
  }
  return (
    <div className="diagnostic-workspace">
      {status.data && <Overview stack={status.data} />}
      {status.error && (
        <p className="read-error" role="alert">
          {status.error}
        </p>
      )}
      <nav className="diag-collections" aria-label="诊断列表">
        {kinds.map((k) => (
          <Button
            key={k}
            variant={k === kind ? 'secondary' : 'ghost'}
            size="sm"
            onClick={() => open(k)}
            aria-current={k === kind ? 'page' : undefined}
          >
            {viewLabel(k)}
          </Button>
        ))}
      </nav>
      <section className="panel paged-panel diag-table-panel">
        <div className="panel-heading">
          {kind === 'messages' ? (
            <ListSearch key={scope + ':' + filter} page="message" title={viewLabel(kind)} value={threadId}
              commit={value => open(kind, value, 'threadId')}/>
          ) : <h2>{viewLabel(kind)}</h2>}
          <PageSize name={viewLabel(kind)} page={list.pagination}/>
          {filter && !threadId && <button onClick={() => open(kind)}>清除筛选</button>}
        </div>
        {list.error && (
          <p className="read-error" role="alert">
            {list.error}
            {list.data && ' · 快照已过时'}
          </p>
        )}
        <div className="diag-scroll page-body" key={list.path}>
          <table>
            <thead>
              <tr>
                <th>记录</th>
                {cols.map(([name]) => (
                  <th key={name}>{name}</th>
                ))}
                <th>记录时间</th>
              </tr>
            </thead>
            <tbody>
              {rows.map((row) => (
                <tr key={identity(row)}>
                  <td>
                    <button onClick={() => open(kind, filter, scope, identity(row))}>{nameOf(kind, row)}</button>
                  </td>
                  {cols.map(([name, value]) => (
                    <td key={name}>{value(row) ?? '—'}</td>
                  ))}
                  <td>{row.receivedAt || row.createdAt || '—'}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
        {list.data && rows.length === 0 && (threadId
          ? !list.error && !list.loading && !list.next && <ListSearchEmpty>没有匹配的消息</ListSearchEmpty>
          : <p className="empty">暂无{viewLabel(kind)}记录。</p>)}
        <footer>
          {list.data
            ? '显示 ' + rows.length + ' 条' + viewLabel(kind)
            : list.error
              ? '无法读取列表'
              : '正在读取列表…'}
          {list.next && (
            <Button variant="outline" onClick={list.more} disabled={list.loading}>
              加载更多
            </Button>
          )}
        </footer>
      </section>
      <dialog
        ref={dialog}
        className="diag-dialog"
        aria-label={viewLabel(kind) + '详情'}
        onCancel={(e) => {
          e.preventDefault()
          close()
        }}
      >
        <div className="diag-dialog-header">
          <h2>{viewLabel(kind)}详情</h2>
          <button type="button" aria-label="关闭" onClick={close}>
            <X size={20} />
          </button>
        </div>
        {!online && (
          <p className="read-error" role="alert">
            浏览器已离线 · 快照已过时
          </p>
        )}
        {detail.error && (
          <p role="alert">
            {detail.error}
            {detail.data && ' · 快照已过时'}
          </p>
        )}
        {detail.data ? (
          <div className="record-detail" key={kind + '/' + id}>
            {workView && (
              <WorkbenchLink kind={workView} label={`在${viewLabel(kind)}视角打开`} href={viewHref(workView, id, { threadId })}>
                {viewLabel(kind)}
              </WorkbenchLink>
            )}
            <RecordDetail kind={kind} detail={detail.data} navigate={open} />
          </div>
        ) : (
          id && !detail.error && <p>正在读取记录…</p>
        )}
      </dialog>
    </div>
  )
}
