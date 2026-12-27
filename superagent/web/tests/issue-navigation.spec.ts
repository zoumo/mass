import { expect } from '@playwright/test'
import { routingTest as test } from './browser-fixtures'
import { routing } from './endpoints.mjs'

test.use({ baseURL: routing })

const bookmark = '/console/issue-conversation'
const detail = '/console/issue?id=mass-i1'

test('Issue conversation bookmarks open the Issue or board and replace the history entry', async ({ page }) => {
  await page.goto('/console/message')
  await page.goto(bookmark + '?search=archived&id=mass-i1&filter=ticket_reply&event=reply')
  await expect(page).toHaveURL(routing + detail)
  await expect(page.getByRole('heading', { name: 'Observer routing Issue', exact: true })).toBeVisible()
  await expect(page.getByRole('region', { name: '活动流', exact: true })).toBeVisible()
  await page.goBack()
  await expect(page).toHaveURL(routing + '/console/message')

  await page.goto(bookmark + '?search=archived')
  await expect(page).toHaveURL(routing + '/console/board')
  await expect(page.getByLabel('Issue 与 Ticket 看板')).toBeVisible()
  const views = page.getByRole('navigation', { name: '观察视角' })
  await expect(views.getByRole('link', { name: 'Issue 会话', exact: true })).toHaveCount(0)
  await expect(views.getByRole('link', { name: /^(Issue|Ticket)$/ })).toHaveCount(0)
  await expect(views.getByRole('link', { name: '看板' })).toHaveAttribute('aria-current', 'page')
  for (const name of ['Sessions', 'Message', 'Router', 'Trace', 'Metrics', 'Watchdog']) {
    await expect(views.getByRole('link', { name, exact: true })).toHaveAttribute('href', '/console/' + name.toLowerCase())
  }
  await expect(page.getByRole('link', { name: '诊断', exact: true })).toBeVisible()
  await views.getByRole('link', { name: 'Message', exact: true }).click()
  await page.getByRole('link', { name: 'Superagent Web 首页' }).click()
  await expect(page).toHaveURL(routing + '/console/')
  await expect(page.getByRole('heading', { name: '看板', exact: true })).toBeVisible()
})

test('old list entries resolve before rendering and preserve browser history', async ({ page }) => {
  for (const path of ['/console/issue', '/console/ticket?id=', bookmark]) {
    await page.goto(path)
    await expect(page).toHaveURL(routing + '/console/board')
    await expect(page.getByLabel('Issue 与 Ticket 看板')).toBeVisible()
  }

  const scoped = '/console/ticket?issueId=mass-i1'
  await page.goto(scoped)
  await expect(page).toHaveURL(routing + detail)
  await expect(page.getByLabel('Ticket 子任务', { exact: true })).toBeVisible()
  await expect(page.getByRole('link', { name: '所属 Ticket' })).toHaveCount(0)
  await page.goBack()
  await expect(page).toHaveURL(routing + '/console/board')
  await page.goForward()
  await expect(page).toHaveURL(routing + detail)

  await page.goto('/console/sessions?' + new URLSearchParams({ returnTo: scoped }))
  const back = page.getByRole('link', { name: '返回所属对象' })
  await expect(back).toHaveAttribute('href', detail)
  await back.click()
  await expect(page).toHaveURL(routing + detail)
})

test('Sessions and standalone chat return to the same Issue', async ({ page }) => {
  await page.goto('/console/sessions?' + new URLSearchParams({ returnTo: bookmark + '?id=mass-i1&event=reply' }))
  const owner = page.getByRole('link', { name: '返回所属对象' })
  await expect(owner).toHaveAttribute('href', detail)
  await owner.click()
  await expect(page).toHaveURL(routing + detail)
  await page.goto('/console/?chat=issue&id=mass-i1')
  const back = page.getByRole('link', { name: '返回', exact: true })
  await expect(back).toHaveAttribute('href', detail)
  await back.click()
  await expect(page).toHaveURL(routing + detail)
  await expect(page.getByRole('heading', { name: 'Observer routing Issue', exact: true })).toBeVisible()
})

test('standalone Ticket chat returns to its Ticket', async ({ page }) => {
  await page.goto('/console/board')
  await page.getByRole('link', { name: /Review blocked build/ }).click()
  const ticketURL = new URL(page.url())
  await page.goto('/console/?chat=ticket&id=' + ticketURL.searchParams.get('id'))
  await page.getByRole('link', { name: '返回', exact: true }).click()
  await expect(page).toHaveURL(ticketURL.href)
  await expect(page.getByRole('heading', { name: 'Review blocked build', exact: true })).toBeVisible()
})

for (const view of ['issue', 'ticket']) {
  test(`${view} opens its current binding in Sessions and returns with filters`, async ({ page, request }) => {
    const isIssue = view === 'issue'
    const title = isIssue ? 'Observer routing Issue' : 'Review blocked build'
    const { items } = await (await request.get('/apis/core/v1/' + view + 's')).json()
    const { id } = items.find((item: { title: string }) => item.title === title)
    const record = await (await request.get('/apis/core/v1/' + view + 's/' + id)).json()
    const binding = isIssue ? record.sessionBindingId : record.currentSessionBindingId
    expect(binding).toBeTruthy()
    const issueId = isIssue ? id : record.issueId
    const source = '/console/' + view + '?id=' + id + (isIssue ? '&filter=ticket' : '&issueId=' + issueId)
    await page.goto(source)
    const open = page.getByRole('link', { name: '打开 Session', exact: true })
    await open.click()
    const target = new URL(page.url())
    expect(target.pathname).toBe('/console/sessions')
    expect(Object.fromEntries(target.searchParams)).toEqual({
      id: binding, issueId, ...(!isIssue && { ticketId: id }), group: 'issue', returnTo: source,
    })
    await expect(page.getByLabel('Session 列表').locator('.sessions-row[aria-current=true]')).toContainText(title)
    await expect(page.getByLabel('Session 摘要').getByText(binding, { exact: true })).toBeVisible()
    await page.getByRole('link', { name: '返回所属对象' }).click()
    await expect(page).toHaveURL(routing + source)
    await expect(page.getByRole('heading', { name: title, exact: true })).toBeVisible()
    await expect(page.locator('a[href*="chat="]')).toHaveCount(0)
  })
}
