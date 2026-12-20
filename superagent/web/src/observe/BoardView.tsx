import { useMemo } from 'react'
import { AlertTriangle, CheckCircle2, CircleDot, Clock3, Layers3, Search, Ticket, XCircle } from 'lucide-react'
import { Button } from '../components/ui/button'
import { formatTime, stateLabel, type WorkbenchRow } from '../workbench'
import { navigate, usePages, viewHref, type ViewProps } from './observer'
import './board.css'

type Item = WorkbenchRow & { id: string; title: string; status: string; createdAt: string; updatedAt?: string; issueId?: string }
type WorkItem = Item & { type: 'issue' | 'ticket'; parent?: Item }
const statusOrder = ['active', 'ready', 'pending', 'blocked', 'completed', 'canceled']
const statusIcon: Record<string, typeof Clock3> = { active: Clock3, ready: CheckCircle2, pending: Clock3, blocked: AlertTriangle, completed: CheckCircle2, canceled: XCircle }
const statusClass = (status: string) => status.replace(/[^a-z-]/g, '-')
const typeLabel = (type: WorkItem['type']) => type === 'issue' ? 'Issue' : 'Ticket'

function StatusPill({ status }: { status: string }) {
  const Icon = statusIcon[status] || Clock3
  return <span className={'board-status board-status-' + statusClass(status)}><Icon size={13}/>{stateLabel(status)}</span>
}
function TypeTag({ type }: { type: WorkItem['type'] }) {
  return <span className={'board-type board-type-' + type}>{typeLabel(type)}</span>
}
function Card({ item, ticketCount, completedTickets }: { item: WorkItem; ticketCount?: number; completedTickets?: number }) {
  const href = viewHref(item.type, item.id)
  const progress = item.type === 'issue' && ticketCount ? Math.round(((completedTickets || 0) / ticketCount) * 100) : 0
  return <a className={'board-card board-card-' + item.type} href={href} data-status={item.status}>
    <div className="board-card-top"><TypeTag type={item.type}/><StatusPill status={item.status}/></div>
    <h3>{item.title || item.id}</h3>
    <div className="board-card-meta"><code>{item.id}</code><time dateTime={item.updatedAt || item.createdAt}>{formatTime(item.updatedAt || item.createdAt)}</time></div>
    {item.type === 'ticket' && item.parent && <p className="board-parent"><Layers3 size={14}/> {item.parent.title || item.parent.id}</p>}
    {item.type === 'issue' && ticketCount !== undefined && <div className="board-progress" aria-label={`${completedTickets || 0} 个 Ticket 已完成，共 ${ticketCount} 个`}><span><Ticket size={14}/> {ticketCount} 个 Ticket</span><strong>{progress}%</strong><i><b style={{ width: `${progress}%` }}/></i></div>}
  </a>
}

export default function BoardView({ query }: ViewProps) {
  const showCompleted = query.get('completed') === '1'
  const mode = query.get('filter') || 'current'
  const search = query.get('search') || ''
  const issues = usePages<Item>('issues?limit=100&order=newest&preview=true')
  const tickets = usePages<Item>('tickets?limit=100&order=newest&preview=true')
  const issueRows = issues.data || []
  const ticketRows = tickets.data || []
  const issueById = new Map(issueRows.map(issue => [issue.id, issue]))
  const items = useMemo(() => {
    const lower = search.trim().toLocaleLowerCase()
    const matches = (item: WorkItem) => !lower || [item.title, item.id, item.parent?.title, item.parent?.id].filter(Boolean).some(value => String(value).toLocaleLowerCase().includes(lower))
    const visibleIssues = issueRows.filter(issue => (showCompleted || !['completed', 'canceled'].includes(issue.status)) && matches({ ...issue, type: 'issue' }))
    const visibleIssueIds = new Set(visibleIssues.map(issue => issue.id))
    const visibleTickets = ticketRows.filter(ticket => {
      const parent = issueById.get(ticket.issueId || '')
      if (parent && !visibleIssueIds.has(parent.id) && !showCompleted) return false
      const item = { ...ticket, type: 'ticket' as const, parent }
      if (mode === 'attention' && !['blocked', 'failed'].includes(ticket.status)) return false
      if (mode === 'current' && ['completed', 'canceled'].includes(ticket.status)) return false
      return matches(item)
    })
    const filteredIssues = visibleIssues.filter(issue => mode !== 'attention' || ['blocked', 'active', 'pending'].includes(issue.status))
    return { issues: filteredIssues.map(issue => ({ ...issue, type: 'issue' as const })), tickets: visibleTickets.map(ticket => ({ ...ticket, type: 'ticket' as const, parent: issueById.get(ticket.issueId || '') })) }
  }, [issueRows, ticketRows, issueById, mode, search, showCompleted])
  const ticketStats = new Map<string, { total: number; completed: number }>()
  for (const ticket of ticketRows) {
    if (!ticket.issueId) continue
    const current = ticketStats.get(ticket.issueId) || { total: 0, completed: 0 }
    current.total += 1
    if (ticket.status === 'completed') current.completed += 1
    ticketStats.set(ticket.issueId, current)
  }
  const columns = statusOrder.map(status => ({ status, items: [...items.issues, ...items.tickets].filter(item => item.status === status) })).filter(column => column.items.length || showCompleted || column.status === 'active')
  function setQuery(next: Record<string, string>) {
    const nextQuery = new URLSearchParams(query)
    for (const [key, value] of Object.entries(next)) value ? nextQuery.set(key, value) : nextQuery.delete(key)
    navigate(viewHref('board') + (nextQuery.size ? '?' + nextQuery : ''))
  }
  return <div className="board" aria-label="Issue 与 Ticket 看板">
    <section className="panel board-toolbar">
      <div className="board-toolbar-main"><div className="board-search"><Search size={16}/><input aria-label="搜索 Issue 或 Ticket" value={search} onChange={event => setQuery({ search: event.target.value })} placeholder="搜索 Issue 或 Ticket"/></div><span className="board-count">{items.issues.length} 个 Issue · {items.tickets.length} 个 Ticket</span></div>
      <div className="board-filters" aria-label="看板筛选">{[['current','当前工作'],['all','全部状态'],['attention','需要关注']].map(([value,label]) => <a key={value} href={viewHref('board', '', { filter: value === 'current' ? '' : value, search, completed: showCompleted ? '1' : '' })} aria-current={mode === value ? 'true' : undefined}>{label}</a>)}<label><input type="checkbox" checked={showCompleted} onChange={event => setQuery({ completed: event.target.checked ? '1' : '' })}/> 显示已完成</label></div>
    </section>
    <div className="board-columns">{columns.map(column => <section className="board-column" key={column.status} aria-labelledby={'board-column-' + column.status}><header><h2 id={'board-column-' + column.status}><StatusPill status={column.status}/></h2><span>{column.items.length}</span></header><div className="board-column-items">{column.items.map(item => { const stats = item.type === 'issue' ? ticketStats.get(item.id) : undefined; return <Card key={item.type + '-' + item.id} item={item} ticketCount={stats?.total} completedTickets={stats?.completed}/> })}</div>{!column.items.length && <p className="board-empty">暂无工作项</p>}</section>)}</div>
    {(issues.error || tickets.error) && <p className="read-error" role="alert">看板读取失败 · {issues.error || tickets.error}</p>}
    {!issues.data && !tickets.data && !issues.error && !tickets.error && <p className="panel empty">正在读取看板…</p>}
  </div>
}
