import WorkbenchLink from './WorkbenchLink'
import PaneResizer from './PaneResizer'
import { useEffect, type ReactNode } from 'react'
import { ArrowLeft, History, MessagesSquare } from 'lucide-react'
import { Button } from '../components/ui/button'
import { consoleRoute, navigate, usePages, useRecord, viewHref, type ViewProps } from './observer'
import { Chat } from './session-chat/SessionChat'
import { canOpenChat, type SessionWorkspaceEntry } from './session-chat/protocol'
import { bindingAvatarRef, SessionAvatar, sessionStateLabel, useSessionAvatars } from './SessionAvatar'
import { contextHref } from './ObjectContext'
import { TypeLabel } from './WorkItemPresentation'
import { stateLabel } from '../workbench'
import ListSearch, { ListSearchEmpty } from './ListSearch'
import BindingConfigurationFields from './BindingConfigurationFields'
import './sessions-workspace.css'

const roleLabels = { router: 'Router', issue: 'Issue', ticket: 'Ticket' }
type Role = keyof typeof roleLabels
const titleOf = (binding: SessionWorkspaceEntry) => binding.ownerTitle || binding.name || binding.id

function sessionIdentifiers(binding: SessionWorkspaceEntry) {
  const fields = [
    ['Issue ID', binding.issueId],
    ['会话名称', binding.name],
    binding.sessionId ? ['Session ID', binding.sessionId] : ['绑定 ID', binding.id],
  ]
  const seen = new Set([titleOf(binding)])
  const identifiers: string[] = []
  for (const [label, value] of fields) {
    if (!value || seen.has(value)) continue
    seen.add(value)
    identifiers.push(`${label} ${value}`)
  }
  return identifiers.join(' · ')
}

function archiveLabel(binding: SessionWorkspaceEntry) {
  const owner = binding.current ? '当前' : '历史'
  if (binding.lastError === 'session_archived') return owner + ' · 已归档'
  if (binding.lastError === 'archive_pending') return owner + ' · 待归档'
  return owner
}
const time = new Intl.DateTimeFormat('zh-CN', { dateStyle: 'short', timeStyle: 'short' })
const date = new Intl.DateTimeFormat('zh-CN', { dateStyle: 'short' })
const clock = new Intl.DateTimeFormat('zh-CN', { timeStyle: 'short' })
const keepBindingOnError = (status?: number) => status === undefined || status === 408 || status === 429 || status >= 500

export default function SessionsWorkspace({ query }: ViewProps) {
  const id = query.get('id') || ''
  const role = query.get('role') || ''
  const search = query.get('search') || ''
  const group = query.get('group') === 'issue' ? 'issue' : ''
  const issueId = query.get('issueId') || ''
  const ticketId = query.get('ticketId') || ''
  const source = consoleRoute(query.get('returnTo'))
  const returnTo = source ? source.pathname + source.search + source.hash : ''
  const filters = { role, search, group, issueId, ticketId, returnTo }
  const path = new URLSearchParams({ view: 'workspace', limit: '20' })
  if (role) path.set('role', role)
  if (search) path.set('search', search)
  const bindings = usePages<SessionWorkspaceEntry>('session-bindings?' + path)
  const groups = new Map<string, SessionWorkspaceEntry[]>()
  const visible = new Map((bindings.data || [])
    .filter(binding => (!issueId || binding.issueId === issueId)
      && (!ticketId || (binding.role === 'ticket' && binding.ownerId === ticketId)))
    .map(binding => [binding.id, binding]))
  const contextTargetVisible = !issueId && !ticketId
    || [...visible.values()].some(binding => !id || binding.id === id)
  useEffect(() => {
    if (!bindings.data || bindings.loading || bindings.error || contextTargetVisible || !bindings.next) return
    void bindings.more()
  }, [bindings.data, bindings.loading, bindings.error, bindings.next, bindings.more, contextTargetVisible])
  const statuses = useSessionAvatars([...visible.values()].filter(binding => binding.sessionUid).map(binding => bindingAvatarRef(binding.id)))
  for (const binding of visible.values()) {
    const key = group ? binding.issueId || binding.role : ''
    const rows = groups.get(key) || []
    rows.push(binding)
    groups.set(key, rows)
  }

  return <div className="sessions-workspace">
    <aside className="panel sessions-list" aria-label="Session 列表">
      <ListSearch page="sessions" key={search} value={search}
        commit={value => navigate(viewHref('sessions', id, { ...filters, search: value }))}/>
      {returnTo && <a className="sessions-return" href={returnTo}><ArrowLeft size={14} aria-hidden="true"/>返回所属对象</a>}
      <nav className="sessions-roles" aria-label="角色筛选">
        <a href={viewHref('sessions', id, { ...filters, role: '' })} aria-current={!role || undefined}>全部</a>
        {(Object.keys(roleLabels) as Role[]).map(value => <a key={value} aria-current={value === role || undefined}
          href={viewHref('sessions', id, { ...filters, role: value })}>{roleLabels[value]}</a>)}
      </nav>
      <label className="sessions-group"><input type="checkbox" checked={Boolean(group)}
        onChange={event => navigate(viewHref('sessions', id, { ...filters, group: event.target.checked ? 'issue' : '' }))}/> 按 Issue 分组</label>
      {bindings.error && <p className="sc-error" role="alert">无法读取 Session 列表 · {bindings.error}</p>}
      {!bindings.data && bindings.loading && <p className="sc-subtle" role="status">正在读取会话…</p>}
      {bindings.data && visible.size === 0 && !bindings.next && !bindings.loading && !bindings.error &&
        <ListSearchEmpty>没有匹配的 Session。</ListSearchEmpty>}
      <div className="sessions-rows" key={bindings.path}>
        {[...groups].map(([key, rows]) => <section key={key}>
          {group && <h3>{rows[0].issueId
            ? `Issue · ${rows[0].issueTitle || rows[0].issueId}` : key === 'router' ? '全局 Router' : '未找到所属 Issue'}</h3>}
          <ul>{rows.map(binding => {
            const title = titleOf(binding)
            const identifiers = sessionIdentifiers(binding)
            const description = identifiers ? `${title} · ${identifiers}` : title
            const workState = statuses.get(bindingAvatarRef(binding.id))?.state ?? 'unknown'
            const status = binding.current && binding.sessionUid ? sessionStateLabel(workState) : stateLabel(binding.state)
            const ownership = binding.current ? (binding.state === 'unassigned' ? '当前绑定' : '当前会话') : '历史会话'
            const activity = new Date(binding.activityAt)
            const timestamp = time.format(activity)
            return <li key={binding.id}>
              <a className="sessions-row" aria-current={binding.id === id ? 'true' : undefined}
                title={description}
                aria-label={`${description} ${roleLabels[binding.role]} · ${status} ${ownership} ${timestamp}`}
                href={viewHref('sessions', binding.id, filters)}>
                <SessionAvatar className="sc-avatar" state={workState}/>
                <span className="row-body">
                  <strong className="row-title">{title}</strong>
                  <span className="row-meta">
                    {binding.role === 'router'
                      ? <span className="workbench-type">{roleLabels.router}</span>
                      : <TypeLabel kind={binding.role}/>}
                    <time dateTime={binding.activityAt} title={`Core 最近记录时间 ${timestamp}`}>
                      {date.format(activity)}<span> {clock.format(activity)}</span>
                    </time>
                  </span>
                </span>
                <span className="sessions-state" title={ownership} data-state={binding.current ? workState : 'history'}>
                  {!binding.current && <History size={13} aria-hidden="true"/>}
                  {status}
                </span>
              </a>
            </li>
          })}</ul>
        </section>)}
        {bindings.next && <Button size="sm" variant="ghost" disabled={bindings.loading} onClick={bindings.more}>加载更多会话</Button>}
      </div>
    </aside>
    <SelectedSession key={id} id={id} returnTo={returnTo} filters={{ issueId, ticketId }}/>
  </div>
}

function SelectedSession({ id, returnTo, filters }: { id: string; returnTo: string; filters: Record<string, string> }) {
  const entry = useRecord<SessionWorkspaceEntry>(id ? `session-bindings/${encodeURIComponent(id)}?view=workspace` : '', keepBindingOnError)
  const binding = entry.data?.id === id && Object.hasOwn(roleLabels, entry.data.role) ? entry.data : undefined

  function panels(chat: ReactNode, streamToggle?: ReactNode, details?: ReactNode) {
    return <>
      <PaneResizer pane="sessions-list" label="调整 Session 列表宽度" side="left" min={280} initial={390} max={560}/>
      <section className="panel sessions-detail" aria-label="所选 Session">{chat}</section>
      <PaneResizer pane="sessions-summary" label="调整会话摘要宽度" side="right" min={220} initial={260} max={420}/>
      <aside className="panel session-summary" aria-label="Session 摘要">
        {binding ? <>
          <div className="session-summary-heading"><h2>{roleLabels[binding.role]} Session</h2>{streamToggle}</div>
          <SessionSummary binding={binding} filters={filters} returnTo={returnTo}/>
          {details}
        </> : <p className="sc-subtle">选择 Session 后显示关联信息。</p>}
      </aside>
    </>
  }

  if (!id) return panels(<div className="sc-empty">
    <MessagesSquare size={24}/><strong>选择一个 Session 查看对话</strong>
    <p>浏览 Router、Issue 或 Ticket 的独立会话。</p>
  </div>)
  if (!binding) return panels(<p className="sc-unavailable" role="status">
    {entry.error || entry.data ? <>不可查看 · 无法确认 Session 绑定 <code>{id}</code>。</> : '正在读取 Session 绑定…'}
  </p>)

  const access = !binding.current || binding.state === 'dormant' ? 'history' : binding.role === 'router' ? 'observe' : 'control'
  const identifiable = binding.sessionId && binding.sessionUid && binding.namespace && binding.name
  if (!identifiable || (access === 'control' && !canOpenChat(binding))) {
    return panels(<>
      <header className="sc-chat-header sc-width"><div className="sc-chat-title"><h2>{titleOf(binding)}</h2></div></header>
      <p className="sc-unavailable" role="status">
        {binding.state === 'unassigned' ? '待派发 · 首次工作指令送达 Core 后才启动 Session。'
          : binding.current && binding.state === 'pending' ? '正在等待 Session 就绪…'
          : '不可查看 · Session 未就绪或身份未确认。'}
      </p>
    </>)
  }
  return <Chat key={JSON.stringify([binding.id, binding.sessionId, binding.sessionUid, binding.namespace, binding.name, access])}
    binding={binding} title={titleOf(binding)} access={access} verified={!entry.error} renderWorkspace={panels}/>
}

function SessionSummary({ binding, filters, returnTo }: {
  binding: SessionWorkspaceEntry; filters: Record<string, string>; returnTo: string
}) {
  const issueId = binding.role === 'issue' ? binding.ownerId || binding.issueId : binding.issueId
  const ticketId = binding.role === 'ticket' && binding.ownerId
  return <dl>
    {issueId && <div><dt>Issue</dt><dd>
      <WorkbenchLink kind="issue" variant="object" href={contextHref('issue', issueId, filters, returnTo)}>{binding.issueTitle || (binding.role === 'issue' && binding.ownerTitle) || issueId}</WorkbenchLink>
    </dd></div>}
    {ticketId && <div><dt>Ticket</dt><dd>
      <WorkbenchLink kind="ticket" variant="object" href={contextHref('ticket', ticketId, { ...filters, issueId }, returnTo)}>{binding.ownerTitle || ticketId}</WorkbenchLink>
    </dd></div>}
    <div><dt>绑定状态</dt><dd>{archiveLabel(binding)} · {stateLabel(binding.state)}</dd></div>
    {binding.config && <BindingConfigurationFields binding={binding} grouped/>}
    <div><dt>绑定 ID</dt><dd><code>{binding.id}</code></dd></div>
    {binding.sessionId && <div><dt>Session ID</dt><dd><code>{binding.sessionId}</code></dd></div>}
    {binding.namespace && <div><dt>命名空间</dt><dd>{binding.namespace}</dd></div>}
    {binding.name && <div><dt>名称</dt><dd>{binding.name}</dd></div>}
    {binding.activityAt && <div><dt>最近活动</dt><dd>{time.format(new Date(binding.activityAt))}</dd></div>}
  </dl>
}
