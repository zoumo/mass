import { expect, type APIRequestContext } from '@playwright/test'
import { observerTest as test } from './browser-fixtures'
import { fixtureTriggerHeaders } from './endpoints.mjs'
import { expectMarkdown, markdownFixture, trackMarkdownImages } from './markdown-fixture'

const subject = '发布前检查：请确认本次发布涉及的配置变更。'
const body = subject + '\n\n' + markdownFixture + '\n' + '服务配置已更新，请核对本次发布的配置项和回归结果。'.repeat(120)
async function seed(request: APIRequestContext) {
  const response = await request.post('/apis/core/v1/trigger-messages', {
    headers: fixtureTriggerHeaders,
    data: { operationId: 'observer-entry-chinese', message: {
      sourceMessageId: 'observer-entry-chinese', threadId: 'dws:observer-entry',
      content: [{ type: 'text', text: body }],
    } },
  })
  expect(response.ok()).toBeTruthy()
  const receipt = await response.json()
  return (await request.get('/apis/core/v1/trigger-messages/' + receipt.messageId)).json()
}

test('Message list keeps long subjects, source and time clear of the receipt when resized', async ({ page }) => {
  await page.setViewportSize({ width: 1360, height: 900 })
  const text = 'LongSubject'.repeat(10)
  await page.route('**/apis/core/v1/trigger-messages?*', route => route.fulfill({ json: { items: [{
    id: 'long-subject', content: [{ type: 'text', text }], acceptance: 'accepted',
    source: 'dws', receivedAt: '2026-12-19T10:00:00Z',
  }] } }))
  await page.goto('/console/message')
  const list = page.getByRole('complementary', { name: '最近消息' })
  const resize = page.getByRole('separator', { name: '调整消息列表宽度' })
  const row = list.getByRole('link', { name: /LongSubject/ })
  await expect(list).toHaveCSS('width', '320px')
  await resize.press('Home')
  await expect(list).toHaveCSS('width', '260px')
  const [link, title, source, time, status] = await Promise.all([
    row, row.locator('strong'), row.getByText('DWS'), row.locator('time'), row.getByText('已接收'),
  ].map(async locator => (await locator.boundingBox())!))
  for (const meta of [source, time]) {
    expect(meta.y).toBeGreaterThanOrEqual(title.y + title.height)
    expect(meta.x + meta.width).toBeLessThan(status.x)
  }
  expect(title.x + title.width).toBeLessThan(status.x)
  expect(Math.abs(status.y + status.height / 2 - link.y - link.height / 2)).toBeLessThan(2)
  expect(await list.evaluate(el => el.scrollWidth - el.clientWidth)).toBe(0)
  await resize.press('End')
  await page.reload()
  await expect(list).toHaveCSS('width', '560px')
  await page.setViewportSize({ width: 770, height: 800 })
  const detail = page.getByRole('region', { name: '消息详情' })
  await expect(detail).toHaveCSS('width', '360px')
  await page.setViewportSize({ width: 390, height: 800 })
  await expect(resize).toBeHidden()
  await page.setViewportSize({ width: 1360, height: 900 })
  await expect(list).toHaveCSS('width', '560px')
})

test('Message entry reads the selected record, its full text and Core receipt', async ({ page, request, context }, testInfo) => {
  const record = await seed(request)
  const imageRequests = await trackMarkdownImages(page)
  await context.grantPermissions(['clipboard-read', 'clipboard-write'])
  const methods: string[] = []
  page.on('request', req => {
    if (req.url().includes('/v1/')) {
      const path = new URL(req.url()).pathname
      expect(path).toMatch(/^\/apis\/core\/v1\//)
      if (req.method() === 'POST' && path === '/apis/core/v1/telemetry/traces') {
        expect(req.headers()['authorization']).toBeUndefined()
        return
      }
      methods.push(req.method())
    }
  })
  await page.setViewportSize({ width: 1360, height: 900 })
  await page.goto('/console/message')
  await expect(page.getByRole('navigation', { name: '观察视角' }).getByRole('link', { name: 'Message' })).toHaveAttribute('aria-current', 'page')
  const list = page.getByRole('complementary', { name: '最近消息' })
  await list.getByRole('link', { name: /发布前检查/ }).click()
  await expect(page).toHaveURL(new RegExp(record.id))
  const article = page.getByRole('article', { name: '当前消息' })
  await expect(article.getByRole('heading', { name: /发布前检查/ })).toBeVisible()
  const rendered = article.locator('.markdown-text')
  await expectMarkdown(rendered)
  await page.screenshot({ path: testInfo.outputPath('message-desktop.png'), animations: 'disabled' })
  await article.getByText('查看全文', { exact: true }).click()
  await expect(rendered).toBeHidden()
  await expect(article.getByTestId('message-body')).toBeVisible()
  await expect(article.getByTestId('message-body')).toHaveJSProperty('textContent', body)
  expect(await page.evaluate(() => 'injected' in window)).toBe(false)
  expect(imageRequests).toEqual([])
  await article.getByText('Core 接收记录', { exact: true }).click()
  await expect(article.getByText(record.id, { exact: true })).toBeVisible()
  await expect(article.getByText(record.receivedAt, { exact: true })).toBeVisible()
  await article.getByRole('button', { name: '复制链接' }).click()
  expect(await page.evaluate(() => navigator.clipboard.readText())).toBe(page.url())
  await page.getByRole('button', { name: '暂停自动刷新' }).click()
  await expect(page.getByRole('button', { name: '恢复自动刷新' })).toBeVisible()
  await page.getByRole('button', { name: '刷新', exact: true }).click()
  await expect(article.getByTestId('message-body')).toHaveText(body)
  await expect(article.getByText(record.id, { exact: true })).toBeVisible()
  await context.setOffline(true)
  await expect(page.getByRole('alert')).toContainText('快照已过时')
  await expect(article.getByTestId('message-body')).toHaveText(body)
  const fresh = page.waitForResponse(r => new URL(r.url()).pathname.endsWith('/trigger-messages/' + record.id) && r.ok())
  await context.setOffline(false)
  await fresh
  await expect(page.getByRole('alert')).toHaveCount(0)
  const toggle = list.getByRole('button', { name: '按线程 ID 筛选' })
  const search = list.getByRole('searchbox', { name: '按线程 ID 筛选' })
  await toggle.click()
  await search.fill(record.threadId.slice(0, -1))
  await search.press('Enter')
  await expect(toggle).toBeFocused()
  await expect(list.getByText('没有匹配的消息')).toBeVisible()
  await toggle.click()
  await search.fill(' ' + record.threadId + ' ')
  await list.getByRole('button', { name: '筛选', exact: true }).click()
  await expect(toggle).toHaveText(record.threadId)
  await expect(page).toHaveURL('/console/message?' + new URLSearchParams({ threadId: record.threadId }))
  await expect(list.getByRole('link', { name: /发布前检查/ })).toBeVisible()
  await expect(list.getByText('已显示 1 条消息', { exact: true })).toBeVisible()
  await list.getByRole('button', { name: '清除搜索' }).click()
  await list.getByRole('button', { name: '加载更多' }).click()
  await expect(list.getByRole('button', { name: '加载更多' })).toHaveCount(0)
  const last = list.locator('.message-row').last()
  await last.click()
  const href = page.url()
  const position = await list.locator('.object-scroll').evaluate(el => el.scrollTop)
  await page.getByRole('link', { name: '看板', exact:true }).click()
  await expect(page.getByRole('heading', { name: '看板', exact:true })).toBeVisible()
  await page.goBack()
  await expect(page).toHaveURL(href)
  await expect(last).toHaveAttribute('aria-current', 'true')
  await expect.poll(() => list.locator('.object-scroll').evaluate(el => el.scrollTop)).toBe(position)
  await page.reload()
  await expect(last).toHaveAttribute('aria-current', 'true')
  await page.getByRole('link', { name: '诊断', exact: true }).click()
  await expect(page.getByRole('button', { name: '内部事件', exact: true })).toBeVisible()
  expect(new Set(methods)).toEqual(new Set(['GET']))
})

test('narrow Message entry opens an individual record and returns to its list', async ({ page, request }, testInfo) => {
  const record = await seed(request)
  await page.setViewportSize({ width: 390, height: 844 })
  await page.goto('/console/message')
  const list = page.getByRole('complementary', { name: '最近消息' })
  await expect(list).toBeVisible()
  const selected = list.getByRole('link', { name: /发布前检查/ })
  await selected.focus()
  await page.keyboard.press('Enter')
  const article = page.getByRole('article', { name: '当前消息' })
  await expect(article.getByRole('heading', { name: /发布前检查/ })).toBeFocused()
  await expect(list).toBeHidden()
  await expect(page).toHaveURL(new RegExp(record.id))
  await page.screenshot({ path: testInfo.outputPath('message-narrow.png'), animations: 'disabled' })
  await article.getByText('查看全文', { exact: true }).click()
  await expect(article.getByTestId('message-body')).toHaveText(body)
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(390)
  await page.getByRole('link', { name: '返回消息列表' }).click()
  await expect(list).toBeVisible()
  await expect(article).toBeHidden()
  await expect(selected).toBeFocused()
  const second = list.locator('.message-row').nth(1)
  await second.click()
  await page.goBack()
  await expect(second).toBeFocused()
  await expect(second).toHaveAttribute('aria-current', 'true')
})
