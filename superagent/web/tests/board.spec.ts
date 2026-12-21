import { expect, test } from '@playwright/test'

const createdAt = '2026-12-01T12:00:00Z'
const issue = { id: 'i-1', title: 'Check the release', status: 'blocked', createdAt }
const ticket = { id: 't-1', title: 'Build the app', status: 'completed', issueId: issue.id, createdAt }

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
