import { writeFile } from 'node:fs/promises'
import { fixtureOrigin, routing as standard } from './endpoints.mjs'
import { expect, type APIRequestContext } from '@playwright/test'
import { messagePathTest as test, fixtureEndpoint, usingFixtures } from './browser-fixtures'

type Message = { id: string, sourceMessageId: string }
type InternalEvent = {
  event_id: string, kind: string, status: string, issueId?: string, sender: { kind: string }, recipient: { kind: string },
  createdAt: string, sentAt?: string, internal_info: string, returnedEventId?: string
}
type Ticket = { id: string, title: string, issueId: string }
async function get<T>(request: APIRequestContext, url: string): Promise<T> {
  const response = await request.get(url)
  expect(response.ok(), url).toBeTruthy()
  return response.json()
}
async function findMessage(request: APIRequestContext, origin: string, nativeID: string) {
  const { items } = await get<{ items: Message[] }>(request, origin + '/apis/core/v1/trigger-messages?limit=200')
  return items.find(row => row.sourceMessageId === nativeID)!
}
async function sampleOrigin(request: APIRequestContext, audit: string) {
  return await fixtureOrigin(request, 'message-path-fixture', audit)
}

test('Message branches use the sender, acceptance and explicit return ID committed by Core', async ({ request, page, fixtureEndpoints }, testInfo) => {
  const origin = await sampleOrigin(request, fixtureEndpoint(fixtureEndpoints, 'message-path'))
  const msg = await findMessage(request, origin, 'observer-path-rerouted')
  const api = origin + '/apis/core/v1/'
  const routes = (await get<{ items: InternalEvent[] }>(request, api + 'internal-events?messageId=' + msg.id)).items
  const returned = routes.find(row => row.returnedEventId)!
  const original = routes.find(row => row.event_id === returned.returnedEventId)!
  expect(original.status).toBe('superseded')
  const redispatched = routes.filter(row => row.sender.kind === 'router' && row.recipient.kind === 'issue')
  expect(redispatched.map(row => row.issueId)).toEqual([expect.any(String)])
  expect(redispatched[0].issueId).not.toBe(original.issueId)
  await page.setViewportSize({ width: 1380, height: 960 })
  await page.goto(origin + '/console/message?id=' + msg.id)
  const graph = page.getByRole('region', { name: '消息路径' })
  const panel = page.getByRole('region', { name: '路径详情' })
  await expect(graph.locator('[data-event-id]')).toHaveCount(routes.length)
  await expect(graph.locator('[data-target-event="' + original.event_id + '"]').locator('[data-origin-id]'))
    .toHaveAttribute('data-origin-id', original.event_id)
  for (const d of [original, returned, ...redispatched]) {
    const edge = graph.locator('[data-event-id="' + d.event_id + '"]')
    await edge.focus()
    await page.keyboard.press('Enter')
    await expect(panel).toBeFocused()
    await expect(panel).toContainText(d.event_id)
    await expect(panel).toContainText(d.createdAt)
    await expect(panel).toContainText(d.internal_info)
    await expect(panel).toContainText(d.sender.kind === 'core' ? 'Core' : d.sender.kind === 'router' ? 'Router' : 'Issue')
    if (d.sentAt) await expect(panel).toContainText(d.sentAt)
    await expect(edge).toHaveText(new RegExp(d.status === 'sent' ? 'Session 已受理' : '已被替代'))
    if (d.event_id === returned.event_id) await expect(panel).toContainText(original.event_id)
    await page.keyboard.press('Escape')
    await expect(edge).toBeFocused()
  }

  const scoped = api + 'tickets?messageId=' + msg.id
  const first = await get<{ items: Ticket[], nextCursor: string }>(request, scoped + '&limit=6')
  expect(first.items).toHaveLength(6)
  const next = await get<{ items: Ticket[] }>(request, scoped + '&limit=6&cursor=' + encodeURIComponent(first.nextCursor))
  expect(next.items).toHaveLength(2)
  expect((await request.get(api + 'tickets?messageId=elsewhere&cursor=' + encodeURIComponent(first.nextCursor))).status()).toBe(400)
  const hits = [...first.items, ...next.items]
  for (const hit of hits) {
    const events = await get<{items: {kind:string; refs: {kind:string; id:string}[]}[]}>(request, api + 'internal-events?ticketId=' + hit.id)
    expect(events.items.find(e => e.kind === 'ticket_session_started')?.refs).toContainEqual({kind:'trigger_message',id:msg.id})
  }
  await graph.getByRole('button', { name: '加载更多Ticket 引用' }).click()
  await expect(graph.getByRole('button', { name: '引用本消息', exact: true })).toHaveCount(hits.length)
  for (const hit of hits) {
    const branch = graph.locator('li[data-target-event]').filter({ has: page.getByRole('button', { name: 'Ticket ' + hit.title, exact: true }) })
    const id = await branch.getAttribute('data-target-event')
    expect(routes.find(d => d.event_id === id)!.issueId).toBe(hit.issueId)
  }
  await expect(graph.getByText('归档旧版本日志')).toHaveCount(0)
  await graph.getByRole('button', { name: 'Ticket ' + next.items[0].title, exact: true }).click()
  await expect(panel).toContainText(msg.id)
  await panel.getByRole('link', { name: '查看此 Ticket' }).click()
  await expect(page).toHaveURL(new RegExp('/console/ticket\\?id=' + next.items[0].id))
  await page.goBack()
  const target = redispatched[0]
  await graph.locator('[data-target-event="' + target.event_id + '"] .path-issue').click()
  await expect(panel).toContainText(target.issueId!)
  await panel.getByRole('link', { name: '查看此 Issue' }).click()
  await expect(page).toHaveURL(new RegExp('/console/issue\\?id=' + target.issueId))
  await page.goBack()
  await graph.locator('[data-event-id="' + returned.event_id + '"]').click()
  await expect(panel).toContainText(returned.internal_info)
  await page.screenshot({ path: testInfo.outputPath('message-branches-desktop.png'), animations: 'disabled', fullPage: true })
  await page.setViewportSize({ width: 390, height: 844 })
  await expect(graph.locator('.path-trunk')).toHaveCSS('flex-direction', 'column')
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(390)
  await page.screenshot({ path: testInfo.outputPath('message-branches-narrow.png'), animations: 'disabled', fullPage: true })
  const evidence = testInfo.outputPath('route-evidence.json')
  await writeFile(evidence, JSON.stringify({ message: msg.id, routes, references: hits.map(({ id, issueId }) => ({ id, issueId })) }, null, 2))
  await testInfo.attach('route-evidence', { path: evidence, contentType: 'application/json' })
})

const pathAndRoutingTest = usingFixtures('message-path', 'routing')
pathAndRoutingTest('direct, pending, ignored and channel acknowledgements stop at their recorded endpoints', async ({ page, request, fixtureEndpoints }) => {
  const extra = await sampleOrigin(request, fixtureEndpoint(fixtureEndpoints, 'message-path'))
  const direct = await findMessage(request, extra, 'observer-path-direct')
  const graph = page.getByRole('region', { name: '消息路径' })
  await page.goto(extra + '/console/message?id=' + direct.id)
  await expect(graph.getByText('Core 直投', { exact: true })).toBeVisible()
  await expect(graph.getByRole('button', { name: /直投/ })).toBeVisible()
  await expect(graph.getByRole('button', { name: 'Router', exact: true })).toHaveCount(0)
  await expect(graph.getByText('尚无 Ticket 引用本消息')).toBeVisible()

  const missingRoute = await findMessage(request, extra, 'observer-path-material-only')
  await page.goto(extra + '/console/message?id=' + missingRoute.id)
  await expect(graph.getByRole('heading', { name: '引用 · 缺少对应 Issue 事件记录' })).toBeVisible()
  await expect(graph.locator('[data-target-event]')).toHaveCount(0)
  await graph.getByRole('button', { name: 'Ticket 留存材料核对' }).click()
  await expect(page.getByRole('region', { name: '路径详情' })).toContainText(missingRoute.id)

  const pending = await findMessage(request, standard, 'outbox-observer-source')
  await page.goto(standard + '/console/message?id=' + pending.id)
  await expect(graph.getByText('待决策', { exact: true })).toBeVisible()
  await expect(graph.getByRole('button', { name: 'Router', exact: true })).toBeVisible()
  await expect(graph.locator('.path-issue')).toHaveCount(0)
  const replies = graph.locator('.path-outbox')
  await expect(replies.getByRole('heading')).toContainText('渠道回执 · DWS')
  await replies.getByText('渠道已发送').click()
  await expect(replies).toContainText('observer-send-task')

  for (const source of ['batch-ignore', 'observer-routing']) {
    const ignored = await findMessage(request, standard, source)
    await page.goto(standard + '/console/message?id=' + ignored.id)
    await expect(graph.getByText('已忽略 · Observer ignore reason', { exact: true })).toBeVisible()
  }
})

test('one Message separates Core decisions, event delivery, and a returned historical target', async ({ page, request, fixtureEndpoints }) => {
  const audit = fixtureEndpoint(fixtureEndpoints, 'message-path')
  const fixture = `${audit}/message-path-transition`
  const { endpoint, messageId } = await (await request.get(fixture)).json()
  const graph = page.getByRole('region', { name: '消息路径' })
  const refresh = page.getByRole('button', { name: '刷新', exact: true })
  const messageURL = `${endpoint}/apis/core/v1/trigger-messages/${messageId}`
  async function stage(name: string) {
    expect((await request.post(`${fixture}/${name}`)).status()).toBe(204)
    await refresh.click()
  }

  await page.goto(`${endpoint}/console/message?id=${messageId}`)
  await expect(graph.getByText('待决策', { exact: true })).toBeVisible()
  await expect(graph.getByText('Internal Event 投递 · 路由请求待投递')).toBeVisible()
  await expect(graph.getByRole('button', { name: /分发/ })).toHaveCount(0)

  await stage('deliver')
  await expect.poll(async () => (await (await request.get(messageURL)).json()).routing?.requestStatus,
    { timeout: 12000 }).toBe('sent')
  await refresh.click()
  await expect(graph.getByText('Internal Event 投递 · 路由请求 · Session 已受理')).toBeVisible()
  await expect(graph.getByText('待决策', { exact: true })).toBeVisible()
  await stage('route')
  await expect(graph.getByText('已分发', { exact: true })).toBeVisible()
  await expect(graph.getByRole('button', { name: /^分发/ })).toBeVisible()

  await stage('return')
  await expect(graph.getByText('待决策', { exact: true })).toBeVisible()
  await expect(graph.getByText('Internal Event 投递 · 路由请求待投递')).toBeVisible()
  await expect(graph.getByRole('button', { name: /^历史分发/ })).toBeVisible()
  await page.goto(`${endpoint}/console/router?id=${messageId}`)
  const row = page.locator(`[data-message-id="${messageId}"]`)
  await expect(row.getByText('待决策', { exact: true })).toBeVisible()
  await expect(row.getByText('路由请求待投递', { exact: true })).toBeVisible()
  await expect(row.getByRole('region', { name: '路由事件记录' }).getByText('历史分发')).toBeVisible()
})

test('a failed reference page preserves known branches and does not announce an empty result', async ({ page, request, fixtureEndpoints }) => {
  const origin = await sampleOrigin(request, fixtureEndpoint(fixtureEndpoints, 'message-path'))
  const msg = await findMessage(request, origin, 'observer-path-rerouted')
  await page.goto(origin + '/console/message?id=' + msg.id)
  const graph = page.getByRole('region', { name: '消息路径' })
  await page.getByRole('button', { name: '暂停自动刷新' }).click()
  const more = graph.getByRole('button', { name: '加载更多Ticket 引用' })
  const match = '**/apis/core/v1/tickets?*cursor=*'
  await page.route(match, route => route.fulfill({ status: 503, body: '{}' }))
  await more.click()
  await expect(graph.getByRole('status')).toContainText('读取失败（HTTP 503）')
  await expect(graph.getByRole('button', { name: '引用本消息', exact: true })).toHaveCount(6)
  await expect(graph.getByText('尚无 Ticket 引用本消息')).toHaveCount(0)
  await page.unroute(match)
  await more.click()
  await expect(graph.getByRole('button', { name: '引用本消息', exact: true })).toHaveCount(8)
  await expect(graph.getByRole('status')).toHaveCount(0)
})
