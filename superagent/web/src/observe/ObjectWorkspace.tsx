import PaneResizer from './PaneResizer'
import { useLayoutEffect, useRef, type ReactNode } from 'react'
import { ArrowLeft } from 'lucide-react'
import { Button } from '../components/ui/button'
import { StatusToken, TypeLabel } from './WorkItemPresentation'
import { formatTime, type WorkbenchRow, type WorkItemKind } from '../workbench'
import CopyLink from './CopyLink'
import { contextHref, currentPath } from './ObjectContext'
import ExecutionProfileFields from './ExecutionProfileFields'
import StructuredContent, { type StructuredBody } from './StructuredContent'
import { boardReturnHref, consoleRoute, perspectiveFromPath, viewHref } from './observer'

type Props = {
  view: WorkItemKind
  query: URLSearchParams
  children: (id: string, propertiesOnly: boolean) => ReactNode
}

const names = { issue: 'Issue', ticket: 'Ticket' }

function BoardLink() {
  const href = boardReturnHref()
  return <a className="object-back" href={href} aria-label="返回看板" onClick={event => {
    if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey || history.state?.observerPrevious !== href) return
    // Editing filters after Back can replace the previous entry while the detail keeps its original href.
    const { navigation } = window as Window & {
      navigation?: { currentEntry: NavigationHistoryEntry | null; entries(): NavigationHistoryEntry[] }
    }
    if (!navigation?.currentEntry) return
    const previous = navigation.entries()[navigation.currentEntry.index - 1]
    if (previous?.url !== event.currentTarget.href) return
    event.preventDefault()
    history.back()
  }}><ArrowLeft size={15}/>看板</a>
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
  // Keep the focused board link mounted while the record loads or retries.
  const overview = <section className={record && 'panel object-overview'} aria-label={record && '基础信息'}>
    <div className={record && 'source-line'}>
      {!propertiesOnly && <BoardLink/>}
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
  const id = query.get('id')!
  const propertiesOnly = query.get('panel') === 'properties'
  const details = useRef<HTMLElement>(null)
  const previous = useRef(id)
  useLayoutEffect(() => {
    if (id !== previous.current || history.state?.observerPrevious === boardReturnHref()) {
      details.current?.focus({ preventScroll: true })
    }
    previous.current = id
  }, [id, propertiesOnly])

  if (propertiesOnly) {
    const target = consoleRoute(query.get('returnTo'))
    const detailHref = target && perspectiveFromPath(target.pathname) === view
      && target.searchParams.get('id') === id && target.searchParams.get('panel') !== 'properties'
      ? target.pathname + target.search
      : viewHref(view, id, { issueId: scope, filter: query.get('filter') || '' })
    return <section className="object-subpage" aria-label={name + ' 属性与观测'}>
      <a className="properties-back" href={detailHref}><ArrowLeft size={16}/>返回 {name} 详情</a>
      {children(id, true)}
    </section>
  }
  return <section key={id} ref={details} tabIndex={-1} className="object-workspace detail-column" aria-label={name + ' 详情'}>
    {children(id, false)}
  </section>
}
