import { useEffect, useLayoutEffect, useState, type CSSProperties, type FormEvent, type ReactNode, type KeyboardEvent as ReactKeyboardEvent, type PointerEvent as ReactPointerEvent } from 'react'
import { History, MessagesSquare, Search } from 'lucide-react'
import { Button } from '../components/ui/button'
import { consoleRoute, navigate, usePages, useRecord, viewHref, type ViewProps } from './observer'
import { Chat } from './session-chat/SessionChat'
import { canOpenChat, type SessionWorkspaceEntry } from './session-chat/protocol'
import { bindingAvatarRef, SessionAvatar, sessionStateLabel, useSessionAvatars } from './SessionAvatar'
import { contextHref } from './ObjectContext'
import { TypeLabel } from './WorkItemPresentation'
import { stateLabel } from '../workbench'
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
  const [listWidth, setListWidth] = useState(() => {
    const stored = Number(localStorage.getItem('superagent-sessions-list-width'))
    return Number.isFinite(stored) && stored >= 280 && stored <= 560 ? stored : 390
  })
  const [resizeStart, setResizeStart] = useState<{ pointerId: number; x: number; width: number }>()
  useLayoutEffect(() => {
    if (!resizeStart) return
    const { pointerId, x, width: initialWidth } = resizeStart
    const { style } = document.body
    const { userSelect, cursor } = style
    style.userSelect = 'none'
    style.cursor = 'col-resize'
    let width = initialWidth
    function move(event: PointerEvent) {
      if (event.pointerId !== pointerId) return
      width = Math.min(560, Math.max(280, initialWidth + event.clientX - x))
      setListWidth(width)
    }
    function finish(event: PointerEvent) {
      if (event.pointerId !== pointerId) return
      setResizeStart(undefined)
      if (event.type === 'pointerup') localStorage.setItem('superagent-sessions-list-width', String(width))
    }
    window.addEventListener('pointermove', move)
    window.addEventListener('pointerup', finish)
    window.addEventListener('pointercancel', finish)
    return () => {
      window.removeEventListener('pointermove', move)
      window.removeEventListener('pointerup', finish)
      window.removeEventListener('pointercancel', finish)
      style.userSelect = userSelect
      style.cursor = cursor
    }
  }, [resizeStart])
  function startResize(event: ReactPointerEvent<HTMLButtonElement>) {
    event.preventDefault()
    if (!resizeStart) setResizeStart({ pointerId: event.pointerId, x: event.clientX, width: listWidth })
  }
  function resizeWithKeyboard(event: ReactKeyboardEvent<HTMLButtonElement>) {
    const step = event.shiftKey ? 40 : 16
    let width = listWidth
    if (event.key === 'ArrowLeft') width -= step
    else if (event.key === 'ArrowRight') width += step
    else if (event.key === 'Home') width = 280
    else if (event.key === 'End') width = 560
    else return
    event.preventDefault()
    const next = Math.min(560, Math.max(280, width))
    setListWidth(next)
    localStorage.setItem('superagent-sessions-list-width', String(next))
  }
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
  const statuses = useSessionAvatars([...visible.keys()].map(bindingAvatarRef))
  for (const binding of visible.values()) {
    const key = group ? binding.issueId || binding.role : ''
    const rows = groups.get(key) || []
    rows.push(binding)
    groups.set(key, rows)
  }

  return <div className={'sessions-workspace' + (resizeStart ? ' is-resizing' : '')}
    style={{ '--sessions-list-width': `${listWidth}px` } as CSSProperties}>
    <aside className="panel sessions-list" aria-label="Session 列表">
      <h2>所有会话</h2>
      {returnTo && <a className="sessions-return" href={returnTo}>返回所属对象</a>}
      <SessionSearch key={search} value={search}
        commit={value => navigate(viewHref('sessions', id, { ...filters, search: value }))}/>
      <nav className="sessions-roles" aria-label="角色筛选">
        <a href={viewHref('sessions', id, { ...filters, role: '' })} aria-current={!role || undefined}>全部</a>
        {(Object.keys(roleLabels) as Role[]).map(value => <a key={value} aria-current={value === role || undefined}
          href={viewHref('sessions', id, { ...filters, role: value })}>{roleLabels[value]}</a>)}
      </nav>
      <label className="sessions-group"><input type="checkbox" checked={Boolean(group)}
        onChange={event => navigate(viewHref('sessions', id, { ...filters, group: event.target.checked ? 'issue' : '' }))}/> 按 Issue 分组</label>
      {bindings.error && <p className="sc-error" role="alert">无法读取 Session 列表 · {bindings.error}</p>}
      {!bindings.data && bindings.loading && <p className="sc-subtle" role="status">正在读取会话…</p>}
      {bindings.data && visible.size === 0 && !bindings.next && !bindings.loading && <p className="sc-subtle">没有匹配的 Session。</p>}
      <div className="sessions-rows">
        {[...groups].map(([key, rows]) => <section key={key}>
          {group && <h3>{rows[0].issueId
            ? `Issue · ${rows[0].issueTitle || rows[0].issueId}` : key === 'router' ? '全局 Router' : '未找到所属 Issue'}</h3>}
          <ul>{rows.map(binding => {
            const title = titleOf(binding)
            const identifiers = sessionIdentifiers(binding)
            const description = identifiers ? `${title} · ${identifiers}` : title
            const workState = statuses.get(bindingAvatarRef(binding.id))?.state ?? 'unknown'
            const status = binding.current ? sessionStateLabel(workState) : stateLabel(binding.state)
            const ownership = binding.current ? '当前会话' : '历史会话'
            const activity = new Date(binding.activityAt)
            const timestamp = time.format(activity)
            return <li key={binding.id}>
              <a className="sessions-row" aria-current={binding.id === id ? 'true' : undefined}
                title={description}
                aria-label={`${description} ${roleLabels[binding.role]} · ${status} ${ownership} ${timestamp}`}
                href={viewHref('sessions', binding.id, filters)}>
                <SessionAvatar className="sc-avatar" state={workState}/>
                <span className="sessions-row-body">
                  <strong>{title}</strong>
                  <span className="sessions-row-meta">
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
      </div>
      {bindings.next && <Button size="sm" variant="ghost" disabled={bindings.loading} onClick={() => void bindings.more()}>加载更多会话</Button>}
    </aside>
    <button className="sessions-resizer" type="button" aria-label="调整 Session 列表宽度"
      aria-valuemin={280} aria-valuemax={560} aria-valuenow={Math.round(listWidth)}
      onPointerDown={startResize} onKeyDown={resizeWithKeyboard}/>
    <SelectedSession key={id} id={id} returnTo={returnTo} filters={{ issueId, ticketId }}/>
  </div>
}

function SessionSearch({ value, commit }: { value: string; commit: (value: string) => void }) {
  const [draft, setDraft] = useState(value)
  function submit(event: FormEvent) {
    event.preventDefault()
    commit(draft.trim())
  }
  return <form className="sessions-search" role="search" onSubmit={submit}>
    <input type="search" aria-label="搜索 Session 名称或 ID" placeholder="搜索名称或 ID" value={draft}
      onChange={event => setDraft(event.target.value)}/>
    <Button type="submit" variant="ghost" size="icon-sm" aria-label="搜索"><Search size={16}/></Button>
  </form>
}

function SelectedSession({ id, returnTo, filters }: { id: string; returnTo: string; filters: Record<string, string> }) {
  const entry = useRecord<SessionWorkspaceEntry>(id ? `session-bindings/${encodeURIComponent(id)}?view=workspace` : '', keepBindingOnError)
  const binding = entry.data?.id === id && Object.hasOwn(roleLabels, entry.data.role) ? entry.data : undefined

  function panels(chat: ReactNode, streamToggle?: ReactNode, details?: ReactNode) {
    return <>
      <section className="panel sessions-detail" aria-label="所选 Session">{chat}</section>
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
        {binding.current && binding.state === 'pending' ? '正在等待 Session 就绪…' : '不可查看 · Session 未就绪或身份未确认。'}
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
      <a href={contextHref('issue', issueId, filters, returnTo)}>
        {binding.issueTitle || (binding.role === 'issue' && binding.ownerTitle) || issueId}
      </a>
    </dd></div>}
    {ticketId && <div><dt>Ticket</dt><dd>
      <a href={contextHref('ticket', ticketId, { ...filters, issueId }, returnTo)}>{binding.ownerTitle || ticketId}</a>
    </dd></div>}
    <div><dt>绑定状态</dt><dd>{archiveLabel(binding)} · {stateLabel(binding.state)}</dd></div>
    <div><dt>绑定 ID</dt><dd><code>{binding.id}</code></dd></div>
    {binding.sessionId && <div><dt>Session ID</dt><dd><code>{binding.sessionId}</code></dd></div>}
    {binding.namespace && <div><dt>命名空间</dt><dd>{binding.namespace}</dd></div>}
    {binding.name && <div><dt>名称</dt><dd>{binding.name}</dd></div>}
    {binding.activityAt && <div><dt>最近活动</dt><dd>{time.format(new Date(binding.activityAt))}</dd></div>}
  </dl>
}
