import { expect, test } from '@playwright/test'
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
  await expect(ticket.getByRole('link', {name:'查看当前会话'})).toHaveAttribute('href', sessionHref)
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
  await expect(page.getByRole('link',{name:'返回 Ticket 列表'})).toBeVisible()
  await page.screenshot({path:testInfo.outputPath('ticket-narrow.png'),fullPage:true})
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(390)
})

test('narrow Ticket list restores focus and history to the selected row', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 })
  await page.goto('/console/ticket')
  await expect(page.getByRole('article', { name: '当前 Ticket' })).toHaveCount(0)
  const listURL = page.url()
  const row = page.getByRole('complementary', { name: '最近的 Ticket' }).getByRole('link').nth(1)
  await expect(row).toBeVisible()
  const href = await row.getAttribute('href')
  await row.click()
  await expect(page.getByRole('region', { name: 'Ticket 详情' })).toBeFocused()
  await page.getByRole('link', { name: '返回 Ticket 列表' }).click()
  await expect(page).toHaveURL(listURL)
  await expect(row).toBeFocused()
  await page.goForward()
  await expect(page).toHaveURL(new URL(href!, listURL).href)
})
