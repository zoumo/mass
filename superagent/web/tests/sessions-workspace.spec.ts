import { expect, type APIRequestContext } from '@playwright/test'
import { routingTest as test, fixtureEndpoint, sessionReuseTest } from './browser-fixtures'
import { audit, routing } from './endpoints.mjs'

test.use({ baseURL: routing })

type Entry = { id: string; role: string; namespace: string; name: string; ownerId: string; ownerTitle: string; issueId: string; issueTitle: string;
  sessionId: string; generation: number; state: string; current: boolean; activityAt: string }
const collection = '/apis/core/v1/session-bindings'
const bindingPath = (id: string) => `${collection}/${encodeURIComponent(id)}`
const sessionHref = (id: string) => `/console/sessions?${new URLSearchParams({ id })}`
const target = (entry: Entry) => ({
  namespace: entry.namespace, name: entry.name, sessionId: entry.sessionId, bindingGeneration: entry.generation,
})
const readOnlyQuery = (entry: Entry, generation = entry.generation) =>
  new URLSearchParams({ view: 'workspace', ...target(entry), bindingGeneration: String(generation) })

test('a Ticket follows its recorded parent across pages and observes binding changes read-only', async ({ page }) => {
  const primary = { id: 'mass-i1', title: 'Primary work', status: 'active', createdAt: '2026-12-25T01:00:00Z' }
  const secondary = { ...primary, id: 'mass-i3', title: 'Other work' }
  const ticket = { id: 'mass-i1-t6', title: 'Pending verification', issueId: primary.id, status: 'pending',
    createdAt: '2026-12-25T02:00:00Z', currentSessionBindingId: 'ticket-binding' }
  const other = { ...ticket, id: 'mass-i3-t5', title: 'Other verification', issueId: secondary.id,
    currentSessionBindingId: 'other-binding' }
  let binding = { id: ticket.currentSessionBindingId, role: 'ticket', issueId: primary.id, issueTitle: primary.title,
    ownerId: ticket.id, ownerTitle: ticket.title, current: true, state: 'unassigned', activityAt: ticket.createdAt,
    runtimeRef: 'codex', config: { model: 'initial-model', effort: 'medium' }, configRevision: 1 }
  const otherBinding = { ...binding, id: other.currentSessionBindingId, issueId: secondary.id, issueTitle: secondary.title,
    ownerId: other.id, ownerTitle: other.title }
  await page.route('**/apis/core/v1/issues/mass-i1', route => route.fulfill({ json: primary }))
  await page.route('**/apis/core/v1/issues/mass-i1/activity?*', route => route.fulfill({ json: { items: [] } }))
  await page.route('**/apis/core/v1/tickets?*', route => route.fulfill({ json: { items: [ticket] } }))
  await page.route('**/apis/core/v1/internal-events?*', route => route.fulfill({ json: { items: [] } }))
  await page.route('**/apis/core/v1/tickets/mass-i1-t6?*', route => route.fulfill({ json: ticket }))
  await page.route(url => url.pathname === bindingPath(binding.id), route => route.fulfill({ json: binding }))
  const reads: URLSearchParams[] = []
  await page.route('**/apis/core/v1/session-bindings?*', route => {
    const query = new URL(route.request().url()).searchParams
    if (query.get('view') !== 'workspace') return route.fulfill({ json: { items: [binding] } })
    reads.push(query)
    const search = query.get('search')
    const matches = search ? binding.ownerId.includes(search) : true
    const items = query.has('cursor') || search ? (matches ? [binding] : []) : [otherBinding]
    return route.fulfill({ json: { items, nextCursor: !query.has('cursor') && !search ? 'next' : undefined } })
  })
  const writes: string[] = []
  const sessionReads: string[] = []
  page.on('request', request => {
    const path = new URL(request.url()).pathname
    if (/\/(config|replacements)$/.test(path)) writes.push(path)
    if (path.startsWith(bindingPath(binding.id) + '/')) sessionReads.push(path)
  })
  await page.goto('/console/ticket?id=' + ticket.id)
  await expect(page.getByRole('region', { name: '父 Issue' }).getByRole('link')).toHaveText(/Primary work/)
  await expect(page.getByRole('region', { name: '执行配置' })).toContainText('initial-model')
  await page.getByRole('link', { name: '查看待派发绑定' }).click()
  const summary = page.getByRole('complementary', { name: 'Session 摘要' })
  await expect(summary).toContainText('待派发')
  await expect(summary).toContainText('initial-model')
  await expect(summary.getByRole('link', { name: primary.title })).toHaveAttribute('href', /\/console\/issue\?id=mass-i1&/)
  await expect(summary.getByRole('link', { name: ticket.title })).toHaveAttribute('href', /id=mass-i1-t6&issueId=mass-i1/)
  const sidebar = page.getByRole('complementary', { name: 'Session 列表' })
  await expect(sidebar.getByRole('link', { name: /Pending verification/ })).toBeVisible()
  await expect(sidebar.getByText(secondary.title)).toHaveCount(0)
  expect(reads.map(query => query.get('cursor'))).toContain('next')
  await sidebar.getByRole('button', { name: '搜索 Session 名称或 ID' }).click()
  const search = sidebar.getByRole('searchbox', { name: '搜索 Session 名称或 ID' })
  await search.fill(ticket.id)
  await search.press('Enter')
  await expect(sidebar.getByRole('link', { name: /Pending verification/ })).toBeVisible()
  await expect.poll(() => reads.some(query => query.get('search') === ticket.id)).toBe(true)
  await page.getByRole('link', { name: '返回所属对象' }).click()
  await expect(page).toHaveURL('/console/ticket?id=' + ticket.id)
  expect(sessionReads).toEqual([])

  const online = { ...binding, state: 'ready', namespace: 'fixture', name: 'ticket', sessionId: 'session-id', generation: 1,
    config: { model: 'confirmed-model', effort: 'high' }, configRevision: 2,
    configChange: { status: 'outcome_unknown', field: 'model', value: 'requested-model' } }
  binding = online
  await page.getByRole('button', { name: '刷新', exact: true }).click()
  const configuration = page.getByRole('region', { name: '执行配置' })
  await expect(configuration).toContainText('confirmed-model')
  await expect(configuration).toContainText('配置变更待确认')
  await expect(configuration).toContainText('requested-model')
  await expect(configuration.getByRole('button')).toHaveCount(0)
  await expect(configuration.getByRole('textbox')).toHaveCount(0)
  expect(writes).toEqual([])
})

async function entries(request: APIRequestContext): Promise<Entry[]> {
  const response = await request.get(collection + '?view=workspace')
  expect(response.ok()).toBeTruthy()
  return (await response.json()).items
}

async function rpcCounts(request: APIRequestContext, binding?: Entry): Promise<Record<string, number>> {
  const response = await request.get(`${audit}/state`, { params: binding ? { target: `${binding.namespace}/${binding.name}` } : {} })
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
  const toggle = sidebar.getByRole('button', { name: '搜索 Session 名称或 ID' })
  const search = sidebar.getByRole('searchbox', { name: '搜索 Session 名称或 ID' })
  await expect(search).toBeHidden()
  await toggle.press('Enter')
  await expect(search).toBeFocused()
  await search.fill(ticket.ownerTitle.toUpperCase())
  await search.press('Enter')
  await expect(toggle).toBeFocused()
  await expect(toggle).toHaveText(ticket.ownerTitle.toUpperCase())
  await expect(sidebar.getByRole('heading', { name: `Issue · ${ticket.issueTitle}`, exact: true })).toBeVisible()
  await expect(sidebar.getByRole('listitem')).toHaveCount(1)
  await expect(sidebar.getByRole('link', { name: ticket.issueId })).toBeVisible()
  await expect(sidebar.getByRole('link', { name: ticket.name })).toBeVisible()
  await toggle.click()
  await search.fill(router.sessionId)
  await sidebar.getByRole('button', { name: '搜索', exact: true }).click()
  await expect(sidebar.getByText('没有匹配的 Session。')).toBeVisible()
  await sidebar.getByRole('link', { name: 'Router', exact: true }).click()
  await expect(sidebar.getByRole('heading', { name: '全局 Router' })).toBeVisible()
  await expect(sidebar.getByRole('listitem')).toHaveCount(1)
  await expect(sidebar.getByRole('link', { name: router.sessionId })).toBeVisible()
  await sidebar.getByRole('button', { name: '清除搜索' }).click()
  await expect(toggle).toBeFocused()
  await expect(page).toHaveURL('/console/sessions?role=router&group=issue')
})

test('Session rows keep role and date below the title and status centered at the right', async ({ page, request }) => {
  const bindings = await entries(request)
  const issue = bindings.find(entry => entry.current && entry.role === 'issue')!
  const ticket = bindings.find(entry => entry.current && entry.role === 'ticket')!
  const items = [
    { ...issue, ownerTitle: '确认消息列表长标题和状态的显示位置'.repeat(3) },
    { ...ticket, ownerTitle: 'LongSessionTitle'.repeat(6), current: false, state: 'dormant' },
  ]
  await page.route('**/apis/core/v1/session-bindings?*', route => route.fulfill({ json: { items } }))
  await page.route('**/apis/core/v1/session-avatar-statuses?*', route => route.fulfill({
    json: [{ ref: 'binding/' + issue.id, bindingId: issue.id, state: 'requires_action' }],
  }))
  await page.goto('/console/sessions')
  await page.getByRole('separator', { name: '调整 Session 列表宽度' }).press('Home')
  const list = page.getByRole('complementary', { name: 'Session 列表' })
  await expect(list).toHaveCSS('width', '280px')
  for (const [role, status, ownership] of [['Issue', '等待操作', '当前会话'], ['Ticket', '已休眠', '历史会话']]) {
    const row = list.getByRole('link', { name: new RegExp(`${role} · ${status} ${ownership}`) })
    const badge = row.getByText(role, { exact: true })
    await expect(badge).not.toHaveCSS('background-color', 'rgba(0, 0, 0, 0)')
    const [link, title, type, date, state] = await Promise.all([
      row, row.locator('strong'), badge, row.locator('time'), row.getByText(status, { exact: true }),
    ].map(async locator => (await locator.boundingBox())!))
    expect(type.y).toBeGreaterThanOrEqual(title.y + title.height)
    expect(date.x).toBeGreaterThan(type.x + type.width)
    expect(Math.abs(date.y + date.height / 2 - type.y - type.height / 2)).toBeLessThan(1)
    expect(date.height).toBeLessThan(type.height * 1.5)
    expect(date.x + date.width).toBeLessThan(state.x)
    expect(title.x + title.width).toBeLessThan(state.x)
    expect(state.x + state.width).toBeLessThanOrEqual(link.x + link.width)
    expect(Math.abs(state.y + state.height / 2 - link.y - link.height / 2)).toBeLessThan(1)
  }
})

test('Issue Sessions stops at a failed page and resumes the search on explicit retry', async ({ page, request }) => {
  const issue = (await entries(request)).find(entry => entry.current && entry.role === 'issue')!
  const others = Array.from({ length: 20 }, (_, i) => ({ ...issue, id: 'other-' + i, issueId: 'other' }))
  const cursors: (string | null)[] = []
  let unavailable = true
  await page.route(`**${collection}?*`, route => {
    const cursor = new URL(route.request().url()).searchParams.get('cursor')
    cursors.push(cursor)
    if (!cursor) return route.fulfill({ json: { items: others, nextCursor: 'second' } })
    if (unavailable && cursors.length <= 4) return route.fulfill({ status: 503 })
    if (cursor === 'second') return route.fulfill({ json: { items: [], nextCursor: 'third' } })
    return route.fulfill({ json: { items: [issue], nextCursor: 'fourth' } })
  })
  await page.goto('/console/sessions?' + new URLSearchParams({ issueId: issue.issueId }))
  const sidebar = page.getByRole('complementary', { name: 'Session 列表' })
  await expect(sidebar.getByRole('alert')).toContainText('503')
  await page.getByRole('button', { name: '暂停自动刷新' }).click()
  const more = sidebar.getByRole('button', { name: '加载更多会话' })
  await expect(more).toBeEnabled()
  expect(cursors).toEqual([null, 'second'])

  unavailable = false
  await more.click()
  await expect(sidebar.getByRole('listitem')).toContainText(issue.ownerTitle)
  await expect(sidebar.getByRole('alert')).toHaveCount(0)
  expect(cursors).toEqual([null, 'second', 'second', 'third'])
})

test('Ticket Sessions stops a cursor cycle and finds the selected binding on the next poll', async ({ page, request }) => {
  await page.clock.install()
  const ticket = (await entries(request)).find(entry => entry.current && entry.role === 'ticket')!
  const cursors: (string | null)[] = []
  let cycle = true
  await page.route(`**${collection}?*`, route => {
    const cursor = new URL(route.request().url()).searchParams.get('cursor')
    cursors.push(cursor)
    if (!cursor) return route.fulfill({ json: { items: [{ ...ticket, id: 'earlier' }], nextCursor: 'a' } })
    if (cursor === 'a') return route.fulfill({ json: { items: [], nextCursor: 'b' } })
    if (cycle && cursors.length <= 3) return route.fulfill({ json: { items: [], nextCursor: 'a' } })
    return route.fulfill({ json: { items: [ticket] } })
  })
  await page.goto(sessionHref(ticket.id) + '&ticketId=' + encodeURIComponent(ticket.ownerId))
  const sidebar = page.getByRole('complementary', { name: 'Session 列表' })
  await expect(sidebar.getByRole('alert')).toContainText('分页游标重复')
  expect(cursors).toEqual([null, 'a', 'b'])

  cycle = false
  await page.clock.fastForward(5000)
  await expect(sidebar.locator('a[aria-current="true"].sessions-row')).toContainText(ticket.ownerTitle)
  await expect(sidebar.getByRole('alert')).toHaveCount(0)
  expect(cursors).toEqual([null, 'a', 'b', null, 'a', 'b'])
})

test('Navigation and Session panes share the available width and restore saved sizes', async ({ page }) => {
  await page.setViewportSize({ width: 1680, height: 900 })
  await page.addInitScript(() => {
    const key = 'superagent-sessions-list-width'
    if (localStorage.getItem(key) === null) localStorage.setItem(key, '315')
  })
  await page.goto('/console/sessions')
  const nav = page.getByLabel('主导航', { exact: true })
  const active = nav.getByRole('link', { name: 'Sessions', exact: true })
  const rail = page.getByRole('separator', { name: '调整主导航宽度' })
  const left = page.getByRole('separator', { name: '调整 Session 列表宽度' })
  const right = page.getByRole('separator', { name: '调整会话摘要宽度' })
  const list = page.getByLabel('Session 列表', { exact: true })
  const summary = page.getByLabel('Session 摘要', { exact: true })
  const chat = page.getByLabel('所选 Session', { exact: true })
  await expect(list).toHaveCSS('width', '315px')
  await expect(nav).toHaveCSS('width', '56px')
  await expect(active.getByText('Sessions')).toBeHidden()
  await rail.hover()
  await page.mouse.down()
  await page.mouse.move(136, 120)
  await page.mouse.up()
  await expect(nav).toHaveCSS('width', '136px')
  await expect(active.getByText('Sessions')).toBeVisible()
  await expect(active.locator('svg')).toBeVisible()
  await expect(active).toHaveAttribute('aria-current', 'page')
  await expect(active).not.toHaveCSS('background-color', 'rgba(0, 0, 0, 0)')
  await expect(active.getByText('Sessions')).toHaveCSS('background-color', 'rgba(0, 0, 0, 0)')
  await page.setViewportSize({ width: 1680, height: 320 })
  const pause = nav.getByRole('button', { name: '暂停自动刷新' })
  await pause.focus()
  await expect(pause.getByText('暂停自动刷新')).toBeInViewport({ ratio: 1 })
  await expect(nav).toHaveCSS('width', '136px')
  await rail.press('Home')
  await pause.focus()
  await expect(pause).toHaveCSS('width', '38px')
  await expect(pause).toBeInViewport({ ratio: 1 })
  await page.setViewportSize({ width: 1680, height: 900 })
  await rail.press('End')
  await expect(nav).toHaveCSS('width', '240px')
  await expect(left).toHaveCSS('cursor', 'col-resize')
  expect(await left.evaluate(el => getComputedStyle(el, '::after').backgroundColor)).toBe('rgba(0, 0, 0, 0)')
  await left.press('End')
  await expect(left).toHaveCSS('outline-style', 'solid')
  await right.press('Shift+ArrowLeft')
  await expect(summary).toHaveCSS('width', '300px')
  await right.press('End')
  await expect(summary).toHaveCSS('width', '420px')
  await page.reload()
  await expect(nav).toHaveCSS('width', '240px')
  await expect(list).toHaveCSS('width', '560px')
  await expect(summary).toHaveCSS('width', '420px')
  await page.setViewportSize({ width: 1300, height: 900 })
  await expect(chat).toHaveCSS('width', '350px')
  await expect(right).toHaveAttribute('aria-valuemax', String(await summary.evaluate(el => el.getBoundingClientRect().width)))
  await page.setViewportSize({ width: 925, height: 900 })
  await expect(right).toBeHidden()
  await expect(left).toBeVisible()
  expect(await chat.evaluate(el => el.getBoundingClientRect().width)).toBeGreaterThanOrEqual(350)
  await page.setViewportSize({ width: 390, height: 844 })
  await expect(page.getByRole('separator')).toHaveCount(0)
  await expect(active.getByText('Sessions')).toBeHidden()
  await page.setViewportSize({ width: 1680, height: 900 })
  await expect(list).toHaveCSS('width', '560px')
  await expect(summary).toHaveCSS('width', '420px')
  await expect(nav).toHaveCSS('width', '240px')
})

test('Sessions restores text selection and cursor when navigating away during a drag', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.goto('/console/sessions')
  const resize = page.getByRole('separator', { name: '调整 Session 列表宽度' })
  const body = page.locator('body')
  await resize.hover()
  const box = (await resize.boundingBox())!
  await page.mouse.down()
  await page.mouse.move(box.x + 45, box.y + 50, { steps: 4 })
  await expect(resize).toHaveAttribute('aria-valuenow', '430')
  await expect(body).toHaveCSS('user-select', 'none')
  await expect(body).toHaveCSS('cursor', 'col-resize')
  await page.getByRole('link', { name: 'Metrics', exact: true }).press('Enter')
  await expect(page).toHaveURL(/\/console\/metrics$/)
  await expect(body).toHaveCSS('user-select', 'auto')
  await expect(body).toHaveCSS('cursor', 'auto')
  await page.mouse.up()
})

test('Sessions saves the last move when the pointer is released in the same turn', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.goto('/console/sessions')
  const list = page.getByRole('complementary', { name: 'Session 列表' })
  const resize = page.getByRole('separator', { name: '调整 Session 列表宽度' })
  await resize.press('Home')
  await expect(list).toHaveCSS('width', '280px')
  await resize.dispatchEvent('pointerdown', { pointerId: 7, clientX: 400 })
  await expect(page.locator('body')).toHaveCSS('user-select', 'none')
  const saved = await page.evaluate(() => {
    const pointer = { pointerId: 7, clientX: 480 }
    window.dispatchEvent(new PointerEvent('pointermove', pointer))
    window.dispatchEvent(new PointerEvent('pointerup', pointer))
    return localStorage.getItem('superagent-sessions-list-width')
  })
  await expect(list).toHaveCSS('width', '360px')
  expect.soft(saved).toBe('360')
  await page.reload()
  await expect(list).toHaveCSS('width', '360px')
})

test('Sessions ends a canceled drag and remembers the next completed drag', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.goto('/console/sessions')
  const resize = page.getByRole('separator', { name: '调整 Session 列表宽度' })
  const body = page.locator('body')
  await body.evaluate(element => {
    element.style.userSelect = 'text'
    element.style.cursor = 'default'
  })
  await resize.dispatchEvent('pointerdown', { pointerId: 7, clientX: 400 })
  await expect(body).toHaveCSS('user-select', 'none')
  await resize.dispatchEvent('pointermove', { pointerId: 7, clientX: 420 })
  await expect(resize).toHaveAttribute('aria-valuenow', '410')
  await resize.dispatchEvent('pointercancel', { pointerId: 7 })
  await expect(body).toHaveCSS('user-select', 'text')
  await expect(body).toHaveCSS('cursor', 'default')
  expect(await page.evaluate(() => localStorage.getItem('superagent-sessions-list-width'))).toBeNull()
  await resize.dispatchEvent('pointermove', { pointerId: 7, clientX: 440 })
  await expect(resize).toHaveAttribute('aria-valuenow', '410')

  await resize.hover()
  const box = (await resize.boundingBox())!
  await page.mouse.down()
  await page.mouse.move(box.x + 45, box.y + 50, { steps: 4 })
  await page.mouse.up()
  await expect(body).toHaveCSS('user-select', 'text')
  await expect(body).toHaveCSS('cursor', 'default')
  await page.reload()
  await expect(resize).toHaveAttribute('aria-valuenow', '450')
})

test('Sessions remembers keyboard resizing and stacks all panes on a narrow screen', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.goto('/console/sessions')
  const list = page.getByRole('complementary', { name: 'Session 列表' })
  const resize = page.getByRole('separator', { name: '调整 Session 列表宽度' })
  await expect(list).toHaveCSS('width', '390px')
  await resize.press('End')
  await expect(list).toHaveCSS('width', '560px')
  await resize.press('Home')
  await expect(list).toHaveCSS('width', '280px')
  await resize.press('ArrowRight')
  await resize.press('Shift+ArrowRight')
  await page.reload()
  await expect(list).toHaveCSS('width', '336px')

  await page.setViewportSize({ width: 390, height: 844 })
  await expect(resize).toBeHidden()
  await expect(list.getByRole('listitem').first()).toBeInViewport()
  const chat = page.getByRole('region', { name: '所选 Session' })
  const summary = page.getByRole('complementary', { name: 'Session 摘要' })
  const panes = await Promise.all([list.elementHandle(), chat.elementHandle(), summary.elementHandle()])
  const [left, center, right] = await page.evaluate(elements => elements.map(element => {
    const { y, height } = element.getBoundingClientRect()
    return { y, height }
  }), panes)
  expect(center!.y).toBeGreaterThanOrEqual(left!.y + left!.height)
  expect(right!.y).toBeGreaterThanOrEqual(center!.y + center!.height)
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390)
})

test('Router work status stays static, expires and follows refreshed activity', async ({ page, request }, testInfo) => {
  const router = (await entries(request)).find(entry => entry.role === 'router')!
  const before = await rpcCounts(request)
  const stateURL = `${audit}/avatar-router-state`
  const statusURL = `${routing}/apis/core/v1/session-avatar-statuses`
  const workRequests: URL[] = []
  page.on('request', call => {
    if (call.url().startsWith(statusURL)) workRequests.push(new URL(call.url()))
  })
  async function setState(state: string, label: string) {
    expect((await request.post(`${stateURL}/${state}`)).status()).toBe(204)
    await expect.poll(async () => {
      const result = await request.get(statusURL + '?ref=router')
      return (await result.json())[0]?.state
    }).toBe(state === 'disconnected' ? 'unknown' : state)
    await page.getByRole('button', { name: '刷新', exact: true }).click()
    await expect(row.getByText(label, { exact: true })).toBeVisible()
  }
  const row = page.getByRole('complementary', { name: 'Session 列表' }).getByRole('link', { name: /Router · .+ 当前会话/ })
  const avatar = row.locator('.session-work-avatar')
  const decoration = (element: HTMLElement) => {
    const style = getComputedStyle(element, '::after')
    return { animation: style.animationName, fill: style.backgroundImage }
  }

  await page.clock.install()
  await page.goto('/console/sessions?role=router')
  await page.getByRole('button', { name: '暂停自动刷新' }).click()
  try {
    await setState('running', '工作中')
    await expect(avatar).toHaveAttribute('title', '工作中')
    expect(await avatar.evaluate(decoration)).toEqual({ animation: 'none', fill: 'none' })
    await testInfo.attach('router-working', { body: await row.screenshot(), contentType: 'image/png' })

    await page.clock.fastForward(10050)
    await expect(row.getByText('状态未知')).toBeVisible()
    await setState('running', '工作中')
    await setState('requires_action', '等待操作')
    await setState('idle', '空闲')
    await setState('running', '工作中')

    await expect(row).toHaveAttribute('href', sessionHref(router.id) + '&role=router')
    expect(await avatar.evaluate(decoration)).toEqual({ animation: 'none', fill: 'none' })
    await setState('disconnected', '状态未知')
    expect(workRequests.some(url => url.searchParams.has('ref', 'binding/' + router.id))).toBe(true)
    for (const url of workRequests) {
      const refs = url.searchParams.getAll('ref')
      expect(refs).toHaveLength(new Set(refs).size)
    }
    const dedupBefore = await rpcCounts(request)
    expect((await request.post(`${stateURL}/idle`)).status()).toBe(204)
    const refs = new URLSearchParams([['ref', 'router'], ['ref', 'router'], ['ref', `binding/${router.id}`]])
    const aliasResult = await request.get(statusURL + '?' + refs)
    expect((await aliasResult.json()).map((item: { bindingId: string }) => item.bindingId)).toEqual([router.id, router.id])
    const dedupAfter = await rpcCounts(request)
    expect(dedupAfter['session/get'] - dedupBefore['session/get']).toBe(1)
  } finally {
    await request.post(`${stateURL}/idle`)
  }
  const after = await rpcCounts(request)
  for (const method of ['session/subscribe', 'session/create', 'session/resume', 'session/prompt', 'session/import', 'session/load']) {
    expect(after[method] || 0, method).toBe(before[method] || 0)
  }
})

test('Router receives verified history and live updates without control or wakeup', async ({ page, request }) => {
  const router = (await entries(request)).find(entry => entry.role === 'router')!
  const before = await rpcCounts(request, router)
  const browserCalls: string[] = []
  const historyResponses: URL[] = []
  page.on('request', call => {
    if (call.url().includes('/session-bindings/')) browserCalls.push(`${call.method()} ${new URL(call.url()).pathname}`)
  })
  page.on('response', response => {
    const url = new URL(response.url())
    if (url.pathname === bindingPath(router.id) + '/history') historyResponses.push(url)
  })
  const live = page.waitForResponse(response => new URL(response.url()).pathname === bindingPath(router.id) + '/live')
  const first = page.waitForResponse(response => new URL(response.url()).pathname === bindingPath(router.id) + '/history')
  await page.goto(sessionHref(router.id))
  const right = page.getByRole('region', { name: '所选 Session' })
  await expect(right.getByText('Router history stored before browsing')).toBeVisible()
  expect((await live).ok()).toBeTruthy()
  const firstPage = await (await first).json()
  expect(firstPage.resumeAfter).toBeTruthy()
  await expect.poll(() => historyResponses.map(url => [
    url.searchParams.get('view'), url.searchParams.get('sessionId'), url.searchParams.get('namespace'),
    url.searchParams.get('name'), url.searchParams.get('bindingGeneration'),
    url.searchParams.get('order'), url.searchParams.get('cursor'),
  ])).toEqual([
    ['workspace', router.sessionId, router.namespace, router.name, String(router.generation), 'desc', null],
    ['workspace', router.sessionId, router.namespace, router.name, String(router.generation), 'asc', firstPage.resumeAfter],
  ])
  expect((await request.post(`${audit}/emit-router-stored`)).status()).toBe(204)
  // The live hint can precede WAL flush and SQLite projection, so the
  // read-only transcript can catch up on its next history poll.
  await expect(right.getByText('Router history stored while viewing')).toBeVisible({ timeout: 15_000 })
  await expect(right.getByText('Router Session，仅查看')).toBeVisible()
  await expect(right.getByRole('textbox', { name: '消息' })).toHaveCount(0)
  await expect(right.getByRole('button', { name: /发送|取消工作|回答/ })).toHaveCount(0)
  expect((await request.post(bindingPath(router.id) + '/chat', { data: { action: 'prompt', text: 'blocked' } })).status()).toBe(404)
  const wrongIdentity = await request.get(`${bindingPath(router.id)}/history?${readOnlyQuery(router, router.generation + 1)}&order=desc`)
  expect(wrongIdentity.status()).toBe(503)
  expect((await wrongIdentity.json()).error.retryable).toBe(false)
  expect(browserCalls.some(call => call.includes('/chat') || !call.startsWith('GET '))).toBeFalsy()
  const after = await rpcCounts(request, router)
  for (const method of ['session/create', 'session/resume', 'session/prompt', 'session/cancel', 'session/answer', 'session/import', 'session/load']) {
    expect(after[method] || 0, method).toBe(before[method] || 0)
  }
})

test('Current Issue and Ticket keep the chat controls on exact binding links', async ({ page, request }) => {
  const bindings = await entries(request)
  const issue = bindings.find(entry => entry.current && entry.ownerTitle === 'Observer routing Issue')!
  const ticket = bindings.find(entry => entry.current && entry.state === 'ready' && entry.role === 'ticket' && entry.issueId === issue.issueId)!
  const detail = page.getByRole('region', { name: '所选 Session' })
  const header = detail.locator('.sc-chat-header')
  const summary = page.getByRole('complementary', { name: 'Session 摘要' })
  for (const binding of [issue, ticket]) {
    expect(binding).not.toHaveProperty('sessionUid')
    const record = await request.get(bindingPath(binding.id))
    expect(record.ok()).toBeTruthy()
    expect(await record.json()).not.toHaveProperty('sessionUid')
    const check = page.waitForResponse(response => new URL(response.url()).pathname === bindingPath(binding.id) + '/chat/history')
    await page.goto(sessionHref(binding.id))
    expect((await check).ok()).toBeTruthy()
    await expect(header).toHaveText(binding.ownerTitle)
    await expect(detail.getByText('正在处理', { exact: true })).toHaveCount(0)
    await expect(header.getByRole('heading', { name: binding.ownerTitle, exact: true })).toBeVisible()
    await expect(header.locator('a, button, .sc-avatar')).toHaveCount(0)
    await expect(summary.getByRole('link', { name: binding.ownerTitle, exact: true })).toBeVisible()
    await expect(summary.getByRole('button', { name: '查看事件流' })).toBeVisible()
    const composer = detail.getByRole('textbox', { name: '消息' })
    await expect(composer).toBeVisible()
    await expect(detail.getByRole('button', { name: '取消工作' })).toHaveCount(0)
    await expect(detail.getByRole('button', { name: '发送' })).toBeDisabled()
    await composer.fill(`Offline workspace prompt for ${binding.role}`)
    const receipt = page.waitForResponse(response => response.request().method() === 'POST' && new URL(response.url()).pathname === bindingPath(binding.id) + '/chat')
    await detail.getByRole('button', { name: '发送' }).click()
    const sent = await receipt
    expect(sent.ok()).toBeTruthy()
    const body = sent.request().postDataJSON()
    expect(body).toEqual({
      action: 'prompt', text: `Offline workspace prompt for ${binding.role}`, target: target(binding),
      promptId: expect.stringMatching(/^[A-Za-z0-9_-]{1,128}$/),
    })
    expect(await sent.json()).toMatchObject({ promptId: body.promptId, evidence: { sent: 'yes', accepted: 'yes' } })
    await expect(composer).toHaveValue('')
  }
})

test('Dormant Session history wraps sent Markdown at two thirds of the transcript and scrolls only wide tables', async ({ page, request }) => {
  const archived = (await entries(request)).find(entry => entry.state === 'dormant')!
  const rows = ['列表', '提示', '焦点', '历史', '返回']
  const answer = [
    '复测结果', '', '| 原阻塞项 | 复测结论 |', '|---|---|',
    ...rows.map(item => `| ${item} | **通过** |`),
  ].join('\n')
  const wide = Array.from({ length: 10 }, (_, i) => '检查项' + i)
  const token = 'longInput'.repeat(50)
  const json = JSON.stringify({ ticket: { id: token }, events: [] })
  const question = [
    '# Ticket Session 输入', '', '```json', json, '```', '',
    '请**“核对”**以下内容', '', '- ' + token, '- `' + token + '`', '',
    wide.join('|'), wide.map(() => '---').join('|'), wide.join('|'),
  ].join('\n')
  const events = [
    { id: 'short', type: 'user.message', text: '收到' },
    { id: 'a', type: 'agent.message', text: answer },
    { id: 'q', type: 'user.message', text: question },
  ].map(item => ({ ...item, sessionRef: { namespace: archived.namespace, name: archived.name }, itemId: item.id, messageId: item.id, at: archived.activityAt }))
  await page.route(`**${bindingPath(archived.id)}/history?*`, route => route.fulfill({ json: { events } }))
  await page.goto(sessionHref(archived.id))
  const reply = page.locator('.sc-response')
  await expect(reply.getByRole('columnheader')).toHaveText(['原阻塞项', '复测结论'])
  await expect(reply.locator('tbody tr')).toHaveCount(5)
  await expect(reply.locator('td:first-child')).toHaveText(rows)
  await expect(reply.locator('td strong')).toHaveText(rows.map(() => '通过'))
  await reply.getByText('查看原文').click()
  await expect(reply.locator('pre')).toHaveJSProperty('textContent', answer)
  await reply.getByText('查看原文').click()

  const prompt = page.locator('.sc-prompt').filter({ hasText: 'Ticket Session 输入' })
  await expect(prompt.getByRole('heading', { name: 'Ticket Session 输入', level: 1 })).toBeVisible()
  await expect(prompt.locator('pre code.language-json')).toHaveJSProperty('textContent', json + '\n')
  await expect(prompt.locator('strong')).toHaveText('“核对”')
  await expect(prompt.getByRole('listitem')).toHaveText([token, token])
  await expect(prompt.locator('li code')).toHaveText(token)
  await expect(prompt.getByRole('columnheader')).toHaveText(wide)

  async function checkBubbles() {
    const bounds = await page.locator('.sc-transcript').evaluate(node => {
      const transcript = node.getBoundingClientRect()
      const [long, short] = Array.from(node.querySelectorAll('.sc-prompt'), el => el.getBoundingClientRect())
      return { limit: transcript.width * 2 / 3, long: long.width, short: short.width,
        right: [transcript.right - long.right, transcript.right - short.right] }
    })
    expect(bounds.long).toBeCloseTo(bounds.limit, 1)
    expect(bounds.short).toBeLessThan(bounds.limit)
    expect(bounds.right).toEqual([0, 0])
    const containers = page.locator('html, .sessions-detail, .sc-viewport, .sc-prompt, .sc-response, .sc-prompt pre, .sc-prompt li')
    expect(await containers.evaluateAll(nodes => nodes.every(node => node.scrollWidth === node.clientWidth))).toBe(true)
  }

  for (const width of [1440, 1024, 390, 320]) {
    await page.setViewportSize({ width, height: 900 })
    await checkBubbles()
    expect(await prompt.getByRole('table').locator('..').evaluate(node => {
      node.scrollLeft = node.scrollWidth
      return node.scrollLeft
    })).toBeGreaterThan(0)
    await prompt.getByText('查看原文').click()
    await expect(prompt.locator('pre')).toHaveJSProperty('textContent', question)
    await checkBubbles()
    await prompt.getByText('查看原文').click()
  }

  await page.setViewportSize({ width: 1440, height: 900 })
  const handle = page.getByRole('separator', { name: '调整 Session 列表宽度' })
  await handle.hover()
  await page.mouse.down()
  const box = (await handle.boundingBox())!
  await page.mouse.move(box.x + 175, box.y + 20, { steps: 4 })
  await expect(handle).toHaveAttribute('aria-valuenow', '560')
  await checkBubbles()
  await page.mouse.up()
})

test('Session usage control only reads the selected historical binding and supports retry', async ({ page, request }) => {
  const archived = (await entries(request)).find(entry => entry.ownerTitle === 'Canceled sample validation')!
  const calls: string[] = []
  await page.clock.install()
  await page.route('**/session-bindings/*/usage?*', route => {
    calls.push(new URL(route.request().url()).pathname)
    return route.fulfill({ status: calls.length === 1 ? 503 : 200, json: {
      ...target(archived),
      contextUsage: { usedTokens: 553, windowTokens: 1000 },
      tokenUsage: { totalTokens: 1054, cacheWriteTokens: 32 },
    } })
  })
  await page.goto(sessionHref(archived.id))
  const control = page.getByRole('button', { name: /Session 用量/ })
  await expect(control).toHaveText('')
  await expect(control.locator('svg')).toHaveCount(1)
  await control.focus()
  const bar = page.getByRole('group', { name: 'Session 用量' })
  await expect(bar.getByRole('button', { name: '重试' })).toBeVisible()
  await control.press('Tab')
  await expect(bar.getByRole('button', { name: '重试' })).toBeFocused()
  await page.keyboard.press('Enter')
  await expect(bar).toContainText('上次记录')
  await expect(control).toBeFocused()
  await expect(bar).toContainText('55.3%')
  await expect(bar).toContainText('1,054')
  await expect(bar).toContainText(/缓存读\s*—/)
  await expect(bar).toContainText(/缓存写\s*32/)
  await page.keyboard.press('Tab')
  await expect(bar).toBeHidden()
  await page.clock.fastForward(20_000)
  expect(calls).toEqual(Array(2).fill(bindingPath(archived.id) + '/usage'))
})

test('Session usage discards a delayed response after selecting another binding', async ({ page, request }) => {
  const bindings = await entries(request)
  const archived = bindings.find(entry => entry.ownerTitle === 'Canceled sample validation')!
  const issue = bindings.find(entry => entry.current && entry.ownerTitle === 'Observer routing Issue')!
  await page.addInitScript(() => {
    const fetch = window.fetch.bind(window)
    window.fetch = (input, init) => String(input).includes('/usage?') ? fetch(input, { ...init, signal: undefined }) : fetch(input, init)
  })
  let release!: () => void
  const slow = new Promise<void>(resolve => { release = resolve })
  let started = false
  await page.route('**/session-bindings/*/usage?*', async route => {
    const url = new URL(route.request().url())
    const previous = url.pathname === bindingPath(archived.id) + '/usage'
    if (previous) {
      started = true
      await slow
    }
    await route.fulfill({ json: {
      ...target(previous ? archived : issue),
      tokenUsage: { totalTokens: previous ? 99 : 12 },
    } })
  })
  await page.goto(sessionHref(archived.id))
  await expect.poll(() => started).toBeTruthy()
  await page.locator('.sessions-row').filter({ hasText: issue.ownerTitle }).first().click()
  await page.getByRole('button', { name: /Session 用量/ }).hover()
  const bar = page.getByRole('group', { name: 'Session 用量' })
  await expect(bar).toContainText(/累计 tokens\s*12/)
  const late = page.waitForResponse('**' + bindingPath(archived.id) + '/usage?*')
  release()
  await late
  await page.getByRole('button', { name: '查看事件流' }).click()
  await page.getByRole('button', { name: /Session 用量/ }).hover()
  await expect(bar).toContainText(/累计 tokens\s*12/)
})

test('A dormant binding retains its verified transcript without subscribing or sending', async ({ page, request }) => {
  const archived = (await entries(request)).find(entry => entry.ownerTitle === 'Canceled sample validation')!
  expect(archived).toMatchObject({ current: true, state: 'dormant' })
  const before = await rpcCounts(request)
  const browserCalls: string[] = []
  const historyOrders: (string | null)[] = []
  let unavailable = false
  await page.clock.install()
  await page.route(`**${bindingPath(archived.id)}?view=workspace`, route =>
    unavailable ? route.fulfill({ status: 503 }) : route.continue())
  page.on('request', call => {
    if (call.url().includes('/session-bindings/')) browserCalls.push(`${call.method()} ${new URL(call.url()).pathname}`)
    const url = new URL(call.url())
    if (url.pathname === bindingPath(archived.id) + '/history') historyOrders.push(url.searchParams.get('order'))
  })
  await page.goto(sessionHref(archived.id))
  await page.getByRole('button', { name: '暂停自动刷新' }).click()
  const detail = page.getByRole('region', { name: '所选 Session' })
  await expect(detail.getByText('Stored before the Ticket was archived')).toBeVisible()
  await expect(detail.getByText('仅查看 Session 历史')).toBeVisible()
  await expect(detail.getByRole('textbox', { name: '消息' })).toHaveCount(0)
  expect((await request.post(bindingPath(archived.id) + '/chat', { data: { action: 'prompt', text: 'blocked' } })).status()).toBe(404)
  expect((await request.get(`${bindingPath(archived.id)}/live?${readOnlyQuery(archived)}`)).status()).toBe(503)

  const refresh = page.getByRole('button', { name: '刷新', exact: true })
  const revalidating = detail.getByRole('status').filter({ hasText: '正在重新确认 Session 绑定' })
  unavailable = true
  await refresh.click()
  await expect(revalidating).toBeVisible()
  await expect(detail.getByText('Stored before the Ticket was archived')).toBeVisible()
  unavailable = false
  await refresh.click()
  await expect(revalidating).toHaveCount(0)
  await expect(detail.getByText('Stored before the Ticket was archived')).toBeVisible()
  await page.clock.fastForward(10_000)
  expect(browserCalls.some(call => /\/(?:chat|live)\b/.test(call) || !call.startsWith('GET '))).toBeFalsy()
  expect(historyOrders).toEqual(['desc', 'desc'])
  const after = await rpcCounts(request)
  for (const method of ['session/subscribe', 'session/create', 'session/resume', 'session/prompt', 'session/cancel', 'session/answer', 'session/import', 'session/load']) {
    expect(after[method] || 0, method).toBe(before[method] || 0)
  }
})

test('Dormant Session recovery clears the transcript when Core rejects its ownership', async ({ page, request }) => {
  const archived = (await entries(request)).find(entry => entry.ownerTitle === 'Canceled sample validation')!
  let unavailable = false
  let identityLost = false
  await page.route(`**${bindingPath(archived.id)}?view=workspace`, route =>
    unavailable ? route.fulfill({ status: 503 }) : route.continue())
  await page.route(`**${bindingPath(archived.id)}/history?*`, route => identityLost
    ? route.fulfill({ status: 503, json: { error: { retryable: false } } })
    : route.continue())
  await page.goto(sessionHref(archived.id))
  await page.getByRole('button', { name: '暂停自动刷新' }).click()
  const detail = page.getByRole('region', { name: '所选 Session' })
  const transcript = detail.getByText('Stored before the Ticket was archived')
  const refresh = page.getByRole('button', { name: '刷新', exact: true })
  await expect(transcript).toBeVisible()
  unavailable = true
  await refresh.click()
  await expect(detail.getByText(/正在重新确认 Session 绑定/)).toBeVisible()
  await expect(transcript).toBeVisible()
  identityLost = true
  unavailable = false
  await refresh.click()
  await expect(detail.getByRole('alert')).toContainText('无法确认此绑定的 Session 历史')
  await expect(transcript).toHaveCount(0)
})

sessionReuseTest('Reopening keeps a single Session and its history after refresh', async ({ page, request, fixtureEndpoints }) => {
  const audit = fixtureEndpoint(fixtureEndpoints, 'session-reuse')
  const fixture = await (await request.get(`${audit}/session-reuse-fixture`)).json()
  const { endpoint, originalSessionBindingId, currentSessionBindingId, retainedHistory, continuedHistory } = fixture
  expect(originalSessionBindingId).toBe(currentSessionBindingId)
  await page.goto(endpoint + sessionHref(originalSessionBindingId))
  const detail = page.getByRole('region', { name: '所选 Session' })
  await expect(detail.getByText(continuedHistory)).toBeVisible()
  await page.reload()
  const sidebar = page.getByRole('complementary', { name: 'Session 列表' })
  await expect(sidebar.getByRole('link', { name: /Ticket · .+ 当前会话/ })).toHaveCount(1)
  await expect(detail.getByText(retainedHistory)).toBeVisible()
  await expect(detail.getByText(continuedHistory)).toBeVisible()
})
