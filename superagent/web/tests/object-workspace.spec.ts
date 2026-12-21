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

test('property links fall back to the filtered object detail for external destinations', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 })
  for (const path of ['/console/issue?id=parent&filter=ticket', '/console/ticket?id=t-1&issueId=parent']) {
    await page.goto(path + '&panel=properties&returnTo=' + encodeURIComponent('https://example.org' + path))
    await expect(page.getByRole('link', { name: /返回 (Issue|Ticket) 详情/ })).toHaveAttribute('href', path)
  }
})

test('Issue subtasks distinguish a partial page from the total and survive a properties round trip', async ({ page }) => {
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
    const before = await position()
    expect(before).toBeGreaterThan(0)
    await last.click()
    await expect(page.getByRole('heading', { name: 'Task 51' })).toBeVisible()
    await expect(page.getByRole('region', { name: 'Ticket 进展流程' })).toBeVisible()
    if (width === 390) {
      await expect(page.getByRole('region', { name: 'Ticket 详情' })).toBeFocused()
      await page.getByRole('link', { name: '返回 Ticket 列表' }).click()
    } else {
      await expect(last).toBeInViewport()
      await page.goBack()
    }
    await expect(page).toHaveURL(listURL)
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
