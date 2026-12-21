import { expect, test, type Locator } from '@playwright/test'

async function bounds(panel: Locator) {
  return panel.evaluate(node => {
    const rect = node.getBoundingClientRect()
    return [node.offsetLeft, node.offsetTop, rect.width, rect.height]
  })
}

async function reachEnd(list: Locator) {
  const last = list.locator('li').last()
  await last.scrollIntoViewIfNeeded()
  await expect(last).toBeInViewport()
  expect(await list.evaluate(node => node.scrollTop)).toBeGreaterThan(0)
}

test('Bento activity and flow share cursors, retry and restore individual batch sizes', async ({ page }, info) => {
  const at = '2026-01-01T00:00:00Z'
  const rows = Array.from({ length: 43 }, (_, index) => ({
    id: 'event-' + index, at, title: 'Long title '.repeat(20), kind: 'ticket_reply', ticketId: 't',
    sender_kind: 'ticket', sender_id: 't', eventId: 'e-' + index, summary: 'Result ' + index,
  }))
  const reads: string[] = []
  let fail = true
  await page.route('**/apis/core/v1/issues/bounds', route => route.fulfill({
    json: { id: 'bounds', title: 'Release', status: 'active', createdAt: at },
  }))
  await page.route('**/apis/core/v1/issues/bounds/activity?*', route => {
    const query = new URL(route.request().url()).searchParams
    const start = Number(query.get('cursor'))
    const limit = Number(query.get('limit'))
    if (query.get('filter') !== 'all') return route.fulfill({ json: { items: [] } })
    reads.push(limit + '/' + start)
    if (start && fail) {
      fail = false
      return route.fulfill({ status: 503 })
    }
    const end = start + limit
    return route.fulfill({ json: { items: rows.slice(start, end), nextCursor: end < rows.length ? String(end) : '' } })
  })
  await page.route('**/apis/core/v1/tickets?*', route => route.fulfill({ json: { items: [] } }))
  await page.goto('/console/issue?id=bounds')
  await page.getByRole('button', { name: '暂停自动刷新' }).click()
  const flow = page.getByRole('region', { name: 'Issue 活动流程' })
  const feed = page.getByRole('region', { name: '活动流', exact: true })
  const lanes = flow.locator('[data-flow-id]')
  const items = feed.locator('.issue-feed > li')
  await expect(lanes).toHaveCount(3)
  await flow.getByRole('button', { name: /再看/ }).click()
  await expect(lanes).toHaveCount(6)
  expect(reads).toEqual(['10/0'])
  const measurements = []
  for (const [width, height] of [[320, 700], [390, 844], [1024, 320], [2560, 1800], [1440, 900]]) {
    await page.setViewportSize({ width, height })
    const workspace = await bounds(page.locator('main'))
    const activity = await bounds(feed)
    const diagram = await bounds(flow)
    measurements.push({ width, height, workspace, activity, diagram })
    expect(workspace[2]).toBeLessThanOrEqual(1680)
    expect(workspace[3]).toBeLessThanOrEqual(1128)
    expect(activity[3]).toBeCloseTo(Math.min(560, Math.max(280, height * 0.52)), 1)
    expect(diagram[3]).toBeCloseTo(Math.min(420, Math.max(240, height * 0.38)), 1)
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(width)
    await reachEnd(feed.locator('ol'))
    await feed.getByRole('combobox').scrollIntoViewIfNeeded()
    await expect(feed.getByRole('combobox')).toBeInViewport()
  }
  console.log(JSON.stringify(measurements))
  await info.attach('bounds', { body: JSON.stringify(measurements), contentType: 'application/json' })
  const before = [await bounds(flow), await bounds(feed)]
  await flow.getByRole('combobox').selectOption('20')
  await expect(feed.getByRole('alert')).toContainText('503')
  await expect(items).toHaveCount(10)
  await flow.getByRole('button', { name: /重试/ }).click()
  await expect(lanes).toHaveCount(20)
  expect(reads).toEqual(['10/0', '10/10', '10/10'])
  await flow.getByRole('button', { name: /再看/ }).click()
  await expect(lanes).toHaveCount(40)
  await flow.getByRole('button', { name: /再看/ }).click()
  await expect(lanes).toHaveCount(43)
  await expect(items).toHaveCount(43)
  expect([await bounds(flow), await bounds(feed)]).toEqual(before)
  await reachEnd(flow.locator('.page-body'))
  await reachEnd(feed.locator('ol'))
  await feed.getByRole('combobox').selectOption('20')
  await expect(items).toHaveCount(20)
  await feed.getByRole('combobox').selectOption('10')
  await expect(items).toHaveCount(10)
  await feed.getByRole('link', { name: '消息', exact: true }).click()
  await expect(items).toHaveCount(0)
  await page.goBack()
  await expect(items).toHaveCount(10)
  await expect(feed.getByRole('combobox')).toHaveValue('10')
})

test('Bento Router counts targets separately and keeps selected history scoped', async ({ page }) => {
  const targets = Array.from({ length: 12 }, (_, index) => ({
    id: 'target-' + index, issueId: 'issue-' + index, status: 'sent', sender: 'router',
  }))
  const message = { id: 'selected', text: 'First', activityAt: '2026-01-01T00:00:00Z', targets, routing: { state: 'routed' } }
  await page.route('**/apis/core/v1/trigger-messages?*', route => route.fulfill({ json: {
    items: [message, { ...message, id: 'other', text: 'Second', targets: [] }], nextCursor: 'later',
  } }))
  const sizes: string[] = []
  await page.route('**/apis/core/v1/internal-events?*', route => {
    const query = new URL(route.request().url()).searchParams
    sizes.push(query.get('limit')!)
    const last = query.has('cursor')
    const items = [{
      event_id: last ? 'last' : 'first', kind: 'routed_message', status: 'sent', createdAt: message.activityAt,
      sender: { kind: 'router' }, recipient: { kind: 'issue' }, internal_info: 'Routing reason '.repeat(40),
    }]
    return route.fulfill({ json: { items, nextCursor: last ? '' : 'older' } })
  })
  await page.goto('/console/router?id=selected')
  const flow = page.getByRole('region', { name: 'Router 处理流程' })
  await expect(flow.locator('[data-flow-id]')).toHaveCount(3)
  await flow.getByRole('combobox').selectOption('10')
  await expect(flow.locator('[data-flow-id]')).toHaveCount(10)
  await flow.getByRole('button', { name: /再看/ }).click()
  await expect(flow.locator('[data-flow-id]')).toHaveCount(12)
  await expect(flow.getByRole('button', { name: /再看/ })).toHaveCount(0)
  await page.getByRole('combobox', { name: '路由事件记录每页条数' }).selectOption('100')
  await expect.poll(() => sizes).toEqual(['20', '100'])
  await page.setViewportSize({ width: 320, height: 420 })
  const history = page.getByRole('region', { name: '路由事件记录' })
  const panel = page.getByRole('region', { name: '最近路由消息' })
  await expect(history.locator('li')).toHaveCount(1)
  const before = [await bounds(history), await bounds(panel)]
  await history.getByRole('button', { name: '加载更多事件' }).click()
  await expect(history.locator('li')).toHaveCount(2)
  await reachEnd(history.locator('ol'))
  expect([await bounds(history), await bounds(panel)]).toEqual(before)
  expect(sizes).toEqual(['20', '100', '100'])
  await page.getByRole('combobox', { name: '最近路由消息每页条数' }).selectOption('50')
  await expect(page).toHaveURL(/id=selected&limit=50/)
  await expect(page.getByRole('combobox', { name: '路由事件记录每页条数' })).toHaveValue('100')
})

test('Bento Ticket follows both sources and skips events without reply lanes', async ({ page }) => {
  const at = '2026-01-01T00:00:00Z'
  const reads: string[] = []
  await page.route('**/apis/core/v1/tickets/task?*', route => route.fulfill({ json: {
    id: 'task', title: 'Build', createdAt: at, status: 'active', currentSessionBindingId: 'current',
  } }))
  await page.route('**/apis/core/v1/session-bindings?*', route => {
    const params = new URL(route.request().url()).searchParams
    reads.push('sessions/' + params.get('limit'))
    const older = params.has('cursor')
    const items = (older ? ['current', 'last'] : ['previous']).map(id => ({ id, createdAt: at, state: 'ready' }))
    return route.fulfill({ json: { items, nextCursor: older ? '' : 'last' } })
  })
  await page.route('**/apis/core/v1/internal-events?*', route => {
    const params = new URL(route.request().url()).searchParams
    reads.push('events/' + params.get('limit'))
    const older = params.has('cursor')
    const row = { event_id: older ? 'reply' : 'other', kind: older ? 'ticket_reply' : 'ticket_created',
      createdAt: at, sender: { kind: 'ticket' }, recipient: { kind: 'issue' } }
    return route.fulfill({ json: { items: [row], nextCursor: older ? '' : 'last' } })
  })
  await page.goto('/console/ticket?id=task')
  const sessions = page.getByRole('region', { name: '执行会话' })
  const flow = page.getByRole('region', { name: 'Ticket 进展流程' })
  const events = page.getByRole('region', { name: '进展记录' })
  await expect(events.locator('li')).toHaveCount(1)
  await expect(flow.locator('[data-flow-id]')).toHaveCount(3)
  const before = await Promise.all([sessions, flow, events].map(bounds))
  await flow.getByRole('button', { name: /再看/ }).click()
  await expect(flow.locator('.flow-reply')).toHaveCount(1)
  await expect(flow.locator('.flow-session')).toHaveCount(3)
  await expect(sessions.getByRole('link').first()).toContainText('当前会话')
  await expect(events.locator('li')).toHaveCount(2)
  expect(await Promise.all([sessions, flow, events].map(bounds))).toEqual(before)
  await sessions.getByRole('combobox').selectOption('50')
  await events.getByRole('combobox').selectOption('100')
  await expect.poll(() => reads.slice(-2)).toEqual(['sessions/50', 'events/100'])
})

test('Bento diagnostic history batches saved events over fixed protocol pages', async ({ page }) => {
  await page.route('**/session-bindings/batches?*', route => route.fulfill({
    json: { id: 'batches', sessionId: 'session', sessionUid: 'uid', role: 'issue' },
  }))
  await page.route('**/session-bindings/batches/live', route => route.fulfill({ status: 503 }))
  await page.route('**/session-bindings/batches/history?*', route => {
    const query = new URL(route.request().url()).searchParams
    expect(query.has('limit')).toBe(false)
    const offset = Number(query.get('cursor'))
    const events = Array.from({ length: offset ? 12 : 50 }, (_, i) => ({
      id: String(offset + i), type: 'agent.tool_call', text: 'tool ' + (offset + i),
    }))
    return route.fulfill({ json: { events, nextCursor: offset ? '' : '50' } })
  })
  await page.goto('/console/?view=session-bindings&id=batches')
  const history = page.getByRole('region', { name: 'Session 历史' })
  const items = history.locator('li')
  await expect(items).toHaveCount(50)
  await history.getByRole('combobox').selectOption('20')
  await expect(items).toHaveCount(20)
  const more = history.getByRole('button', { name: /加载更多/ })
  for (const count of [40, 60, 62]) {
    await more.click()
    await expect(items).toHaveCount(count)
  }
  await expect(more).toHaveCount(0)
  await reachEnd(history.locator('.page-body'))
  await page.reload()
  await expect(items).toHaveCount(62)
  await expect(history.getByRole('combobox')).toHaveValue('20')
})

test('Bento Message restores the same drag and keyboard maximum and pages each path collection', async ({ page }) => {
  await page.setViewportSize({ width: 2560, height: 1800 })
  await page.goto('/console/message')
  const handle = page.getByRole('separator', { name: '调整消息列表宽度' })
  const list = page.getByRole('complementary', { name: '最近消息' })
  await handle.press('End')
  await expect(list).toHaveCSS('width', '560px')
  await handle.press('Home')
  await handle.hover()
  await page.mouse.down()
  await page.mouse.move(2000, 100)
  await page.mouse.up()
  await expect(list).toHaveCSS('width', '560px')
  await page.reload()
  await expect(list).toHaveCSS('width', '560px')
  await page.setViewportSize({ width: 1024, height: 900 })
  await expect(list).toHaveCSS('width', '536px')
  await expect(page.getByRole('region', { name: '消息详情' })).toHaveCSS('width', '360px')
  await page.setViewportSize({ width: 1440, height: 900 })
  await expect(list).toHaveCSS('width', '560px')
  const path = page.getByRole('region', { name: '消息路径' })
  await expect(path.getByRole('combobox')).toHaveCount(3)
  const original = await bounds(path)
  for (const [name, collection, initial] of [
    ['最近消息', 'trigger-messages', '50'], ['路由事件', 'internal-events', '20'],
    ['Ticket 引用', 'tickets', '6'], ['渠道回执', 'outbox-messages', '6'],
  ]) {
    const input = page.getByRole('combobox', { name: name + '每页条数' })
    await expect(input).toHaveValue(initial)
    const read = page.waitForResponse(response => {
      const url = new URL(response.url())
      return url.pathname.endsWith('/' + collection) && url.searchParams.get('limit') === '100'
        && (collection === 'trigger-messages' || url.searchParams.has('messageId'))
    })
    await input.selectOption('100')
    expect((await read).status()).toBe(200)
    expect(await bounds(path)).toEqual(original)
  }
})

test('Bento manual board, Sessions and diagnostic list send the selected page size', async ({ page }) => {
  for (const [path, collection, name] of [
    ['board?prototype=legacy', 'tickets', 'Ticket每页条数'],
    ['sessions?role=ticket', 'session-bindings', 'Session 列表每页条数'],
    ['?view=internal-events', 'internal-events', '每页条数'],
  ]) {
    await page.goto('/console/' + path)
    const input = page.getByRole('combobox', { name })
    const size = collection === 'internal-events' ? '20' : '50'
    const read = page.waitForResponse(response => {
      const url = new URL(response.url())
      return url.pathname.endsWith('/' + collection) && url.searchParams.get('limit') === size
        && !url.searchParams.has('cursor')
    })
    await input.selectOption(size)
    expect((await read).status()).toBe(200)
    await expect(page).toHaveURL('/console/' + path)
    await page.reload()
    await expect(input).toHaveValue(size)
  }
})
