import { useEffect, useState, type FormEvent } from 'react'
import { MessagesSquare, Search } from 'lucide-react'
import { Button } from '../components/ui/button'
import { navigate, usePages, useRecord, viewHref, type ViewProps } from './observer'
import { Chat } from './session-chat/SessionChat'
import { canOpenChat, type SessionWorkspaceEntry } from './session-chat/protocol'
import { bindingAvatarRef, SessionAvatar, sessionStateLabel, useSessionAvatars } from './SessionAvatar'
import { contextHref, ObjectContextBreadcrumb } from './ObjectContext'
import { StatusToken } from './WorkItemPresentation'
import { stateLabel } from '../workbench'
import './sessions-workspace.css'

const roleLabels = { router: 'Router', issue: 'Issue', ticket: 'Ticket' }
type Role = keyof typeof roleLabels
const titleOf = (binding: SessionWorkspaceEntry) => binding.ownerTitle || binding.name || binding.id
function archiveLabel(binding: SessionWorkspaceEntry) {
  const owner = binding.current ? '当前' : '历史'
  if (binding.lastError === 'session_archived') return owner + ' · 已归档'
  if (binding.lastError === 'archive_pending') return owner + ' · 待归档'
  return owner
}
const time = new Intl.DateTimeFormat('zh-CN', { dateStyle: 'short', timeStyle: 'short' })
const keepBindingOnError = (status?: number) => status === undefined || status === 408 || status === 429 || status >= 500

export default function SessionsWorkspace({ query }: ViewProps) {
  const id = query.get('id') || ''
  const role = query.get('role') || ''
  const search = query.get('search') || ''
  const group = query.get('group') === 'issue' ? 'issue' : ''
  const issueId = query.get('issueId') || ''
  const ticketId = query.get('ticketId') || ''
  const returnTo = query.get('returnTo') || ''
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
    if ((!issueId && !ticketId) || !bindings.data || bindings.loading || contextTargetVisible || !bindings.next) return
    void bindings.more()
  }, [bindings.data, bindings.loading, bindings.next, bindings.more, contextTargetVisible, issueId, ticketId])
  const statuses = useSessionAvatars([...visible.keys()].map(bindingAvatarRef))
  for (const binding of visible.values()) {
    const key = group ? binding.issueId || binding.role : ''
    const rows = groups.get(key) || []
    rows.push(binding)
    groups.set(key, rows)
  }

  return <div className="sessions-workspace">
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
          <ul>{rows.map(binding => <li key={binding.id}>
            <a className="sessions-row" aria-current={binding.id === id ? 'true' : undefined}
              href={viewHref('sessions', binding.id, filters)}>
              <SessionAvatar className="sc-avatar" state={statuses.get(bindingAvatarRef(binding.id))?.state}/>
              <span className="sessions-row-body">
                <strong>{titleOf(binding)}</strong>
                <span><code>{binding.name || binding.id}</code>{binding.sessionId && binding.sessionId !== binding.name && <> · <code>{binding.sessionId}</code></>}</span>
                <span>{roleLabels[binding.role]} Session</span>
                {binding.role === 'ticket' && <span>所属 Ticket · {binding.ownerId}{binding.issueId && <> · Issue {binding.issueId}</>}</span>}
                {binding.role === 'issue' && binding.issueId && <span>所属 Issue · {binding.issueId}</span>}
                {binding.role === 'router' && <span>系统观测 · Router</span>}
              </span>
              <span className="sessions-row-meta">
                <span>{roleLabels[binding.role]} · {archiveLabel(binding)}</span>
                {binding.current
                  ? <span className="session-live-status">{sessionStateLabel(statuses.get(bindingAvatarRef(binding.id))?.state)}</span>
                  : <StatusToken compact status={binding.state || 'unknown'}/>}
                <time dateTime={binding.activityAt} title="Core 最近记录时间">{time.format(new Date(binding.activityAt))}</time>
              </span>
            </a>
          </li>)}</ul>
        </section>)}
      </div>
      {bindings.next && <Button size="sm" variant="ghost" disabled={bindings.loading} onClick={() => void bindings.more()}>加载更多会话</Button>}
    </aside>
    <section className="panel sessions-detail" aria-label="所选 Session">
      {id ? <SelectedSession key={id} id={id} returnTo={returnTo} filters={{ issueId, ticketId }}/> : <div className="sc-empty">
        <MessagesSquare size={24}/><strong>选择一个 Session 查看对话</strong>
        <p>浏览 Router、Issue 或 Ticket 的独立会话。</p>
      </div>}
    </section>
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
  const entry = useRecord<SessionWorkspaceEntry>(`session-bindings/${encodeURIComponent(id)}?view=workspace`, keepBindingOnError)
  const binding = entry.data
  if ((!binding && entry.error) || (binding && (binding.id !== id || !Object.hasOwn(roleLabels, binding.role)))) {
    return <p className="sc-unavailable" role="status">不可查看 · 无法确认 Session 绑定 <code>{id}</code>。</p>
  }
  if (!binding) return <p className="sc-unavailable" role="status">正在读取 Session 绑定…</p>
  const access = !binding.current || binding.state === 'dormant' ? 'history' : binding.role === 'router' ? 'observe' : 'control'
  const identifiable = binding.sessionId && binding.sessionUid && binding.namespace && binding.name
  const context = {
    issueId: binding.issueId,
    issueTitle: binding.issueTitle,
    ticketId: binding.role === 'ticket' ? binding.ownerId : undefined,
    ticketTitle: binding.role === 'ticket' ? binding.ownerTitle : undefined,
    sessionBindingId: binding.id,
    sessionTitle: titleOf(binding),
    sessionRole: binding.role,
  }
  return <>
    <div className="sessions-detail-context">
      <ObjectContextBreadcrumb context={context} current={{ kind: 'session', id: binding.id, label: `${roleLabels[binding.role]} Session` }} filters={filters} returnTo={returnTo}/>
      <span><code>{binding.id}</code> · {archiveLabel(binding)} · {stateLabel(binding.state)}</span>
      {binding.role === 'issue' && binding.ownerId && <a href={contextHref('issue', binding.ownerId, {}, returnTo)}>打开 Issue 详情</a>}
      {binding.role === 'ticket' && binding.ownerId && <a href={contextHref('ticket', binding.ownerId, { issueId: binding.issueId || '' }, returnTo)}>打开 Ticket 详情</a>}
    </div>
    {identifiable && (access !== 'control' || canOpenChat(binding))
      ? <Chat key={JSON.stringify([binding.id, binding.sessionId, binding.sessionUid, binding.namespace, binding.name, access])}
        binding={binding} title={titleOf(binding)} access={access} verified={!entry.error} embedded/>
      : <p className="sc-unavailable" role="status">
        {binding.current && binding.state === 'pending' ? '正在等待 Session 就绪…' : '不可查看 · Session 未就绪或身份未确认。'}
      </p>}
  </>
}
