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
  await page.getByRole('link', { name: '查看属性与观测' }).click()
  const properties = page.getByLabel('Issue 属性', { exact: true })
  await expect(properties).toBeVisible()
  await expect(properties.locator('dt')).toHaveText(['状态', '最近活动'])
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
  await page.getByLabel('Ticket 属性', { exact: true }).getByRole('link', { name: 'Release' }).click()
  await expect(subtasks.getByRole('link')).toHaveCount(1)
  expect(lists).toEqual(['/apis/core/v1/tickets?parent', '/apis/core/v1/tickets?parent'])
})

test('long Issue details keep independently scrollable properties in view and stack them on narrow screens', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 600 })
  const workspace = 'long-project-path/'.repeat(100)
  await page.route('**/apis/core/v1/issues/parent', route => route.fulfill({ json: { ...issue, workspace } }))
  await page.goto('/console/issue?id=parent')
  const detail = page.getByRole('region', { name: 'Issue 详情', exact: true })
  const properties = page.getByLabel('Issue 属性', { exact: true })
  const metrics = properties.getByRole('link', { name: '查看 Metrics' })
  await expect(properties).toContainText(workspace)
  await expect(metrics).not.toBeInViewport()
  const top = () => properties.evaluate(node => node.getBoundingClientRect().top)
  const initialTop = await top()
  await detail.getByRole('button', { name: '加载更多子任务' }).scrollIntoViewIfNeeded()
  expect(await detail.evaluate(node => node.scrollTop)).toBeGreaterThan(0)
  // At the end of a scroll, the sticky edge may land on a fractional pixel.
  expect(Math.abs(await top() - initialTop)).toBeLessThan(1)
  await metrics.scrollIntoViewIfNeeded()
  await expect(metrics).toBeInViewport()
  expect(await properties.evaluate(node => node.scrollTop)).toBeGreaterThan(0)

  await page.setViewportSize({ width: 390, height: 844 })
  const feed = detail.getByRole('region', { name: '活动流', exact: true })
  expect(await properties.evaluate(node => node.getBoundingClientRect().top))
    .toBeGreaterThan(await feed.evaluate(node => node.getBoundingClientRect().bottom))
  expect(await detail.evaluate(node => node.scrollWidth - node.clientWidth)).toBe(0)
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
  test(`${name} groups properties, Sessions and resources into three cards on both pages`, async ({ page }) => {
    const trace = { phase: 'delivery', traceId: 'a'.repeat(32) }
    await page.route('**/apis/core/v1/tickets/t-1?*', route => route.fulfill({ json: {
      ...tickets[0], executionProfile: { runtimeRef: 'agent', model: 'ticket-model' }, traceAssociations: [trace],
    } }))
    await page.setViewportSize({ width: 1440, height: 900 })
    await page.goto(path)
    const detail = page.getByRole('region', { name: name + ' 详情', exact: true })
    const group = page.getByLabel(name + ' 属性', { exact: true })
    const cards = group.locator(':scope > *')
    const checkCards = async () => {
      await expect(group).toHaveCSS('background-color', 'rgba(0, 0, 0, 0)')
      await expect(group).toHaveCSS('border-width', '0px')
      await expect(cards).toHaveCount(3)
      await expect(group.getByRole('heading', { level: 2 })).toHaveText(['属性', '会话', '关联资源'])
      const gaps = await cards.evaluateAll(nodes => nodes.slice(1).map((node, i) =>
        node.getBoundingClientRect().top - nodes[i].getBoundingClientRect().bottom))
      expect(gaps).toEqual([16, 16])
      for (const card of await cards.all()) {
        await expect(card).toHaveCSS('border-radius', '12px')
        await expect(card).not.toHaveCSS('background-color', 'rgba(0, 0, 0, 0)')
      }
      await expect(cards.nth(1).getByRole('link', { name: '在 Sessions 中查看' })).toBeVisible()
      await expect(cards.last().getByRole('link', { name: '查看 Metrics' })).toBeVisible()
      if (name === 'Ticket') {
        await expect(cards.first().getByRole('region', { name: '执行配置' })).toContainText('ticket-model')
        await expect(cards.last().getByRole('link', { name: /查看 Trace/ })).toHaveAttribute('href', /trace\?id=a{32}/)
      }
    }
    await checkCards()
    await expect(detail).not.toBeFocused()
    await page.setViewportSize({ width: 390, height: 844 })
    await detail.getByRole('link', { name: '查看属性与观测' }).click()
    await expect(page.getByRole('link', { name: '返回 ' + name + ' 详情' })).toBeVisible()
    await checkCards()
    await page.getByRole('link', { name: '返回 ' + name + ' 详情' }).click()
    await page.reload()
    await expect(group).toBeVisible()
    await expect(detail).not.toBeFocused()
  })
}
