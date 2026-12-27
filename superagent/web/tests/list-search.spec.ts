import { expect, type Locator, type Page } from '@playwright/test'
import { observerTest as test, routingTest } from './browser-fixtures'
import { main, routing } from './endpoints.mjs'

async function checkSearchWidths(page: Page, list: Locator, toggle: Locator, value: string) {
  const input = list.getByRole('searchbox')
  const clear = list.getByRole('button', { name: '清除搜索' })
  for (const width of [1440, 390, 320]) {
    await page.setViewportSize({ width, height: 844 })
    await expect(toggle).toHaveText(value)
    await expect(clear).toBeInViewport({ ratio: 1 })
    expect(await list.evaluate(el => el.scrollWidth - el.clientWidth)).toBe(0)
    await toggle.click()
    await expect(input).toBeFocused()
    await expect(input).toHaveValue(value)
    await expect(input).toHaveCSS('height', width === 1440 ? '30px' : '36px')
    await expect(clear).toBeInViewport({ ratio: 1 })
    const { scrollbarWidth, overflow } = await page.evaluate(() => {
      const { clientWidth, scrollWidth } = document.documentElement
      return { scrollbarWidth: window.innerWidth - clientWidth, overflow: scrollWidth - clientWidth }
    })
    expect(await input.evaluate(el => el.clientWidth)).toBeGreaterThan(120 - scrollbarWidth)
    expect(overflow).toBe(0)
    await input.press('Escape')
    await expect(toggle).toBeFocused()
  }
}

test('Diagnostic messages keep the Thread filter when closing a deep link and support narrow searches', async ({ page, request }) => {
  const { items: [row] } = await (await request.get('/apis/core/v1/trigger-messages?limit=1')).json()
  const query = new URLSearchParams({ view: 'messages', threadId: row.threadId, mode: 'records' })
  await page.goto('/console/?' + query + '&id=' + encodeURIComponent(row.id))
  await page.getByRole('dialog').getByRole('button', { name: '关闭', exact: true }).click()
  await expect(page).toHaveURL('/console/?' + query)
  await expect(page.getByRole('heading', { name: '消息', exact: true })).toBeVisible()
  const toggle = page.getByRole('button', { name: '按线程 ID 筛选' })
  const input = page.getByRole('searchbox')
  const clear = page.getByRole('button', { name: '清除搜索' })
  await expect(toggle).toHaveText(row.threadId)
  const missing = 'dws:missing/' + '长线程名'.repeat(16) + '?q=a+b#end'
  await toggle.press('Enter')
  await expect(input).toHaveValue(row.threadId)
  await input.fill(missing)
  await input.press('Enter')
  await expect(toggle).toBeFocused()
  await expect(page.getByText('没有匹配的消息')).toBeVisible()
  query.set('threadId', missing)
  await expect(page).toHaveURL('/console/?' + query)
  await checkSearchWidths(page, page.locator('.diag-table-panel'), toggle, missing)
  await clear.click()
  await expect(page).toHaveURL('/console/?view=messages&mode=records')
  await expect(toggle).toBeFocused()
  await expect(page.getByRole('table').getByRole('button').first()).toBeVisible()
})

test('Opening a diagnostic message in Message carries only the applied Thread filter', async ({ page, request }) => {
  const { items: [row] } = await (await request.get('/apis/core/v1/trigger-messages?limit=1')).json()
  const records = '/console/?view=messages&mode=records'
  const openMessage = page.getByRole('dialog').getByRole('link', { name: '在消息视角打开' })
  await page.goto(records)
  await page.getByRole('button', { name: '按线程 ID 筛选' }).click()
  const input = page.getByRole('searchbox')
  await input.fill(row.threadId)
  await input.press('Enter')
  await page.getByRole('table').getByRole('button').first().click()
  const destination = '/console/message?' + new URLSearchParams({ id: row.id, threadId: row.threadId })
  await expect(openMessage).toHaveAttribute('href', destination)
  await openMessage.click()
  await expect(page).toHaveURL(destination)
  await expect(page.getByRole('button', { name: '按线程 ID 筛选' })).toHaveText(row.threadId)

  for (const scope of ['', '&issueId=mass-i1']) {
    await page.goto(records + '&id=' + encodeURIComponent(row.id) + scope)
    await expect(openMessage).toHaveAttribute('href', '/console/message?id=' + encodeURIComponent(row.id))
  }
})

test('Diagnostic messages keep other scopes separate from the Thread search', async ({ page }) => {
  const clearFilter = page.getByRole('button', { name: '清除筛选' })
  const toggle = page.getByRole('button', { name: '按线程 ID 筛选' })
  const href = '/console/?view=messages&issueId=mass-i1&mode=records'
  await page.goto(href)
  await toggle.click()
  const input = page.getByRole('searchbox')
  await expect(input).toHaveValue('')
  await input.fill('draft')
  await page.getByRole('button', { name: '清除搜索' }).click()
  await expect(input).toBeFocused()
  await expect(page).toHaveURL(href)
  await clearFilter.click()
  await expect(page).toHaveURL('/console/?view=messages&mode=records')
  await page.goto('/console/?view=outbox&threadId=dws%3Atest')
  await expect(toggle).toHaveCount(0)
  await clearFilter.click()
  await expect(page).toHaveURL('/console/?view=outbox')
})

routingTest('Session search keeps IME drafts and restores applied filters on Escape and history navigation', async ({ page }) => {
  const filters = new URLSearchParams({
    role: 'ticket', group: 'issue', issueId: 'mass-i20', ticketId: 'mass-i20-t24', returnTo: '/console/board?filter=all',
  })
  const href = routing + '/console/sessions?' + filters
  await page.goto(href)
  const toggle = page.getByRole('button', { name: '搜索 Session 名称或 ID' })
  const input = page.getByRole('searchbox')
  const clear = page.getByRole('button', { name: '清除搜索' })
  await toggle.press('Space')
  await input.fill('临时')
  await clear.click()
  await expect(input).toBeFocused()
  await expect(input).toHaveValue('')
  await input.fill('会话')
  await input.dispatchEvent('compositionstart')
  await input.press('Enter')
  await input.press('Escape')
  await expect(input).toBeFocused()
  await expect(input).toHaveValue('会话')
  await expect(page).toHaveURL(href)
  await input.dispatchEvent('compositionend')
  await input.press('Enter')
  await expect(toggle).toHaveText('会话')
  await toggle.press('Enter')
  await input.fill('未提交')
  await input.press('Escape')
  await expect(toggle).toBeFocused()
  await expect(toggle).toHaveText('会话')
  await page.keyboard.press('Tab')
  await expect(clear).toBeFocused()
  await clear.press('Enter')
  await expect(page).toHaveURL(href)
  await page.goBack()
  await expect(toggle).toHaveText('会话')
  await toggle.click()
  await expect(input).toHaveValue('会话')
})

for (const [view, origin, key, label, min] of [
  ['sessions', routing, 'search', '搜索 Session 名称或 ID', 280],
  ['message', main, 'threadId', '按线程 ID 筛选', 260],
] as const) {
  const scenario = view === 'sessions' ? routingTest : test
  scenario(`${view} keeps long searches editable and clearable in narrow lists`, async ({ page }) => {
    const value = 'dws:' + 'unmatched-'.repeat(9)
    const href = origin + '/console/' + view
    await page.goto(href + '?' + new URLSearchParams({ [key]: value }))
    const list = page.getByRole('complementary', { name: view === 'sessions' ? 'Session 列表' : '最近消息' })
    const toggle = list.getByRole('button', { name: label })
    const clear = list.getByRole('button', { name: '清除搜索' })
    await expect(list.getByText(/没有匹配的/)).toBeVisible()
    await page.getByRole('separator', { name: /调整.*列表宽度/ }).press('Home')
    await expect(list).toHaveCSS('width', min + 'px')
    await checkSearchWidths(page, list, toggle, value)
    await clear.click()
    await expect(toggle).toBeFocused()
    await expect(page).toHaveURL(href)
    await expect(list.getByText(/没有匹配的/)).toBeHidden()
  })
}
