import { expect, test } from '@playwright/test'

const issue = { id: 'parent', title: 'Release', status: 'active', createdAt: '2026-01-01T00:00:00Z' }
const tickets = Array.from({ length: 51 }, (_, index) => ({
  id: 't-' + (index + 1), title: 'Task ' + (index + 1), issueId: issue.id, status: 'active', createdAt: issue.createdAt,
}))

test.beforeEach(async ({ page }) => {
  await page.route('**/apis/core/v1/issues?*', route => route.fulfill({ json: { items: [issue] } }))
  await page.route('**/apis/core/v1/issues/parent', route => route.fulfill({ json: issue }))
  await page.route('**/apis/core/v1/issues/parent/activity?*', route => route.fulfill({ json: { items: [] } }))
  await page.route('**/apis/core/v1/tickets?*', route => {
    const query = new URL(route.request().url()).searchParams
    expect(query.get('issueId')).toBe(issue.id)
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

test('Issue subtasks distinguish a partial page from the total and survive a properties round trip', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 })
  await page.goto('/console/issue?id=parent&filter=ticket')
  const detailURL = page.url()
  const subtasks = page.getByRole('region', { name: 'Ticket 子任务' })
  await expect(subtasks.locator('header span')).toHaveText('已加载 50')
  const more = subtasks.getByRole('button', { name: '加载更多子任务' })
  await more.click()
  await expect(subtasks.locator('header span')).toHaveText('51')
  await expect(more).toHaveCount(0)
  await page.getByRole('link', { name: '会话与子任务' }).click()
  await expect(page.getByLabel('基础信息').getByText('最近活动')).toBeVisible()
  await expect(subtasks.getByRole('link')).toHaveCount(51)
  await expect(subtasks.getByRole('link').first()).toBeInViewport()
  await page.getByRole('link', { name: '返回 Issue 详情' }).click()
  await expect(page).toHaveURL(detailURL)
  await expect(subtasks.getByRole('link')).toHaveCount(51)
  await expect(subtasks.getByRole('link', { name: /Task 51/ })).toHaveAttribute('href', '/console/ticket?id=t-51&issueId=parent')
})

for (const width of [1440, 390]) {
  test(`scoped Ticket list retains the last page and reading position at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 844 })
    await page.goto('/console/ticket?issueId=parent')
    const listURL = page.url()
    const list = page.getByLabel('最近的 Ticket')
    await list.getByRole('button', { name: '加载更多' }).click()
    const last = list.getByRole('link', { name: /Task 51/ })
    await last.scrollIntoViewIfNeeded()
    const position = () => list.locator('.object-scroll').evaluate(node => node.scrollTop)
    await last.focus()
    const before = await position()
    expect(before).toBeGreaterThan(0)
    await page.keyboard.press('Enter')
    await expect(page.getByRole('heading', { name: 'Task 51' })).toBeVisible()
    await expect(page.getByRole('region', { name: 'Ticket 进展流程' })).toBeVisible()
    await expect(page.getByRole('region', { name: 'Ticket 详情' })).toBeFocused()
    await expect(list).toHaveCount(0)
    await page.keyboard.press('Tab')
    const back = page.getByRole('link', { name: '返回 Ticket 列表' })
    await expect(back).toBeFocused()
    await expect(back).toHaveCSS('outline-style', 'solid')
    if (width === 390) await page.keyboard.press('Enter')
    else await page.goBack()
    await expect(page).toHaveURL(listURL)
    await expect(last).toBeFocused()
    await expect.poll(position).toBe(before)
    await expect(list.getByRole('link', { name: '清除 Issue 筛选' })).toHaveAttribute('href', '/console/ticket')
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
  const sessions = page.getByRole('region', { name: '执行会话' })
  const links = sessions.getByRole('link')
  await expect(links).toHaveCount(2)
  await expect(links.first()).toContainText('运行中')
  await expect(links.first()).toHaveAttribute('href', /view=session-bindings&id=now&mode=records/)
  await sessions.getByRole('button', { name: '加载更早会话' }).click()
  await expect(links).toHaveText([/当前会话.*Build 3/, /历史会话.*Build 2/, /历史会话.*Build 1/])
  await expect(links.last()).toHaveAttribute('href', /view=session-bindings&id=first&mode=records/)
  await expect(sessions.getByRole('button')).toHaveCount(0)
  await expect(page.getByRole('heading', { name: '进展记录' })).toHaveCount(0)
})

for (const [name, path] of [['Issue', '/console/issue?id=parent'], ['Ticket', '/console/ticket?id=t-1']]) {
  test(`${name} keeps metadata in the overview and a single Session action first`, async ({ page }) => {
    const workspace = 'release/project'
    const trace = { phase: 'creation', traceId: 'a'.repeat(32) }
    await page.route('**/apis/core/v1/issues/parent', route => route.fulfill({ json: {
      ...issue, workspace, sessionBindingId: 'issue-binding',
    } }))
    await page.route('**/apis/core/v1/tickets/t-1?*', route => route.fulfill({ json: {
      ...tickets[0], currentSessionBindingId: 'ticket-binding', traceAssociations: [trace],
      executionProfile: { runtimeRef: 'agent', model: 'ticket-model'.repeat(30), effort: 'high' },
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
      await expect(cards).toHaveCount(isIssue ? 3 : 2)
      await expect(sidebar.getByRole('heading', { level: 2 })).toHaveText(isIssue ? ['Ticket 子任务', '关联资源'] : ['关联资源'])
      const gaps = await cards.evaluateAll(nodes => nodes.slice(1).map((node, i) =>
        node.getBoundingClientRect().top - nodes[i].getBoundingClientRect().bottom))
      expect(gaps).toEqual(isIssue ? [16, 16] : [16])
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
      await expect(cards.last().getByRole('link', { name: '查看 Metrics' })).toBeVisible()
      if (isIssue) {
        await expect(cards.nth(1).getByRole('listitem')).toHaveCount(50)
        await expect(sidebar.getByRole('link', { name: /查看 Trace/ })).toHaveCount(0)
      } else {
        await expect(overview.getByRole('region', { name: '执行配置' })).toContainText('ticket-model')
        await expect(cards.last().getByRole('link', { name: /查看 Trace/ })).toHaveAttribute('href', /trace\?id=a{32}/)
      }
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
    if (name === 'Ticket') await expect(page.getByRole('link', { name: /查看历史会话/ })).toBeVisible()
    await expect(page.locator('a[href*="/console/sessions?"]')).toHaveCount(0)
  })
}
