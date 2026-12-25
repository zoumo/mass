import type { Page, Route } from '@playwright/test'

export type BoardRecord = {
  id: string
  title: string
  status: string
  createdAt: string
  issueId?: string
  issueTitle?: string
}

export const lanePath = '**/apis/core/v1/board/lane?*'
export const laneQuery = (route: Route) => new URL(route.request().url()).searchParams

export async function mockBoard(page: Page, rows: () => { issues?: BoardRecord[]; tickets?: BoardRecord[] }, options: {
  revision?: () => string
  beforeLane?: (route: Route, query: URLSearchParams) => boolean | void | Promise<boolean | void>
} = {}) {
  const revision = options.revision || (() => 'initial')
  await page.route('**/apis/core/v1/board/revision', route => route.fulfill({ json: { revision: revision() } }))
  await page.route(lanePath, async route => {
    const query = laneQuery(route)
    if (await options.beforeLane?.(route, query)) return
    const { issues = [], tickets = [] } = rows()
    const issueRows = issues.map(issue => ({
      ...issue, type: 'issue',
      ticketCount: tickets.filter(ticket => ticket.issueId === issue.id).length,
      completedTickets: tickets.filter(ticket => ticket.issueId === issue.id && ticket.status === 'completed').length,
    }))
    const ticketRows = tickets.map(ticket => ({
      ...ticket, type: 'ticket', issueId: ticket.issueId || '',
      issueTitle: issues.find(issue => issue.id === ticket.issueId)?.title ?? ticket.issueTitle ?? '',
    }))
    const status = query.get('status')
    const filter = query.get('filter')
    const kind = query.get('kind')
    const term = query.get('search')?.toLowerCase() || ''
    const base = [...issueRows, ...ticketRows].filter(row => row.status === status && (
      filter === 'all' || (filter === 'attention'
        ? status === 'blocked' || status === 'active' && row.type === 'issue'
        : query.get('completed') !== '0' || status === 'active' || status === 'blocked')
    ))
    const filtered = base.filter(row => (kind === 'all' || kind === row.type) &&
      (!term || [row.id, row.title, row.issueId, row.issueTitle].some(value => value?.toLowerCase().includes(term))))
    const version = revision()
    const cursor = query.get('cursor')
    const [cursorRevision, offsetText] = cursor?.split('/+') ?? []
    if (cursor && cursorRevision !== version) return route.fulfill({ status: 409 })
    const offset = Number(offsetText || 0)
    return route.fulfill({ json: {
      revision: version, total: filtered.length, baseTotal: base.length, items: filtered.slice(offset, offset + 50),
      nextCursor: offset + 50 < filtered.length ? version + '/+' + (offset + 50) : undefined,
    } })
  })
}
