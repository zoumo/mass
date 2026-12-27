import { expect, type Page } from '@playwright/test'
import { routingTest as test } from './browser-fixtures'
import { routing } from './endpoints.mjs'

test.use({ baseURL: routing })

test('Ticket shows structured status and reply provenance before explicit acceptance', async ({ page, request }, testInfo) => {
  const tickets = (await (await request.get('/apis/core/v1/tickets')).json()).items
  const blocked = tickets.find((r: {title: string}) => r.title === 'Review blocked build')
  await page.goto('/console/ticket?id=' + blocked.id)
  const ticket = page.getByRole('article', { name: '当前 Ticket' })
  await expect(ticket.getByRole('heading', {name: blocked.title})).toBeVisible()
  await expect(ticket.getByText('Confirm the archive with the reviewer', {exact:false})).toBeVisible()
  await expect(ticket.getByRole('button',{name:'验收 Ticket'})).toHaveCount(0)
  await ticket.getByRole('button',{name:'Ticket 回复'}).click()
  await expect(ticket.locator('.ticket-event-detail')).toContainText('Archive review in progress')
  const sessionHref = '/console/?view=session-bindings&id=' + blocked.currentSessionBindingId + '&mode=records'
  await expect(ticket.getByRole('link', {name:/当前会话/})).toHaveAttribute('href', sessionHref)
  await expect(ticket.getByRole('link', {name:'查看关联会话'})).toHaveAttribute('href', sessionHref)
  await ticket.getByRole('button', {name:'启动 Ticket Session'}).click()
  await expect(ticket.locator('.ticket-event-detail')).toContainText('Session 已受理')
  await page.screenshot({path:testInfo.outputPath('ticket-desktop.png'), fullPage:true})
  await ticket.getByRole('button', {name:'发送指令'}).click()
  await expect(ticket.locator('.ticket-event-detail')).toContainText('Inspect the archived build output.')
  await ticket.getByRole('button', {name:'补充上下文'}).last().click()
  await expect(ticket.getByRole('heading', {name:'Archive review checklist'})).toBeVisible()
  const sessionBindings = await (await request.get('/apis/core/v1/session-bindings?ticketId=' + blocked.id)).json()
  expect(sessionBindings.items.map((binding: { id: string }) => binding.id)).toEqual([blocked.currentSessionBindingId])
  const scoped = await request.get('/apis/core/v1/internal-events?preview=true&ticketId=' + blocked.id)
  expect(scoped.ok()).toBeTruthy()
  const {items} = await scoped.json()
  expect(items.map((e:{kind:string}) => e.kind)).toContain('ticket_reply')
  for (const e of items) {
    expect([e.sender.ticket_id, e.recipient.ticket_id]).toContain(blocked.id)
    expect(e).not.toHaveProperty('internal_info')
  }
  await page.setViewportSize({width:390,height:844})
  await expect(page.getByRole('link',{name:'返回看板'})).toBeVisible()
  await page.screenshot({path:testInfo.outputPath('ticket-narrow.png'),fullPage:true})
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(390)
})

test('the same Ticket retains the filtered board through its full record', async ({ page }) => {
  const path = '/console/board?search=Review+blocked+build&kind=ticket'
  await page.goto(path)
  const card = page.getByLabel('Issue 与 Ticket 看板').getByRole('link')
  await expect(card).toContainText('Review blocked build')
  const ticketPath = await card.getAttribute('href')
  await card.click()
  await page.getByRole('link', { name: '查看完整记录' }).click()
  await page.getByRole('dialog').getByRole('link', { name: '在Ticket视角打开' }).click()
  await expect(page).toHaveURL(routing + ticketPath)
  const back = page.getByRole('link', { name: '返回看板' })
  const rail = page.getByLabel('主导航').getByRole('link', { name: '看板', exact: true })
  await expect(back).toHaveAttribute('href', path)
  await expect(rail).toHaveAttribute('href', path)
  await back.click()
  await expect(page).toHaveURL(path)
  await expect(card).toBeFocused()
  await expect(card).toBeInViewport()
})

async function checkTicketHistory(page: Page) {
  await page.setViewportSize({ width: 390, height: 844 })
  await page.goto('/console/board')
  await expect(page.getByRole('article', { name: '当前 Ticket' })).toHaveCount(0)
  const boardURL = page.url()
  const board = page.getByLabel('Issue 与 Ticket 看板')
  const card = board.getByRole('link', { name: /Canceled sample validation/ })
  await expect(card).toBeVisible()
  const ticketURL = new URL((await card.getAttribute('href'))!, boardURL).href
  await card.click()
  await expect(page).toHaveURL(ticketURL)
  await expect(page.getByRole('region', { name: 'Ticket 详情' })).toBeFocused()
  await page.getByRole('link', { name: '返回看板' }).click()
  await expect(page).toHaveURL(boardURL)
  await expect(card).toBeFocused()
  await page.goForward()
  await expect(page).toHaveURL(ticketURL)
}

test('narrow board restores focus and history to the selected Ticket', async ({ page }) => {
  await checkTicketHistory(page)
})

test('narrow board preserves Forward without the Navigation API', async ({ page }) => {
  await page.addInitScript(() => Object.defineProperty(window, 'navigation', { value: undefined }))
  await checkTicketHistory(page)
})
