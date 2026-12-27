import { expect, type Locator } from '@playwright/test'
import { observerTest as test } from './browser-fixtures'
import { mockBoard } from './board-fixture'

const issue = { id: 'parent', title: 'Release', status: 'active', createdAt: '2026-01-01T00:00:00Z' }
const tickets = Array.from({ length: 51 }, (_, index) => ({
  id: 't-' + (index + 1), title: 'Task ' + (index + 1), issueId: issue.id, status: 'active', createdAt: issue.createdAt,
}))

test.beforeEach(async ({ page }) => {
  await mockBoard(page, () => ({ issues: [issue], tickets }))
  await page.route('**/apis/core/v1/issues?*', route => route.fulfill({ json: { items: [issue] } }))
  await page.route('**/apis/core/v1/issues/parent', route => route.fulfill({ json: issue }))
  await page.route('**/apis/core/v1/issues/parent/activity?*', route => route.fulfill({ json: { items: [] } }))
  await page.route('**/apis/core/v1/tickets?*', route => {
    const query = new URL(route.request().url()).searchParams
    if (!query.has('issueId')) expect(query.get('limit')).toBe('100')
    else expect(query.get('issueId')).toBe(issue.id)
    const json = query.get('cursor') === 'last'
      ? { items: tickets.slice(50) }
      : { items: tickets.slice(0, 50), nextCursor: 'last' }
    return route.fulfill({ json })
  })
  await page.route('**/apis/core/v1/tickets/*?*', route => {
    const id = new URL(route.request().url()).pathname.split('/').pop()
    return route.fulfill({ json: tickets.find(ticket => ticket.id === id) })
  })
  await page.route('**/apis/core/v1/internal-events?*', route => route.fulfill({ json: { items: [] } }))
  await page.route('**/apis/core/v1/session-bindings?*', route => route.fulfill({ json: { items: [] } }))
})

test('Sessions returns to filtered Console routes and hides invalid destinations', async ({ page, baseURL }) => {
  const open = async (returnTo: string) => {
    await page.goto('/console/sessions?' + new URLSearchParams({ returnTo }))
    await expect(page.getByLabel('Session 列表', { exact: true })).toBeVisible()
  }
  const back = page.getByRole('link', { name: '返回所属对象' })
  for (const invalid of ['https://example.org/console/issue', '//example.org/console/', '/console/unknown', '/outside', 'http://[']) {
    await open(invalid)
    await expect(back).toHaveCount(0)
  }
  const record = '/console/?view=internal-events&id=event'
  await open(record)
  await expect(back).toHaveAttribute('href', record)
  const detail = new URL('/console/issue?id=parent&filter=ticket', baseURL)
  await open(detail.href)
  await back.click()
  await expect(page).toHaveURL(detail.href)
  await expect(page.getByLabel('筛选活动').getByText('Ticket')).toHaveAttribute('aria-current', 'true')
})

for (const path of ['/console/issue?id=parent&filter=ticket', '/console/ticket?id=t-1&issueId=parent']) {
  test(`properties return to the same filtered detail at ${path}`, async ({ page, baseURL }) => {
    await page.setViewportSize({ width: 390, height: 844 })
    const { pathname, search } = new URL(path, baseURL)
    const otherView = pathname === '/console/issue' ? '/console/ticket' : '/console/issue'
    const open = (returnTo: string) => page.goto(path + '&panel=properties&returnTo=' + encodeURIComponent(returnTo))
    const back = page.getByRole('link', { name: /返回 (Issue|Ticket) 详情/ })
    for (const invalid of [
      pathname, pathname + '?id=other', path + '&panel=properties',
      otherView + search, 'https://example.org' + path,
    ]) {
      await open(invalid)
      await expect(back).toHaveAttribute('href', path)
    }
    const detail = new URL(path + '&returnTo=%2Fconsole%2Fboard', baseURL)
    await open(detail.href)
    await back.click()
    await expect(page).toHaveURL(detail.href)
  })
}

async function expectSubtasks(card: Locator, count: number) {
  await expect(card.locator('header span')).toHaveText(String(count))
  await expect(card.getByRole('link')).toHaveCount(count)
  await expect(card.getByRole('combobox')).toHaveCount(0)
  await expect(card.getByRole('button')).toHaveCount(0)
  await expect(card).not.toContainText(/已加载|每页|加载更多/)
}

test('Issue subtasks load the complete collection and survive a properties round trip', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 })
  const rows = Array.from({ length: 107 }, (_, i) => ({ ...tickets[0], id: 't-' + (i + 1), title: 'Task ' + (i + 1) }))
  const reads: number[] = []
  const lastPage = Promise.withResolvers<void>()
  await page.route('**/apis/core/v1/tickets?*', async route => {
    const query = new URL(route.request().url()).searchParams
    expect(query.get('issueId')).toBe('parent')
    expect(query.get('limit')).toBe('50')
    const start = Number(query.get('cursor'))
    reads.push(start)
    if (start === 100) await lastPage.promise
    const end = start + 50
    return route.fulfill({ json: { items: rows.slice(start, end), nextCursor: end < rows.length ? String(end) : '' } })
  })
  await page.goto('/console/issue?id=parent&filter=ticket')
  await page.getByRole('button', { name: '暂停自动刷新' }).click()
  const detailURL = page.url()
  const subtasks = page.getByRole('region', { name: 'Ticket 子任务' })
  try {
    await expect.poll(() => reads).toEqual([0, 50, 100])
    await expect(subtasks.getByRole('status')).toContainText('正在读取')
    await expect(subtasks.locator('header span, a, select, button')).toHaveCount(0)
  } finally {
    lastPage.resolve()
  }
  await expectSubtasks(subtasks, rows.length)
  const last = subtasks.getByRole('link').last()
  await last.scrollIntoViewIfNeeded()
  await expect(last).toBeInViewport()
  expect(await subtasks.getByRole('list').evaluate(node => node.scrollTop)).toBeGreaterThan(0)
  expect((await subtasks.boundingBox())!.height).toBeLessThanOrEqual(384)
  await page.getByRole('link', { name: '会话与子任务' }).click()
  await expect(page.getByLabel('基础信息').getByText('最近活动')).toBeVisible()
  await expectSubtasks(subtasks, rows.length)
  await expect(subtasks.getByRole('link').first()).toBeInViewport()
  await page.getByRole('link', { name: '返回 Issue 详情' }).click()
  await expect(page).toHaveURL(detailURL)
  await expectSubtasks(subtasks, rows.length)
  await expect(last).toHaveAttribute('href', '/console/ticket?id=t-107&issueId=parent')
})

test('Issue subtasks shrink to fit and retain the same controls at 14 and 50 Tickets', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  let count = 1
  await page.route('**/apis/core/v1/tickets?*', route => route.fulfill({ json: { items: tickets.slice(0, count) } }))
  await page.goto('/console/issue?id=parent')
  await page.getByRole('button', { name: '暂停自动刷新' }).click()
  const card = page.getByRole('region', { name: 'Ticket 子任务' })
  await expectSubtasks(card, count)
  const short = (await card.boundingBox())!.height
  expect(short).toBeLessThan(260)
  for (count of [14, 50]) {
    await page.getByRole('button', { name: '刷新', exact: true }).click()
    await expectSubtasks(card, count)
    const height = (await card.boundingBox())!.height
    console.log('Issue subtasks', { short, count, height })
    expect(height).toBeGreaterThan(short)
    expect(height).toBeLessThanOrEqual(384)
    await expect(page.getByLabel(/每页条数/)).toHaveCount(0)
  }
  count = 0
  await page.getByRole('button', { name: '刷新', exact: true }).click()
  await expect(card).toHaveCount(0)
})

test('Issue subtasks retry a failed continuation and reject repeated cursors without publishing partial totals', async ({ page }) => {
  let attempt = 0
  const reads: string[] = []
  await page.route('**/apis/core/v1/tickets?*', route => {
    const cursor = new URL(route.request().url()).searchParams.get('cursor')
    reads.push(cursor || 'first')
    if (!cursor) {
      attempt++
      if (attempt === 4) return route.fulfill({ json: { items: tickets.slice(0, 1) } })
      return route.fulfill({ json: { items: tickets.slice(0, 50), nextCursor: 'last' } })
    }
    if (attempt === 1) return route.fulfill({ status: 503 })
    return route.fulfill({ json: { items: tickets.slice(50), nextCursor: attempt === 3 ? 'last' : '' } })
  })
  await page.goto('/console/issue?id=parent')
  await page.getByRole('button', { name: '暂停自动刷新' }).click()
  const card = page.getByRole('region', { name: 'Ticket 子任务' })
  const refresh = page.getByRole('button', { name: '刷新', exact: true })
  await expect(card.getByRole('alert')).toContainText('503')
  await expect(card.locator('header span, a, select, button')).toHaveCount(0)
  await refresh.click()
  await expectSubtasks(card, 51)
  await refresh.click()
  await expect(card.getByRole('alert')).toContainText('分页游标重复')
  await expect(card.getByRole('alert')).toContainText('快照已过时')
  await expect(card.locator('header span')).toHaveCount(0)
  await expect(card.getByRole('link')).toHaveCount(51)
  await refresh.click()
  await expectSubtasks(card, 1)
  await expect(card.getByRole('alert')).toHaveCount(0)
  expect(reads).toEqual(['first', 'last', 'first', 'last', 'first', 'last', 'first'])
})

for (const width of [1440, 390]) {
  test(`board restores a paginated Ticket, filters and scroll position at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 844 })
    await page.goto('/console/board?search=Task&filter=all&completed=0')
    const filters = page.getByRole('search', { name: '看板筛选' })
    const ticketFilter = filters.getByRole('radio', { name: 'Ticket' })
    await ticketFilter.check()
    const boardURL = page.url()
    const board = page.getByLabel('Issue 与 Ticket 看板')
    const active = board.getByRole('region', { name: '进行中' })
    await expect(active.getByRole('link')).toHaveCount(50)
    await active.locator('.lane-items').evaluate(node => { node.scrollTop = node.scrollHeight })
    const last = board.getByRole('link', { name: /Task 51/ })
    await last.scrollIntoViewIfNeeded()
    const position = () => last.evaluate(node => node.parentElement!.scrollTop)
    await last.focus()
    const before = await position()
    expect(before).toBeGreaterThan(0)
    await page.keyboard.press('Enter')
    await expect(page.getByRole('heading', { name: 'Task 51' })).toBeVisible()
    await expect(page.getByRole('region', { name: 'Ticket 进展流程' })).toBeVisible()
    await expect(page.getByRole('region', { name: 'Ticket 详情' })).toBeFocused()
    await expect(board).toHaveCount(0)
    await page.keyboard.press('Tab')
    const back = page.getByRole('link', { name: '返回看板' })
    await expect(back).toBeFocused()
    await expect(back).toHaveCSS('outline-style', 'solid')
    if (width === 390) await page.keyboard.press('Enter')
    else await page.goBack()
    await expect(page).toHaveURL(boardURL)
    await expect(filters.getByRole('searchbox')).toHaveValue('Task')
    await expect(ticketFilter).toBeChecked()
    await expect(last).toBeFocused()
    await expect(last).toBeInViewport()
    await expect.poll(position).toBe(before)
    await page.goForward()
    await expect(page.getByRole('heading', { name: 'Task 51' })).toBeVisible()
    await page.getByLabel('主导航').getByRole('link', { name: '看板' }).click()
    await expect(page).toHaveURL(boardURL)
    await expect(filters.getByRole('searchbox')).toHaveValue('Task')
    await expect(ticketFilter).toBeChecked()
    await expect(last).toBeFocused()
    await expect.poll(position).toBe(before)
  })
}

test('Issue properties report missing records and keep the filtered return path', async ({ page }) => {
  await page.route('**/apis/core/v1/issues/parent', route => route.fulfill({ status: 404 }))
  await page.goto('/console/issue?id=parent&filter=message&panel=properties')
  const panel = page.getByRole('region', { name: 'Issue 属性与观测' })
  await expect(panel.getByRole('alert')).toContainText('404')
  await expect(panel.getByRole('link')).toHaveCount(1)
  await expect(panel.getByRole('link', { name: '返回 Issue 详情' })).toHaveAttribute('href', '/console/issue?id=parent&filter=message')
})

test('board and parent links open standalone details without unrelated list reads', async ({ page }) => {
  await page.route('**/apis/core/v1/tickets?*', route => route.fulfill({ json: { items: tickets.slice(0, 1) } }))
  await page.goto('/console/')
  const card = page.getByRole('link', { name: /Issue.*Release/ })
  await expect(card).toBeVisible()
  await page.getByRole('button', { name: '暂停自动刷新' }).click()
  const lists: string[] = []
  page.on('request', request => {
    const url = new URL(request.url())
    if (/\/v1\/(issues|tickets)$/.test(url.pathname)) lists.push(url.pathname + '?' + url.searchParams.get('issueId'))
  })

  await card.click()
  const subtasks = page.getByRole('region', { name: 'Ticket 子任务' })
  await subtasks.getByRole('link', { name: /Task 1/ }).click()
  await expect(page.getByRole('heading', { name: 'Task 1' })).toBeVisible()
  await page.getByLabel('Ticket 侧栏', { exact: true }).getByRole('link', { name: 'Release' }).click()
  await expect(subtasks.getByRole('link')).toHaveCount(1)
  expect(lists).toEqual(['/apis/core/v1/tickets?parent', '/apis/core/v1/tickets?parent'])
  await page.getByRole('link', { name: '返回看板' }).click()
  await expect(card).toBeFocused()
  await expect(card).toBeInViewport()
})

test('Issue and Ticket share the resized sidebar and stack it in narrow detail views', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.goto('/console/issue?id=parent')
  const resize = page.getByRole('separator', { name: '调整 Issue 侧栏宽度' })
  await resize.hover()
  const box = (await resize.boundingBox())!
  await page.mouse.down()
  await page.mouse.move(box.x + box.width / 2 - 80, box.y + 30)
  await page.mouse.up()
  await expect(page.getByLabel('Issue 侧栏', { exact: true })).toHaveCSS('width', '360px')
  await page.goto('/console/ticket?id=t-1')
  const ticket = page.getByLabel('Ticket 侧栏', { exact: true })
  await expect(ticket).toHaveCSS('width', '360px')
  const handle = page.getByRole('separator', { name: '调整 Ticket 侧栏宽度' })
  await handle.press('ArrowRight')
  await expect(ticket).toHaveCSS('width', '344px')
  await page.setViewportSize({ width: 900, height: 800 })
  await expect(handle).toBeHidden()
  await expect(ticket).toBeVisible()
  await page.setViewportSize({ width: 1440, height: 900 })
  await expect(ticket).toHaveCSS('width', '344px')
})

test('long Issue details keep the sidebar pinned and scroll long subtasks independently', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 420 })
  const workspace = 'long-project-path/'.repeat(200)
  const title = 'LongTitle'.repeat(100)
  await page.route('**/apis/core/v1/issues/parent', route => route.fulfill({ json: { ...issue, workspace } }))
  await page.route('**/apis/core/v1/tickets?*', route => route.fulfill({ json: {
    items: [{ ...tickets[0], title }, ...tickets.slice(1, 12)],
  } }))
  await page.goto('/console/issue?id=parent')
  const detail = page.getByRole('region', { name: 'Issue 详情', exact: true })
  const sidebar = page.getByLabel('Issue 侧栏', { exact: true })
  const tasks = sidebar.getByRole('region', { name: 'Ticket 子任务' })
  const metrics = sidebar.getByRole('link', { name: '查看 Metrics' })
  await expect(detail.getByLabel('基础信息')).toContainText(workspace)
  const first = tasks.getByRole('link').first()
  await expect(first).toContainText(title)
  await expect(first.locator('[data-status=active]')).toBeInViewport()
  await expect(metrics).not.toBeInViewport()
  const top = () => sidebar.evaluate(node => node.getBoundingClientRect().top)
  const initialTop = await top()
  const feed = detail.getByRole('region', { name: '活动流', exact: true })
  await feed.scrollIntoViewIfNeeded()
  expect(await detail.evaluate(node => node.scrollTop)).toBeGreaterThan(0)
  expect(Math.abs(await top() - initialTop)).toBeLessThan(1)
  const last = tasks.getByRole('link').last()
  await last.scrollIntoViewIfNeeded()
  await expect(last).toBeInViewport()
  expect(await tasks.getByRole('list').evaluate(node => node.scrollTop)).toBeGreaterThan(0)
  await metrics.scrollIntoViewIfNeeded()
  await expect(metrics).toBeInViewport()
  expect(await sidebar.evaluate(node => node.scrollTop)).toBeGreaterThan(0)
  await page.setViewportSize({ width: 390, height: 844 })
  expect(await top()).toBeGreaterThan(await feed.evaluate(node => node.getBoundingClientRect().bottom))
  for (const pane of [detail, sidebar, tasks.getByRole('list')]) {
    expect(await pane.evaluate(node => node.scrollWidth - node.clientWidth)).toBe(0)
  }
})

test('Ticket compares progress and activity at display precision and falls back to creation time', async ({ page }) => {
  const overview = page.getByRole('region', { name: '基础信息' })
  const progress = { event_id: 'reply', kind: 'ticket_reply', sender: { kind: 'ticket' }, recipient: { kind: 'issue' },
    createdAt: '2026-01-01T08:00:59+08:00' }
  await page.route('**/apis/core/v1/internal-events?*', route => route.fulfill({ json: { items: [progress] } }))
  await page.goto('/console/ticket?id=t-1')
  await expect(overview.getByText('Ticket 回复')).toBeVisible()
  await expect(overview.locator('time')).toHaveAttribute('datetime', issue.createdAt)

  const updatedAt = '2026-01-01T00:01:00Z'
  await page.route('**/apis/core/v1/tickets/t-1?*', route => route.fulfill({ json: {
    ...tickets[0], updatedAt, statusContent: { type: 'markdown', data: { text: 'Review complete' } },
  } }))
  await page.getByRole('button', { name: '刷新', exact: true }).click()
  await expect(overview.getByLabel('状态说明')).toHaveText('Review complete')
  await expect(overview.locator('time')).toHaveCount(2)
  await expect(overview.locator('dd time')).toHaveAttribute('datetime', updatedAt)
  await expect(overview.locator('time').last()).toHaveAttribute('datetime', progress.createdAt)
  await expect(overview.getByText('最近进展')).toBeVisible()
})

test('unset binding config uses Agent defaults and empty status adds no divider', async ({ page }) => {
  await page.route('**/apis/core/v1/tickets/t-1?*', route => route.fulfill({ json: {
    ...tickets[0], statusContent: { type: 'markdown', data: { text: '   ' } },
    currentSessionBindingId: 'ticket-binding',
  } }))
  await page.route('**/apis/core/v1/session-bindings/ticket-binding', route => route.fulfill({ json: {
    id: 'ticket-binding', state: 'ready', runtimeRef: 'agent', config: {}, configRevision: 1,
  } }))
  await page.setViewportSize({ width: 390, height: 844 })
  await page.goto('/console/ticket?id=t-1')
  const overview = page.getByRole('region', { name: '基础信息' })
  await expect(overview.getByText('agent', { exact: true })).toBeVisible()
  await expect(overview.getByText('Agent 默认', { exact: true })).toHaveCount(2)
  await expect(overview.locator('.object-summary')).toHaveCount(0)
})

test('Ticket pins the current binding once and loads earlier Sessions independently of events', async ({ page }) => {
  const current = { id: 'now', name: 'Build 3', state: 'ready', createdAt: issue.createdAt }
  const previous = { id: 'previous', name: 'Build 2', state: 'dormant', createdAt: issue.createdAt }
  const first = { id: 'first', name: 'Build 1', state: 'revoked', createdAt: issue.createdAt }
  await page.route('**/apis/core/v1/tickets/t-1?*', route => route.fulfill({ json: {
    ...tickets[0], currentSessionBindingId: current.id, ticketSession: { sessionBindingId: current.id, state: 'running' },
  } }))
  await page.route('**/apis/core/v1/session-bindings?*', route => {
    const cursor = new URL(route.request().url()).searchParams.get('cursor')
    return route.fulfill({ json: cursor === 'older' ? { items: [current, first] } : { items: [previous], nextCursor: 'older' } })
  })
  await page.goto('/console/ticket?id=t-1')
  const flow = page.getByRole('region', { name: 'Ticket 进展流程' })
  const links = flow.getByRole('link', { name: /会话/ })
  await expect(links).toHaveCount(2)
  await expect(page.getByRole('region', { name: '执行会话' })).toHaveCount(0)
  await expect(page.getByRole('link', { name: '打开 Session' })).toHaveAttribute('href', /sessions\?id=now/)
  await expect(links.first()).toHaveAttribute('href', /view=session-bindings&id=now&mode=records/)
  await flow.getByRole('button', { name: '再看更多流程' }).click()
  await expect(links).toHaveText([/当前会话/, /历史会话/, /历史会话/])
  await expect(links.nth(1)).toHaveAttribute('href', /view=session-bindings&id=previous&mode=records/)
  await expect(links.last()).toHaveAttribute('href', /view=session-bindings&id=first&mode=records/)
  await expect(flow.getByRole('button', { name: '再看更多流程' })).toHaveCount(0)
  await expect(page.getByRole('heading', { name: '进展记录' })).toHaveCount(0)
})

for (const [name, path] of [['Issue', '/console/issue?id=parent'], ['Ticket', '/console/ticket?id=t-1']]) {
  test(`${name} aligns long overview fields and keeps keyboard actions together on narrow screens`, async ({ page }) => {
    const view = name.toLowerCase()
    const id = view.repeat(28)
    const workspace = 'project'.repeat(26)
    const record = {
      ...issue, id, workspace, title: 'LongTitle'.repeat(15),
      statusContent: { type: 'markdown', data: { text: 'Status update' } },
      ...name === 'Issue' ? { summary: { type: 'markdown', data: { text: 'Summary' } } }
        : { issueId: issue.id, currentSessionBindingId: 'ticket-binding' },
    }
    await page.route('**/apis/core/v1/session-bindings/ticket-binding', route => route.fulfill({ json: {
      id: 'ticket-binding', state: 'ready', runtimeRef: 'agent',
      config: { model: 'model'.repeat(36), effort: 'medium' }, configRevision: 1,
    } }))
    await page.route(url => url.pathname === `/apis/core/v1/${view}s/${id}`, route => route.fulfill({ json: record }))
    await page.route('**/apis/core/v1/issues/*/activity?*', route => route.fulfill({ json: { items: [] } }))
    await page.route('**/apis/core/v1/tickets?*', route => route.fulfill({ json: { items: [] } }))
    await page.setViewportSize({ width: 1440, height: 900 })
    await page.goto('/console/' + view + '?id=' + id)
    const overview = page.getByRole('region', { name: '基础信息' })
    const back = overview.getByRole('link', { name: '返回看板' })
    const copy = overview.getByRole('button', { name: '复制链接' })
    const identity = overview.getByText(id, { exact: true })
    await expect(overview.getByLabel('状态说明')).toContainText('Status update')
    if (name === 'Issue') await expect(overview.getByLabel('当前摘要')).toHaveText('Summary')
    if (name === 'Ticket') await expect(overview.getByLabel('执行配置')).toBeVisible()
    const positions = () => overview.locator('dd').evaluateAll(nodes => nodes.map(node => {
      const { x, y } = node.getBoundingClientRect()
      return { x, y }
    }))
    const [project, activity, runtime, model, effort] = await positions()
    expect(project.y).toBe(activity.y)
    expect(project.x).toBeLessThan(activity.x)
    if (name === 'Ticket') {
      expect(runtime.y).toBe(model.y)
      expect(runtime.y).toBeGreaterThan(project.y)
      expect(effort.y).toBeGreaterThan(model.y)
      expect([runtime.x, model.x, effort.x]).toEqual([project.x, activity.x, project.x])
    }
    await back.press('Tab')
    await expect(copy).toBeFocused()
    for (const width of [390, 320]) {
      await page.setViewportSize({ width, height: 844 })
      await back.press('Tab')
      await expect(overview.getByRole('link', { name: /会话与/ })).toBeFocused()
      await page.keyboard.press('Tab')
      await expect(copy).toBeFocused()
      const action = await copy.boundingBox()
      const list = await back.boundingBox()
      expect(Math.abs(action!.y + action!.height / 2 - list!.y - list!.height / 2)).toBeLessThan(1)
      expect((await identity.boundingBox())!.y).toBeGreaterThanOrEqual(action!.y + action!.height)
      const fields = await positions()
      expect(new Set(fields.map(field => field.x)).size).toBe(1)
      expect(await overview.evaluate(node => node.scrollWidth - node.clientWidth)).toBe(0)
    }
  })

  test(`${name} keeps metadata in the overview and a single Session action first`, async ({ page }) => {
    const workspace = 'release/project'
    const trace = { phase: 'creation', traceId: 'a'.repeat(32) }
    await page.route('**/apis/core/v1/issues/parent', route => route.fulfill({ json: {
      ...issue, workspace, sessionBindingId: 'issue-binding',
      pullRequests: [{ id: 'pr-1', canonicalUrl: 'https://github.com/example/project/pull/42' }],
    } }))
    await page.route('**/apis/core/v1/session-bindings/issue-binding?trace=true', route => route.fulfill({ json: {
      id: 'issue-binding', createdAt: issue.createdAt, traceAssociations: [trace],
    } }))
    await page.route('**/apis/core/v1/tickets/t-1?*', route => route.fulfill({ json: {
      ...tickets[0], currentSessionBindingId: 'ticket-binding', traceAssociations: [trace],
    } }))
    await page.route('**/apis/core/v1/session-bindings/ticket-binding', route => route.fulfill({ json: {
      id: 'ticket-binding', state: 'ready', runtimeRef: 'agent',
      config: { model: 'ticket-model'.repeat(30), effort: 'high' }, configRevision: 1,
    } }))
    await page.setViewportSize({ width: 1440, height: 900 })
    await page.goto(path)
    const detail = page.getByRole('region', { name: name + ' 详情', exact: true })
    const sidebar = page.getByLabel(name + ' 侧栏', { exact: true })
    const overview = page.getByRole('region', { name: '基础信息' })
    const cards = sidebar.locator(':scope > *')
    const isIssue = name === 'Issue'
    const open = sidebar.getByRole('link', { name: '打开 Session', exact: true })
    const checkCards = async () => {
      await expect(overview).toContainText(workspace)
      await expect(overview.getByText('最近活动')).toBeVisible()
      await expect(sidebar).toHaveCSS('background-color', 'rgba(0, 0, 0, 0)')
      await expect(sidebar).toHaveCSS('border-width', '0px')
      await expect(cards).toHaveCount(3)
      await expect(sidebar.getByRole('heading', { level: 2 })).toHaveText([isIssue ? 'Ticket 子任务' : '父 Issue', '关联资源'])
      const gaps = await cards.evaluateAll(nodes => nodes.slice(1).map((node, i) =>
        node.getBoundingClientRect().top - nodes[i].getBoundingClientRect().bottom))
      expect(gaps).toEqual([16, 16])
      for (const card of await cards.all()) {
        await expect(card).toHaveCSS('border-radius', '12px')
        await expect(card).not.toHaveCSS('background-color', 'rgba(0, 0, 0, 0)')
      }
      await expect(cards.first().locator(':scope > *')).toHaveCount(1)
      await expect(cards.first()).toHaveText('打开 Session')
      const source = new URL(page.url())
      await expect(open).toHaveAttribute('href', '/console/sessions?' + new URLSearchParams({
        id: isIssue ? 'issue-binding' : 'ticket-binding', issueId: 'parent', ...(!isIssue && { ticketId: 't-1' }),
        group: 'issue', returnTo: source.pathname + source.search,
      }))
      expect(await open.evaluate(node => node.offsetWidth / node.parentElement!.clientWidth)).toBeGreaterThan(0.85)
      const metrics = cards.last().getByRole('link', { name: '查看 Metrics' })
      const traceLink = cards.last().getByRole('link', { name: /查看 Trace/ })
      await expect(metrics).toBeVisible()
      await expect(traceLink).toHaveText('Trace')
      await expect(traceLink).toHaveAttribute('href', '/console/trace?' + new URLSearchParams({
        id: trace.traceId, at: issue.createdAt, issueId: 'parent', ...(!isIssue && { ticketId: 't-1' }),
        returnTo: source.pathname + source.search,
      }))
      if (isIssue) {
        await expectSubtasks(cards.nth(1), tickets.length)
        await cards.last().locator('summary').click()
        await expect(cards.last().getByRole('link', { name: 'example/project #42' })).toBeVisible()
      } else {
        await expect(overview.getByRole('region', { name: '执行配置' })).toContainText('ticket-model')
        const parentCard = sidebar.getByRole('region', { name: '父 Issue' })
        await expect(parentCard).toHaveCount(1)
        await expect(parentCard.getByRole('link', { name: 'Release parent 进行中', exact: true })).toHaveAttribute('href', '/console/issue?id=parent')
      }
      const rows = cards.last().locator('a, summary')
      await expect(rows).toHaveCount(isIssue ? 5 : 3)
      const layouts = await rows.evaluateAll(nodes => nodes.map(node => ({
        left: node.getBoundingClientRect().left, width: node.clientWidth, height: node.clientHeight,
        icons: Array.from(node.querySelectorAll('svg'), icon => icon.getBoundingClientRect().left),
        font: getComputedStyle(node).font, color: getComputedStyle(node).color,
      })))
      expect(layouts[0].height).toBe(35)
      expect(layouts[0].icons).toHaveLength(2)
      for (const row of layouts) expect(row).toEqual(layouts[0])
      expect(await overview.evaluate(node => node.scrollWidth - node.clientWidth)).toBe(0)
    }
    await checkCards()
    await expect(detail).not.toBeFocused()
    await page.setViewportSize({ width: 390, height: 844 })
    await detail.getByRole('link', { name: isIssue ? '会话与子任务' : '会话与资源' }).click()
    await expect(page.getByRole('link', { name: '返回 ' + name + ' 详情' })).toBeVisible()
    await checkCards()
    await expect(open).toBeInViewport()
    await page.getByRole('link', { name: '返回 ' + name + ' 详情' }).click()
    await page.reload()
    await expect(sidebar).toBeVisible()
    await expect(detail).not.toBeFocused()
  })

  test(`${name} disables the Session action without a current binding`, async ({ page }) => {
    await page.route('**/apis/core/v1/session-bindings?*', route => route.fulfill({ json: {
      items: [{ id: 'old', state: 'dormant', createdAt: issue.createdAt }],
    } }))
    await page.goto(path)
    await expect(page.getByRole('button', { name: '打开 Session' })).toBeDisabled()
    await expect(page.getByLabel(name + ' 侧栏').getByRole('link', { name: /查看 Trace/ })).toHaveCount(0)
    if (name === 'Ticket') await expect(page.getByRole('link', { name: /历史会话/ })).toBeVisible()
    await expect(page.locator('a[href*="/console/sessions?"]')).toHaveCount(0)
  })
}

test('the parent Issue fits one row and opens by keyboard in narrow Ticket properties', async ({ page }) => {
  const title = 'Long parent Issue title '.repeat(16).trim()
  await page.route('**/apis/core/v1/issues/parent', route => route.fulfill({ json: { ...issue, title } }))
  await page.route('**/apis/core/v1/tickets/t-1?*', route => route.fulfill({ json: {
    ...tickets[0], currentSessionBindingId: 'ticket-binding',
  } }))
  await page.setViewportSize({ width: 320, height: 844 })
  await page.goto('/console/ticket?id=t-1')
  await page.getByRole('link', { name: '会话与资源' }).click()
  const sidebar = page.getByLabel('Ticket 侧栏', { exact: true })
  const parent = sidebar.getByRole('region', { name: '父 Issue' }).getByRole('link')
  const parentTitle = parent.getByText(title, { exact: true })
  const parentId = parent.getByText(issue.id, { exact: true })
  const status = parent.getByText('进行中', { exact: true })
  await expect(parentTitle).toHaveCSS('text-overflow', 'ellipsis')
  expect(await parentTitle.evaluate(node => node.scrollWidth)).toBeGreaterThan(await parentTitle.evaluate(node => node.clientWidth))
  const positions = await Promise.all([parentTitle, parentId, status].map(item => item.evaluate(node => {
    const { top, height } = node.getBoundingClientRect()
    return top + height / 2
  })))
  expect(Math.max(...positions) - Math.min(...positions)).toBeLessThan(3)
  await expect(sidebar.getByRole('link', { name: /查看 Trace/ })).toHaveCount(0)
  await sidebar.getByRole('link', { name: '打开 Session' }).press('Tab')
  await expect(parent).toBeFocused()
  await expect(parent).toHaveCSS('outline-style', 'solid')
  await parent.press('Enter')
  await expect(page).toHaveURL('/console/issue?id=parent')
  await expect(page.getByRole('heading', { name: title })).toBeVisible()
})

test('Ticket without a parent Issue still shows the related resource links', async ({ page }) => {
  await page.route('**/apis/core/v1/tickets/t-1?*', route => route.fulfill({ json: { ...tickets[0], issueId: '' } }))
  await page.goto('/console/ticket?id=t-1')
  const sidebar = page.getByLabel('Ticket 侧栏', { exact: true })
  await expect(sidebar.getByRole('link', { name: '查看完整记录' })).toBeVisible()
  await expect(sidebar.getByRole('link', { name: '查看 Metrics' })).toBeVisible()
  await expect(sidebar.getByRole('region', { name: '父 Issue' })).toHaveCount(0)
})

test('Ticket keeps the parent Issue link and notice when the parent lookup fails', async ({ page }) => {
  await page.route('**/apis/core/v1/issues/parent', route => route.fulfill({ status: 503 }))
  await page.goto('/console/ticket?id=t-1')
  await expect(page.getByRole('alert')).toContainText('父 Issue ·')
  const parent = page.getByRole('region', { name: '父 Issue' }).getByRole('link')
  await expect(parent).toContainText('parent')
  await expect(parent).toHaveAttribute('href', '/console/issue?id=parent')
})

for (const theme of ['b', 'c']) {
  for (const width of [1440, 390]) {
    test(`Trace ID copy after keyboard focus at ${width}px in theme ${theme}`, async ({ page, context }) => {
      await page.setViewportSize({ width, height: 844 })
      await page.addInitScript(value => localStorage.setItem('superagent-web-theme', value), theme)
      await context.grantPermissions(['clipboard-read', 'clipboard-write'])
      const traceId = '0123456789abcdef0123456789abcdef'
      await page.route('**/issues/parent/activity?*', route => route.fulfill({ json: { items: [{
        id: 'activity', kind: 'ticket_reply', at: issue.createdAt, sender_kind: 'ticket',
        traceAssociations: [{ traceId, phase: 'dispatch' }],
      }] } }))
      await page.goto('/console/issue?id=parent')
      const feed = page.getByRole('region', { name: '活动流', exact: true })
      const summary = feed.locator('summary').first()
      await summary.click()
      await summary.press('Tab')
      const link = feed.getByRole('link', { name: '查看 Trace ' + traceId })
      await expect(link).toBeFocused()
      const copy = feed.getByRole('button', { name: '复制 Trace ID' })
      await expect(link).toHaveText(traceId)
      await expect(link).toBeInViewport({ ratio: 1 })
      expect(await link.evaluate(el => el.scrollWidth <= el.clientWidth)).toBe(true)

      async function expectCopied() {
        await expect(feed.getByRole('button', { name: '已复制' })).toBeVisible()
        expect(await page.evaluate(() => navigator.clipboard.readText())).toBe(traceId)
      }

      await copy.click()
      await expectCopied()
      await page.keyboard.press('Shift+Tab')
      await expect(link).toBeFocused()
      await page.keyboard.press('Tab')
      await expect(copy).toBeFocused()
      await page.keyboard.press('Enter')
      await expectCopied()

      await summary.focus()
      await expect(link).toHaveText('012345…cdef')
      await copy.click()
      await expectCopied()
    })
  }
}
