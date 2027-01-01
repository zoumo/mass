import { expect } from '@playwright/test'
import { routingTest as test } from './browser-fixtures'
import { routing } from './endpoints.mjs'

test.use({ baseURL: routing })

test('routing, preparation and returns are visible through read-only navigation', async ({ page, request }, testInfo) => {
 const methods: string[] = []
 const errors: string[] = []
 page.on('pageerror', e => errors.push(e.message))
 page.on('request', r => { if (r.url().includes('/v1/')) { methods.push(r.method()); expect(r.headers()['authorization']).toBeUndefined() } })
 await page.goto('/console/?view=issues&mode=records')
 await expect(page.getByText('核心服务已就绪', { exact: true })).toBeVisible()
 await page.getByRole('button', { name: 'Observer routing Issue', exact: true }).click()
 await expect(page.getByRole('dialog').getByText('进行中', { exact: true })).toBeVisible()
 const bindingRead = page.waitForResponse(response => response.ok() && response.request().method() === 'GET' &&
  /\/apis\/core\/v1\/session-bindings\/[^/]+$/.test(new URL(response.url()).pathname))
 await page.getByRole('button', { name: '查看 SessionBinding', exact: true }).click()
 const binding = await (await bindingRead).json()
 expect(binding.role).toBe('issue')
 expect(binding.name).toMatch(/issue-g1/)
 expect(binding.namespace).toMatch(/^superagent-issue-[0-9a-f]{32}$/)
 expect(binding.sessionId).toBe(`${binding.namespace}/${binding.name}`)
 await expect(page.getByRole('dialog').getByText('已就绪', { exact: true })).toBeVisible()
 await expect(page.getByRole('dialog').getByText(binding.sessionId, { exact: true })).toBeVisible()
 await expect(page.getByRole('dialog')).toHaveCSS('transform', /^(none|matrix\(1, 0, 0, 1, 0, 0\))$/)
 await page.screenshot({ path: testInfo.outputPath('routing-preparation.png'), fullPage: true, animations: 'disabled' })
 await page.getByRole('button', { name: '关闭', exact: true }).click()
 await page.getByRole('button', { name: '消息', exact: true }).click()
 await page.getByRole('button', { name: 'Original input observer-routing', exact: true }).click()
 const dialog = page.getByRole('dialog')
 await expect(dialog.getByRole('region', { name: '路由历史' })).toContainText('Observer return reason')
 await dialog.getByRole('button', { name: '查看路由事件' }).click()
 await expect(page.getByRole('table').getByText('Session 已受理').first()).toBeVisible()
 const initial = page.getByRole('button', {name:'Core 请求路由', exact:true})
 await expect(initial).toHaveCount(1)
 await initial.click()
 await expect(dialog.getByRole('heading', {name:'Core 请求路由'})).toBeVisible()
 const initialRecord = JSON.parse(await page.getByTestId('routing-record').innerText())
 expect(initialRecord.sender.kind).toBe('core')
 expect(initialRecord.returnedEventId).toBeFalsy()
 await dialog.getByRole('button', {name:'关闭', exact:true}).click()
 await page.getByRole('row').filter({ hasText: 'Session 已受理' }).getByRole('button', { name: 'Issue 退回', exact: true }).click()
 await expect(dialog.getByRole('heading', {name:'Issue 退回'})).toBeVisible()
 await expect(page.getByTestId('routing-record')).toContainText('"kind": "route_request"')
 await expect(page.getByTestId('routing-record')).toContainText('Observer return reason')
 await expect(page.getByTestId('routing-record')).toContainText('"returnedEventId": "evt_')
 await page.screenshot({ path: testInfo.outputPath('routing-return.png'), fullPage: true, animations: 'disabled' })
 for (const collection of ['issues', 'internal-events', 'session-bindings']) {
  expect((await request.get(`/apis/core/v1/${collection}`)).status()).toBe(200)
  expect((await request.head(`/apis/core/v1/${collection}`)).status()).toBe(200)
  expect((await request.post(`/apis/core/v1/${collection}`, { data: {} })).status()).toBe(405)
 }
 expect(errors).toEqual([])
 expect(methods.every(method => method === 'GET')).toBeTruthy()
})

test('internal event shows Session acceptance and stable identity', async ({ page, request }, testInfo) => {
 const methods: string[] = []
 page.on('request', r => { if (r.url().includes('/v1/')) methods.push(r.method()) })
 const response = await request.get('/apis/core/v1/internal-events?limit=200')
 expect(response.ok()).toBeTruthy()
 const { items } = await response.json()
 const accepted = items.find((event: { kind: string, status: string }) => event.kind === 'context_supplement' && event.status === 'sent')
 expect(accepted.event_id).toMatch(/^evt_/)
 const path = '/apis/core/v1/internal-events/' + accepted.event_id
 await page.goto('/console/?view=internal-events&id=' + accepted.event_id)
 const dialog = page.getByRole('dialog')
 await expect(dialog.getByText('Session 已受理', { exact: true })).toBeVisible()
 await expect(page.getByTestId('routing-record')).toContainText('"event_id": "' + accepted.event_id + '"')
 await expect(page.getByTestId('routing-record')).toContainText('"kind": "context_supplement"')
 await expect(dialog.getByRole('button', { name: /重试|替换|恢复|确认投递/ })).toHaveCount(0)
 await page.screenshot({ path: testInfo.outputPath('internal-event.png'), fullPage: true, animations: 'disabled' })
 expect((await request.head(path)).status()).toBe(200)
 expect((await request.post(path, { data: {} })).status()).toBe(405)
 expect(methods.length).toBeGreaterThan(0)
 expect(methods.every(method => method === 'GET')).toBeTruthy()
})
