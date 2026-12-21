import { expect, test } from '@playwright/test'
import { routing } from './endpoints.mjs'

test.use({ baseURL: routing })

const bookmark = '/console/issue-conversation'
const detail = '/console/issue?id=mass-i1'

test('Issue conversation bookmarks open the Issue or list and replace the history entry', async ({ page }) => {
  await page.goto('/console/message')
  await page.goto(bookmark + '?search=archived&id=mass-i1&filter=ticket_reply&event=reply')
  await expect(page).toHaveURL(routing + detail)
  await expect(page.getByRole('heading', { name: 'Observer routing Issue', exact: true })).toBeVisible()
  await expect(page.getByRole('region', { name: '活动流', exact: true })).toBeVisible()
  await page.goBack()
  await expect(page).toHaveURL(routing + '/console/message')

  await page.goto(bookmark + '?search=archived')
  await expect(page).toHaveURL(routing + '/console/issue')
  await expect(page.getByLabel('最近的 Issue')).toBeVisible()
  const views = page.getByRole('navigation', { name: '观察视角' })
  await expect(views.getByRole('link', { name: 'Issue 会话', exact: true })).toHaveCount(0)
  await expect(views.getByRole('link', { name: 'Issue', exact: true })).toHaveAttribute('aria-current', 'page')
  for (const name of ['Sessions', 'Message', 'Router', 'Issue', 'Ticket', 'Trace', 'Metrics', 'Watchdog']) {
    await expect(views.getByRole('link', { name, exact: true })).toHaveAttribute('href', '/console/' + name.toLowerCase())
  }
  await expect(page.getByRole('link', { name: '诊断', exact: true })).toBeVisible()
  await views.getByRole('link', { name: 'Message', exact: true }).click()
  await page.getByRole('link', { name: 'Superagent Web 首页' }).click()
  await expect(page).toHaveURL(routing + '/console/')
  await expect(page.getByRole('heading', { name: '看板', exact: true })).toBeVisible()
})

test('Sessions and standalone chat return to the same Issue', async ({ page }) => {
  await page.goto('/console/sessions?' + new URLSearchParams({ returnTo: bookmark + '?id=mass-i1&event=reply' }))
  const owner = page.getByRole('link', { name: '返回所属对象' })
  await expect(owner).toHaveAttribute('href', detail)
  await owner.click()
  const sidebar = page.getByLabel('Issue 属性', { exact: true })
  await expect(sidebar.getByRole('link', { name: '打开 Issue Session' })).toHaveAttribute('href', '/console/?chat=issue&id=mass-i1')
  await page.getByRole('link', { name: '与 Issue Session 对话', exact: true }).click()
  await expect(page).toHaveURL(routing + '/console/?chat=issue&id=mass-i1')
  const back = page.getByRole('link', { name: '返回', exact: true })
  await expect(back).toHaveAttribute('href', detail)
  await back.click()
  await expect(page).toHaveURL(routing + detail)
  await expect(page.getByRole('heading', { name: 'Observer routing Issue', exact: true })).toBeVisible()
})

test('Ticket heading avatar and sidebar open the same chat and return to the Ticket', async ({ page }) => {
  await page.goto('/console/ticket')
  await page.getByRole('link', { name: /Review blocked build/ }).click()
  const avatar = page.getByRole('link', { name: '与当前 Ticket Session 对话', exact: true })
  await expect(avatar).toBeVisible()
  const ticketURL = new URL(page.url())
  const chat = '/console/?chat=ticket&id=' + ticketURL.searchParams.get('id')
  const sidebar = page.getByLabel('Ticket 属性', { exact: true })
  await expect(sidebar.getByRole('link', { name: '打开 Ticket Session' })).toHaveAttribute('href', chat)
  await avatar.click()
  await expect(page).toHaveURL(routing + chat)
  await page.getByRole('link', { name: '返回', exact: true }).click()
  await expect(page).toHaveURL(ticketURL.href)
  await expect(page.getByRole('heading', { name: 'Review blocked build', exact: true })).toBeVisible()
})
