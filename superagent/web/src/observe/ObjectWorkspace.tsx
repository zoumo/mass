import PaneResizer from './PaneResizer'
import { useLayoutEffect, useRef, type ReactNode } from 'react'
import { ArrowLeft, ChevronRight } from 'lucide-react'
import { Button } from '../components/ui/button'
import { StatusToken, TypeLabel } from './WorkItemPresentation'
import { formatTime, type WorkbenchRow, type WorkItemKind } from '../workbench'
import CopyLink from './CopyLink'
import { contextHref, currentPath } from './ObjectContext'
import ExecutionProfileFields from './ExecutionProfileFields'
import StructuredContent, { type StructuredBody } from './StructuredContent'
import { consoleRoute, usePages, viewHref } from './observer'

type ObjectRow = { id: string; title: string; status: string; createdAt: string; updatedAt?: string }
type Props = {
  view: WorkItemKind
  query: URLSearchParams
  children: (id: string, propertiesOnly: boolean) => ReactNode
}

const names = { issue: 'Issue', ticket: 'Ticket' }

function ObjectListLink({ view, scope = '' }: { view: WorkItemKind; scope?: string }) {
  const href = viewHref(view, '', { issueId: scope })
  return <a className="object-back" href={href} aria-label={'返回 ' + names[view] + ' 列表'} onClick={event => {
    if (history.state?.observerPrevious === href && !event.metaKey && !event.ctrlKey && !event.shiftKey && !event.altKey) {
      event.preventDefault()
      history.back()
    }
  }}><ArrowLeft size={15}/>列表</a>
}

function visibleContent(body?: StructuredBody) {
  if (!body) return
  if (body.type === 'markdown') return body.data.text.trim() ? body : undefined
  return body.data.prompt.trim() || body.data.options.length ? body : undefined
}

export function ObjectDetail({ view, id, record, workspace = record?.workspace, scope = '', filter = '',
  propertiesOnly, notice, progress, sidebar, children }: {
  view: WorkItemKind; id: string; record?: WorkbenchRow; workspace?: unknown; scope?: string; filter?: string
  propertiesOnly: boolean; notice: ReactNode; sidebar: ReactNode; children: ReactNode
  progress?: { action: string; createdAt: string }
}) {
  const filters = { issueId: scope, filter }
  const project = typeof workspace === 'string' && workspace.trim()
  const updated = record?.updatedAt || record?.createdAt
  const activityTime = updated && formatTime(updated)
  const progressTime = progress?.createdAt && formatTime(progress.createdAt)
  const summary = view === 'issue' && visibleContent(record?.summary)
  const status = visibleContent(record?.statusContent)
  const shortcut = view === 'issue' ? '会话与子任务' : '会话与资源'
  // Keep the focused list link mounted while the record loads or retries.
  const overview = <section className={record && 'panel object-overview'} aria-label={record && '基础信息'}>
    <div className={record && 'source-line'}>
      {!propertiesOnly && <ObjectListLink view={view} scope={scope}/>}
      {record && <>
        <div className="object-identity">
          <TypeLabel kind={view}/><code>{id}</code><StatusToken compact status={record.status}/>
        </div>
        {!propertiesOnly && <a className="mobile-properties-link" href={viewHref(view, id, {
          ...filters, panel: 'properties', returnTo: currentPath(),
        })}>{shortcut}</a>}
        <CopyLink href={viewHref(view, id, filters)}/>
      </>}
    </div>
    {record && <h2>{record.title || id}</h2>}
    {record && (project || updated) && <dl className="object-fields">
      {project && <><dt>项目</dt><dd>{project}</dd></>}
      {updated && <><dt>最近活动</dt><dd><time dateTime={updated} title={updated}>{activityTime}</time></dd></>}
    </dl>}
    {view === 'ticket' && record?.executionProfile && <section aria-label="执行配置">
      <dl className="object-fields"><ExecutionProfileFields profile={record.executionProfile}/></dl>
    </section>}
    {record && !propertiesOnly && (summary || status || progress) && <div className="object-summary">
      {summary && <section aria-label="当前摘要"><StructuredContent content={summary}/></section>}
      {status && <section aria-label="状态说明">
        {view === 'issue' && <h3>状态说明</h3>}
        <StructuredContent content={status}/>
      </section>}
      {progress && <div className="ticket-latest">
        <span>最近进展</span><strong>{progress.action}</strong>
        {progressTime && progressTime !== activityTime && <time dateTime={progress.createdAt} title={progress.createdAt}>{progressTime}</time>}
      </div>}
    </div>}
  </section>
  if (propertiesOnly) return <>{notice}{record && overview}{sidebar}</>
  return <article aria-label={record && '当前 ' + names[view]} className={record && view + '-detail'}>
    <div className={record && 'detail-main'}>
      {record && notice}
      {overview}
      {!record && notice}
      {children}
    </div>
    {record && <PaneResizer pane="object-sidebar" label={'调整 ' + names[view] + ' 侧栏宽度'} side="right" min={220} initial={280} max={420}/>}
    {sidebar}
  </article>
}

export function SessionAction({ bindingId, issueId, ticketId = '' }: {
  bindingId?: string; issueId: string; ticketId?: string
}) {
  return <div className="panel session-action">
    {bindingId
      ? <Button asChild size="lg" className="w-full"><a href={contextHref('sessions', bindingId, { issueId, ticketId, group: 'issue' }, currentPath())}>打开 Session</a></Button>
      : <Button size="lg" disabled title="暂无绑定的 Session">打开 Session</Button>}
  </div>
}

export default function ObjectWorkspace({ view, query, children }: Props) {
  const name = names[view]
  const scope = view === 'ticket' ? query.get('issueId') || '' : ''
  const params = new URLSearchParams({ order: 'newest', limit: '50', preview: 'true' })
  if (scope) params.set('issueId', scope)
  const path = view + 's?' + params
  const id = query.get('id') || ''
  const propertiesOnly = query.get('panel') === 'properties'
  const list = usePages<ObjectRow>(id ? '' : path)
  const scroll = useRef<HTMLDivElement>(null)
  const details = useRef<HTMLElement>(null)
  const previous = useRef(id)
  const listReady = !!list.data
  useLayoutEffect(() => {
    if (id) {
      if (id !== previous.current) details.current?.focus({ preventScroll: true })
      previous.current = id
    } else if (listReady && scroll.current) {
      scroll.current.scrollTop = history.state?.observerScroll?.[path] || 0
      const row = Array.from(scroll.current.querySelectorAll<HTMLAnchorElement>('.message-row'))
        .find(link => new URL(link.href).searchParams.get('id') === previous.current)
      row?.focus({ preventScroll: true })
      previous.current = ''
    }
  }, [id, propertiesOnly, listReady, path])

  if (id && propertiesOnly) {
    const target = consoleRoute(query.get('returnTo'))
    const detailHref = target?.pathname === viewHref(view)
      && target.searchParams.get('id') === id && target.searchParams.get('panel') !== 'properties'
      ? target.pathname + target.search
      : viewHref(view, id, { issueId: scope, filter: query.get('filter') || '' })
    return <section className="object-subpage" aria-label={name + ' 属性与观测'}>
      <a className="properties-back" href={detailHref}><ArrowLeft size={16}/>返回 {name} 详情</a>
      {children(id, true)}
    </section>
  }
  if (id) return <section key={id} ref={details} tabIndex={-1} className="object-workspace detail-column" aria-label={name + ' 详情'}>
    {children(id, false)}
  </section>

  function rememberPosition() {
    const node = scroll.current
    if (!node?.clientHeight) return
    const observerScroll = { ...history.state?.observerScroll, [path]: node.scrollTop }
    history.replaceState({ ...history.state, observerScroll }, '')
  }

  return <aside className="object-workspace panel object-list" aria-label={'最近的 ' + name}>
    <header className="panel-heading"><h2>最近的 {name}</h2>{scope && <a href={viewHref(view)}>清除 Issue 筛选</a>}</header>
    {list.error && <p className="read-error" role="alert">{list.error}{list.data && ' · 快照已过时'}</p>}
    {/* A row can open before the browser dispatches its final scroll event. */}
    <div className="object-scroll" ref={scroll} onScroll={rememberPosition} onClick={rememberPosition}>
      {list.data?.map(row => <a key={row.id} className="message-row" href={viewHref(view, row.id, { issueId: scope })}>
        <StatusToken compact status={row.status}/>
        <strong className="row-title">{row.title || row.id}</strong>
        <time>{formatTime(row.updatedAt || row.createdAt)}</time>
        <ChevronRight size={14}/>
      </a>)}
      {list.next && <Button className="load-more" variant="ghost" onClick={list.more} disabled={list.loading}>加载更多</Button>}
      {!list.data && !list.error && <p className="empty" role="status">正在读取…</p>}
      {list.data?.length === 0 && <p className="empty">暂无 {name} 记录</p>}
    </div>
  </aside>
}
