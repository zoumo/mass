import { expect, test } from '@playwright/test'
import { main, routing } from './endpoints.mjs'

test('Session search keeps IME drafts and restores applied filters on Escape and history navigation', async ({ page }) => {
  const filters = new URLSearchParams({
    role: 'ticket', group: 'issue', issueId: 'mass-i20', ticketId: 'mass-t20', returnTo: '/console/board?filter=all',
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
  test(`${view} keeps long searches editable and clearable in narrow lists`, async ({ page }) => {
    const value = 'dws:' + 'unmatched-'.repeat(9)
    const href = origin + '/console/' + view
    await page.goto(href + '?' + new URLSearchParams({ [key]: value }))
    const list = page.getByRole('complementary', { name: view === 'sessions' ? 'Session 列表' : '最近消息' })
    const toggle = list.getByRole('button', { name: label })
    const clear = list.getByRole('button', { name: '清除搜索' })
    const input = list.getByRole('searchbox')
    await expect(list.getByText(/没有匹配的/)).toBeVisible()
    await page.getByRole('separator', { name: /调整.*列表宽度/ }).press('Home')
    await expect(list).toHaveCSS('width', min + 'px')
    for (const width of [1280, 320, 390]) {
      await page.setViewportSize({ width, height: 844 })
      await expect(toggle).toHaveText(value)
      await expect(clear).toBeInViewport({ ratio: 1 })
      expect(await list.evaluate(el => el.scrollWidth - el.clientWidth)).toBe(0)
      await toggle.click()
      await expect(input).toBeFocused()
      await expect(input).toHaveValue(value)
      await expect(input).toHaveCSS('height', width === 1280 ? '30px' : '36px')
      await expect(clear).toBeInViewport({ ratio: 1 })
      expect(await input.evaluate(el => el.clientWidth)).toBeGreaterThan(120)
      expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(width)
      await input.press('Escape')
      await expect(toggle).toBeFocused()
    }
    await clear.click()
    await expect(toggle).toBeFocused()
    await expect(page).toHaveURL(href)
    await expect(list.getByText(/没有匹配的/)).toBeHidden()
  })
}
