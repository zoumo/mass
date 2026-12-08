import { expect, test, type APIRequestContext } from '@playwright/test'
import { audit, routing } from './endpoints.mjs'

test.use({ baseURL: routing })

type Entry = { id: string; role: string; name: string; ownerTitle: string; issueId: string; issueTitle: string;
  sessionId: string; sessionUid: string; current: boolean; activityAt: string }
const collection = '/apis/core/v1/session-bindings'
const bindingPath = (id: string) => `${collection}/${encodeURIComponent(id)}`
const sessionHref = (id: string) => `/console/sessions?${new URLSearchParams({ id })}`
const readOnlyQuery = (entry: Entry, sessionUid = entry.sessionUid) =>
  new URLSearchParams({ view: 'workspace', sessionId: entry.sessionId, sessionUid })

async function entries(request: APIRequestContext): Promise<Entry[]> {
  const response = await request.get(collection + '?view=workspace')
  expect(response.ok()).toBeTruthy()
  return (await response.json()).items
}

async function rpcCounts(request: APIRequestContext): Promise<Record<string, number>> {
  const response = await request.get(`${audit}/state`)
  expect(response.ok()).toBeTruthy()
  return (await response.json()).rpc
}

test('Sessions lists roles and Issue ownership with activity ordering, server filters and pagination', async ({ page, request }) => {
  const bindings = await entries(request)
  const ticket = bindings.find(entry => entry.current && entry.role === 'ticket')!
  const router = bindings.find(entry => entry.role === 'router')!
  const activity = bindings.map(entry => entry.activityAt)
  expect(activity).toEqual([...activity].sort().reverse())
  const response = await request.get(collection + '?view=workspace&role=ticket&limit=1')
  const first = await response.json()
  expect(first.nextCursor).toBeTruthy()
  const invalid = await request.get(collection + '?' + new URLSearchParams({ view: 'workspace', role: 'router', cursor: first.nextCursor }))
  expect(invalid.status()).toBe(400)

  await page.route('**/apis/core/v1/session-bindings?*', route => {
    const url = new URL(route.request().url())
    url.searchParams.set('limit', '2')
    return route.continue({ url: url.href })
  })
  await page.goto('/console/')
  await page.getByRole('navigation', { name: '观察视角' }).getByRole('link', { name: 'Sessions' }).click()
  const sidebar = page.getByRole('complementary', { name: 'Session 列表' })
  await expect(sidebar.getByRole('listitem')).toHaveCount(2)
  await sidebar.getByRole('button', { name: '加载更多会话' }).click()
  await expect(sidebar.getByRole('listitem')).toHaveCount(4)
  await sidebar.getByRole('link', { name: 'Ticket', exact: true }).click()
  await sidebar.getByRole('checkbox', { name: '按 Issue 分组' }).check()
  const search = sidebar.getByRole('searchbox', { name: '搜索 Session 名称或 ID' })
  await search.fill(ticket.ownerTitle.toUpperCase())
  await search.press('Enter')
  await expect(sidebar.getByRole('heading', { name: `Issue · ${ticket.issueTitle}`, exact: true })).toBeVisible()
  await expect(sidebar.getByRole('listitem')).toHaveCount(1)
  await expect(sidebar.getByRole('listitem')).toContainText(ticket.issueId)
  await expect(sidebar.getByRole('listitem')).toContainText(ticket.name)
  await search.fill(router.sessionId)
  await search.press('Enter')
  await expect(sidebar.getByText('没有匹配的 Session。')).toBeVisible()
  await sidebar.getByRole('link', { name: 'Router', exact: true }).click()
  await expect(sidebar.getByRole('heading', { name: '全局 Router' })).toBeVisible()
  await expect(sidebar.getByRole('listitem')).toHaveCount(1)
  await expect(sidebar.getByRole('listitem')).toContainText(router.sessionId)
})

test('Router receives verified history and live updates without control or wakeup', async ({ page, request }) => {
  const router = (await entries(request)).find(entry => entry.role === 'router')!
  const before = await rpcCounts(request)
  const browserCalls: string[] = []
  page.on('request', call => {
    if (call.url().includes('/session-bindings/')) browserCalls.push(`${call.method()} ${new URL(call.url()).pathname}`)
  })
  const live = page.waitForResponse(response => new URL(response.url()).pathname === bindingPath(router.id) + '/live')
  await page.goto(sessionHref(router.id))
  const right = page.getByRole('region', { name: '所选 Session' })
  await expect(right.getByText('Router history stored before browsing')).toBeVisible()
  expect((await live).ok()).toBeTruthy()
  expect((await request.post(`${audit}/emit-router-stored`)).status()).toBe(204)
  await expect(right.getByText('Router history stored while viewing')).toBeVisible()
  await expect(right.getByText('Router Session，仅查看')).toBeVisible()
  await expect(right.getByRole('textbox', { name: '消息' })).toHaveCount(0)
  await expect(right.getByRole('button', { name: /发送|取消工作|回答/ })).toHaveCount(0)
  expect((await request.post(bindingPath(router.id) + '/chat', { data: { action: 'prompt', text: 'blocked' } })).status()).toBe(404)
  expect((await request.get(`${bindingPath(router.id)}/history?${readOnlyQuery(router, 'wrong-uid')}`)).status()).toBe(503)
  expect(browserCalls.some(call => call.includes('/chat') || !call.startsWith('GET '))).toBeFalsy()
  const after = await rpcCounts(request)
  for (const method of ['session.create', 'session.resume', 'session.prompt', 'session.cancel', 'session.answer', 'session.load']) {
    expect(after[method] || 0, method).toBe(before[method] || 0)
  }
})

test('Current Issue and Ticket keep the chat controls on exact binding links', async ({ page, request }) => {
  const bindings = await entries(request)
  const issue = bindings.find(entry => entry.current && entry.ownerTitle === 'Observer routing Issue')!
  const ticket = bindings.find(entry => entry.current && entry.role === 'ticket' && entry.issueId === issue.issueId)!
  const detail = page.getByRole('region', { name: '所选 Session' })
  for (const binding of [issue, ticket]) {
    const check = page.waitForResponse(response => new URL(response.url()).pathname === bindingPath(binding.id) + '/chat/history')
    await page.goto(sessionHref(binding.id))
    expect((await check).ok()).toBeTruthy()
    const composer = detail.getByRole('textbox', { name: '消息' })
    await expect(composer).toBeVisible()
    await expect(detail.getByRole('button', { name: '取消工作' })).toBeVisible()
    await expect(detail.getByRole('button', { name: '发送' })).toBeDisabled()
    await composer.fill(`Offline workspace prompt for ${binding.role}`)
    const receipt = page.waitForResponse(response => response.request().method() === 'POST' && new URL(response.url()).pathname === bindingPath(binding.id) + '/chat')
    await detail.getByRole('button', { name: '发送' }).click()
    const sent = await receipt
    expect(sent.ok()).toBeTruthy()
    expect(sent.request().postDataJSON()).toEqual({ action: 'prompt', text: `Offline workspace prompt for ${binding.role}` })
    expect((await sent.json()).result).toBe('applied_new_work')
    await expect(composer).toHaveValue('')
  }
})

test('An archived binding retains its verified transcript without subscribing or sending', async ({ page, request }) => {
  const archived = (await entries(request)).find(entry => entry.ownerTitle === 'Canceled sample validation')!
  expect(archived.current).toBeFalsy()
  const before = await rpcCounts(request)
  const browserCalls: string[] = []
  page.on('request', call => {
    if (call.url().includes('/session-bindings/')) browserCalls.push(`${call.method()} ${new URL(call.url()).pathname}`)
  })
  await page.goto(sessionHref(archived.id))
  const detail = page.getByRole('region', { name: '所选 Session' })
  await expect(detail.getByText('Stored before the Ticket was archived')).toBeVisible()
  await expect(detail.getByText('已归档 Session，仅查看历史')).toBeVisible()
  await expect(detail.getByRole('textbox', { name: '消息' })).toHaveCount(0)
  expect((await request.post(bindingPath(archived.id) + '/chat', { data: { action: 'prompt', text: 'blocked' } })).status()).toBe(404)
  expect((await request.get(`${bindingPath(archived.id)}/live?${readOnlyQuery(archived)}`)).status()).toBe(503)
  expect(browserCalls.some(call => /\/(?:chat|live)\b/.test(call) || !call.startsWith('GET '))).toBeFalsy()
  const after = await rpcCounts(request)
  for (const method of ['session.subscribe', 'session.create', 'session.resume', 'session.prompt', 'session.cancel', 'session.answer', 'session.load']) {
    expect(after[method] || 0, method).toBe(before[method] || 0)
  }
})

test('Reused MASS history does not appear on the old binding after refresh, back or forward', async ({ page, request }) => {
  const fixture = await (await request.get(`${audit}/session-reuse-fixture`)).json()
  const { endpoint, originalSessionBindingId: oldID, currentSessionBindingId: currentID, continuedHistory } = fixture
  const detail = page.getByRole('region', { name: '所选 Session' })
  const oldURL = endpoint + sessionHref(oldID)
  const newURL = endpoint + sessionHref(currentID)
  await page.goto(oldURL)
  await expect(detail.getByRole('alert')).toContainText('不可查看')
  await expect(detail).toContainText(oldID)
  await expect(detail.getByText(continuedHistory)).toHaveCount(0)
  await page.reload()
  await expect(detail.getByRole('alert')).toContainText('不可查看')
  const sidebar = page.getByRole('complementary', { name: 'Session 列表' })
  await sidebar.getByRole('link', { name: /Ticket · 当前/ }).click()
  await expect(page).toHaveURL(newURL)
  await expect(detail.getByText(continuedHistory)).toBeVisible()
  await page.goBack()
  await expect(page).toHaveURL(oldURL)
  await expect(detail.getByRole('alert')).toContainText('不可查看')
  await expect(detail.getByText(continuedHistory)).toHaveCount(0)
  await expect(detail.getByRole('textbox', { name: '消息' })).toHaveCount(0)
  await page.goForward()
  await expect(page).toHaveURL(newURL)
  await expect(detail.getByText(continuedHistory)).toBeVisible()
})
