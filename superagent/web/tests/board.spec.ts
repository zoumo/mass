import { expect, test } from '@playwright/test'

const createdAt = '2026-12-01T12:00:00Z'
const issue = { id: 'i-1', title: 'Check the release', status: 'blocked', createdAt }
const ticket = { id: 't-1', title: 'Build the app', status: 'completed', issueId: issue.id, createdAt }

test('the board can refresh and resume polling after a paused Sessions visit and a failed read', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 })
  await page.clock.install()
  let reads = 0
  await page.route('**/apis/core/v1/session-bindings?*', route => route.fulfill({ json: { items: [] } }))
  await page.route('**/apis/core/v1/issues?*', route => {
    reads++
    if (reads === 1) return route.fulfill({ status: 503 })
    return route.fulfill({ json: { items: [{ ...issue, title: reads === 2 ? 'Manual refresh' : 'Polling resumed' }] } })
  })
  await page.route('**/apis/core/v1/tickets?*', route => route.fulfill({ json: { items: [] } }))
  await page.goto('/console/sessions')
  await expect(page.getByLabel('Session 列表', { exact: true })).toBeVisible()
  const rail = page.getByLabel('主导航')
  await rail.getByRole('button', { name: '暂停自动刷新' }).click()
  await rail.getByRole('link', { name: '看板', exact: true }).click()
  const board = page.getByLabel('Issue 与 Ticket 看板')
  await expect(page.getByRole('alert')).toContainText('503')
  await page.clock.fastForward(11000)
  expect(reads).toBe(1)
  await expect(rail.getByText('已暂停')).toBeInViewport()
  await rail.getByRole('button', { name: '刷新', exact: true }).click()
  await expect(board.getByText('Manual refresh')).toBeVisible()
  await expect(page.getByRole('alert')).toHaveCount(0)
  await expect(board.getByRole('region')).toHaveCount(4)
  await expect(page.getByRole('main').getByRole('button')).toHaveCount(0)
  await rail.getByRole('button', { name: '恢复自动刷新' }).click()
  await expect(rail.getByText('已暂停')).toHaveCount(0)
  await page.clock.fastForward(5000)
  await expect(board.getByText('Polling resumed')).toBeVisible()
})

test('the board keeps four fixed lanes and scrolls long lists independently', async ({ page }) => {
  await page.setViewportSize({ width: 1100, height: 900 })
  const issues = Array.from({ length: 12 }, (_, i) => ({ ...issue, id: 'i-' + (i + 1) }))
  const tickets = Array.from({ length: 12 }, (_, i) => ({ ...ticket, id: 't-' + (i + 1) }))
  await page.route('**/apis/core/v1/issues?*', route => route.fulfill({ json: { items: issues } }))
  await page.route('**/apis/core/v1/tickets?*', route => route.fulfill({ json: { items: tickets } }))
  await page.goto('/console/')

  const board = page.getByLabel('Issue 与 Ticket 看板')
  const lanes = board.getByRole('region')
  await expect(lanes.getByRole('heading')).toHaveText(['进行中', '已阻塞', '已完成', '已取消'])
  await expect(lanes.locator('header')).toHaveText(['进行中0', '已阻塞12', '已完成12', '已取消0'])
  await expect(lanes.first()).toHaveText('进行中0')
  await expect(lanes.last()).toHaveText('已取消0')
  expect(await lanes.evaluateAll(nodes => nodes.map(node => node.clientWidth))).toEqual([300, 300, 300, 300])
  await expect(board).toHaveCSS('column-gap', '14px')
  await expect(board).toHaveJSProperty('scrollLeft', 0)
  const blocked = lanes.nth(1)
  const completed = lanes.nth(2)
  const firstIssue = blocked.getByRole('link').first()
  const firstTicket = completed.getByRole('link').first()
  await expect(firstIssue).toHaveAttribute('href', '/console/issue?id=i-1')
  await expect(firstIssue).toContainText('12/12')
  await expect(firstTicket).toHaveAttribute('href', '/console/ticket?id=t-1')
  await expect(firstTicket).toContainText('属于 ' + issue.title)

  await firstIssue.hover()
  await page.mouse.wheel(0, 600)
  await expect(firstIssue).not.toBeInViewport()
  await expect(firstTicket).toBeInViewport({ ratio: 1 })
  await firstTicket.hover()
  await page.mouse.wheel(0, 600)
  await expect(firstTicket).not.toBeInViewport()
  await expect(firstIssue).not.toBeInViewport()
  for (const lane of [blocked, completed]) {
    await expect(lane.getByRole('heading')).toBeInViewport({ ratio: 1 })
  }
  expect(await page.evaluate(() => window.scrollY)).toBe(0)
})

test('returning after a board load failure restores the selected card and both scrolled lanes', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 300 })
  const issues = Array.from({ length: 12 }, (_, i) => ({ ...issue, id: 'i-' + i }))
  const tickets = Array.from({ length: 12 }, (_, i) => ({ ...ticket, id: 't-' + i }))
  await page.route('**/apis/core/v1/issues?*', route => route.fulfill({ json: { items: issues } }))
  await page.route('**/apis/core/v1/tickets?*', route => route.fulfill({ json: { items: tickets } }))
  await page.route('**/apis/core/v1/tickets/t-11?*', route => route.fulfill({ status: 503 }))
  await page.goto('/console/board?filter=all')
  await page.getByRole('button', { name: '暂停自动刷新' }).click()
  const board = page.getByLabel('Issue 与 Ticket 看板')
  const card = board.locator('a[href="/console/ticket?id=t-11"]')
  const blocked = board.getByRole('region', { name: '已阻塞' })
  await expect(blocked.getByRole('link')).toHaveCount(12)
  await blocked.locator('.lane-items').evaluate(node => node.scrollTop = 300)
  await card.scrollIntoViewIfNeeded()
  const offsets = () => board.evaluate(node => [
    node.scrollLeft, ...Array.from(node.querySelectorAll('.lane-items'), lane => lane.scrollTop),
    node.closest('.board-viewport')!.scrollTop,
  ])
  const before = await offsets()
  expect(before[0]).toBeGreaterThan(0)
  expect(before[2]).toBe(300)
  expect(before[3]).toBeGreaterThan(0)
  expect(before.at(-1)).toBeGreaterThan(0)
  await card.click()
  await expect(page.getByRole('alert')).toContainText('503')
  await page.route('**/apis/core/v1/tickets?*', route => route.fulfill({ status: 503 }), { times: 1 })
  await page.getByRole('link', { name: '返回看板' }).click()
  await expect(board).toBeVisible()
  await expect(page.getByRole('alert')).toContainText('503')
  await page.getByRole('button', { name: '刷新', exact: true }).click()
  await expect(card).toBeFocused()
  await expect(card).toBeInViewport()
  expect(await offsets()).toEqual(before)
})

test('the narrow board waits for both collections, then preserves horizontal position on refresh', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 })
  await page.clock.install()
  const releaseIssues = Promise.withResolvers<void>()
  let title = issue.title
  await page.route('**/apis/core/v1/issues?*', async route => {
    await releaseIssues.promise
    await route.fulfill({ json: { items: [{ ...issue, title }] } })
  })
  await page.route('**/apis/core/v1/tickets?*', route => route.fulfill({ json: { items: [ticket] } }))
  await page.goto('/console/')
  const board = page.getByLabel('Issue 与 Ticket 看板')
  const blocked = board.getByRole('region', { name: '已阻塞' })
  try {
    await expect(board.getByText(ticket.title)).toBeAttached()
    await expect(board).toHaveJSProperty('scrollLeft', 0)
  } finally {
    releaseIssues.resolve()
  }
  await expect(blocked.getByText(issue.title)).toBeVisible()
  await expect(blocked).toHaveCSS('width', '280px')
  await expect(blocked).toBeInViewport({ ratio: 1 })
  await board.evaluate(element => element.scrollLeft = 0)
  title = 'Updated after polling'
  await page.clock.fastForward(5000)
  await expect(blocked.getByText(title)).toBeAttached()
  await expect(board).toHaveJSProperty('scrollLeft', 0)
})

test('the board follows both cursors before positioning and keeps complete snapshots through failures', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 })
  await page.clock.install()
  const issues = Array.from({ length: 100 }, (_, i) => ({ ...issue, id: 'old-' + i, status: 'canceled' }))
  const tickets = Array.from({ length: 100 }, (_, i) => ({ ...ticket, id: 'done-' + i }))
  let fail = false
  let title = issue.title
  const issueCursors: (string | null)[] = []
  const ticketCursors: (string | null)[] = []
  await page.route('**/apis/core/v1/issues?*', route => {
    const cursor = new URL(route.request().url()).searchParams.get('cursor')
    issueCursors.push(cursor)
    if (!cursor) return route.fulfill({ json: { items: issues, nextCursor: 'issue+page/2' } })
    if (fail) return route.fulfill({ status: 503 })
    return route.fulfill({ json: { items: [{ ...issue, status: 'active', title }] } })
  })
  await page.route('**/apis/core/v1/tickets?*', route => {
    const cursor = new URL(route.request().url()).searchParams.get('cursor')
    ticketCursors.push(cursor)
    if (!cursor) return route.fulfill({ json: { items: tickets, nextCursor: 'ticket/2' } })
    if (fail) return route.fulfill({ status: 503 })
    return route.fulfill({ json: { items: [{ ...ticket, status: 'blocked' }] } })
  })
  await page.goto('/console/')
  const board = page.getByLabel('Issue 与 Ticket 看板')
  const lanes = board.getByRole('region')
  const counts = ['进行中1', '已阻塞1', '已完成100', '已取消100']
  await expect(lanes.locator('header')).toHaveText(counts)
  await expect(lanes.first()).toBeInViewport({ ratio: 1 })
  await expect(lanes.first().getByRole('link')).toContainText('100/101')
  await expect(lanes.nth(1).getByRole('link')).toContainText('属于 ' + title)
  const list = lanes.nth(2).locator('.lane-items')
  await board.evaluate(element => element.scrollLeft = 588)
  await list.evaluate(element => element.scrollTop = 420)

  fail = true
  await page.clock.fastForward(5000)
  const alert = page.getByRole('alert')
  await expect(alert).toContainText('Issue')
  await expect(alert).toContainText('Ticket')
  await expect(lanes.locator('header')).toHaveText(counts)
  await expect(lanes.first().getByRole('link')).toContainText('100/101')
  await expect(board).toHaveJSProperty('scrollLeft', 588)
  await expect(list).toHaveJSProperty('scrollTop', 420)

  fail = false
  title = 'Recovered release'
  await page.clock.fastForward(5000)
  await expect(alert).toHaveCount(0)
  await expect(lanes.nth(1).getByRole('link')).toContainText('属于 ' + title)
  await expect(lanes.locator('header')).toHaveText(counts)
  await expect(board).toHaveJSProperty('scrollLeft', 588)
  await expect(list).toHaveJSProperty('scrollTop', 420)
  expect(issueCursors).toEqual([null, 'issue+page/2', null, 'issue+page/2', null, 'issue+page/2'])
  expect(ticketCursors).toEqual([null, 'ticket/2', null, 'ticket/2', null, 'ticket/2'])
})

test('a failed collection and a repeated cursor report incomplete data until the next successful poll', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 })
  await page.clock.install()
  let phase = 'both-failed'
  let requests = 0
  await page.route('**/apis/core/v1/issues?*', route => {
    requests++
    if (phase === 'both-failed' || phase === 'issue-failed') return route.fulfill({ status: 503 })
    const nextCursor = phase === 'cycle' ? 'same' : undefined
    return route.fulfill({ json: { items: [issue], nextCursor } })
  })
  await page.route('**/apis/core/v1/tickets?*', route => phase === 'both-failed'
    ? route.fulfill({ status: 503 })
    : route.fulfill({ json: { items: [ticket] } }))
  await page.goto('/console/')
  const alert = page.getByRole('alert')
  await expect(alert).toContainText('Issue')
  await expect(alert).toContainText('Ticket')
  const headers = page.getByLabel('Issue 与 Ticket 看板').locator('header')
  await expect(headers).toHaveText(['进行中—', '已阻塞—', '已完成—', '已取消—'])
  expect(requests).toBe(1)

  phase = 'issue-failed'
  await page.clock.fastForward(5000)
  await expect(page.getByText(ticket.title)).toBeAttached()
  await expect(alert).toContainText('Issue')
  await expect(alert).not.toContainText('Ticket')
  expect(requests).toBe(2)

  phase = 'cycle'
  await page.clock.fastForward(5000)
  await expect(alert).toContainText('分页')
  expect(requests).toBe(4)
  phase = 'recovered'
  await page.clock.fastForward(5000)
  await expect(alert).toHaveCount(0)
  await expect(page.getByRole('region', { name: '已阻塞' })).toBeInViewport({ ratio: 1 })
  expect(requests).toBe(5)
})
