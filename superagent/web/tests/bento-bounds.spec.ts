import { expect, type Locator, type Page } from '@playwright/test'
import { observerTest as test } from './browser-fixtures'

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => sessionStorage.setItem('observer-paused', 'true'))
})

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

async function advance(flow: Locator, target: number) {
  const rows = flow.locator('[data-flow-id]')
  const start = await rows.count()
  for (let count = start; count < target; count += 3) {
    await flow.locator('.flow-more').click()
    await expect(rows).toHaveCount(Math.min(count + 3, target))
  }
}

test('Bento activity and flow share reads but retry and advance independently', async ({ page }, info) => {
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
  const detail = page.getByRole('region', { name: 'Issue 详情', exact: true })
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
    const layout = await detail.evaluate(node => {
      const viewport = node.getBoundingClientRect()
      const content = node.querySelector('article')!.getBoundingClientRect()
      return {
        right: viewport.right, contentWidth: content.width,
        startGutter: content.left - viewport.left, endGutter: viewport.left + node.clientWidth - content.right,
      }
    })
    const activity = await bounds(feed)
    const diagram = await bounds(flow)
    measurements.push({ width, height, workspace, layout, activity, diagram })
    expect(layout.right).toBe(width)
    expect(layout.contentWidth).toBeLessThanOrEqual(1624)
    expect(layout.startGutter).toBeGreaterThan(0)
    expect(layout.startGutter).toBeCloseTo(layout.endGutter, 0)
    expect(workspace[3]).toBeLessThanOrEqual(1128)
    expect(activity[3]).toBeCloseTo(Math.min(560, Math.max(280, height * 0.52)), 1)
    expect(diagram[3]).toBeCloseTo(Math.min(640, Math.max(420, height * 0.60)), 1)
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(width)
    await reachEnd(feed.locator('ol'))
    const more = feed.getByRole('button', { name: '加载更多活动' })
    await more.scrollIntoViewIfNeeded()
    await expect(more).toBeInViewport()
  }
  console.log(JSON.stringify(measurements))
  await info.attach('bounds', { body: JSON.stringify(measurements), contentType: 'application/json' })
  const before = [await bounds(flow), await bounds(feed)]
  await advance(flow, 9)
  await flow.locator('.flow-more').click()
  await expect(flow.getByRole('alert')).toContainText('503')
  await expect(feed.getByRole('alert')).toHaveCount(0)
  await expect(items).toHaveCount(10)
  await expect(lanes).toHaveCount(9)
  await flow.getByRole('button', { name: /重试/ }).click()
  await expect(lanes).toHaveCount(12)
  expect(reads).toEqual(['10/0', '10/10', '10/10'])
  await advance(flow, 43)
  await expect(items).toHaveCount(10)
  const cached = [...reads]
  for (const count of [20, 30, 40, 43]) {
    await feed.getByRole('button', { name: /加载更多/ }).click()
    await expect(items).toHaveCount(count)
  }
  expect(reads).toEqual(cached)
  await expect(page.getByLabel(/每页条数/)).toHaveCount(0)
  await expect(feed.getByRole('button', { name: /加载更多/ })).toHaveCount(0)
  await expect(flow.locator('.flow-more')).toHaveCount(0)
  expect([await bounds(flow), await bounds(feed)]).toEqual(before)
  await reachEnd(flow.locator('.page-body'))
  await reachEnd(feed.locator('ol'))
  await feed.getByRole('link', { name: '消息', exact: true }).click()
  await expect(items).toHaveCount(0)
  await page.goBack()
  await expect(items).toHaveCount(43)
  await expect(lanes).toHaveCount(43)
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
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.goto('/console/router?id=selected')
  const flow = page.getByRole('region', { name: 'Router 处理流程' })
  await expect(flow.locator('[data-flow-id]')).toHaveCount(3)
  await expect(flow).toHaveCSS('height', '342px')
  await advance(flow, 12)
  await expect(flow.getByRole('button', { name: /再看/ })).toHaveCount(0)
  await expect(page.getByLabel(/每页条数/)).toHaveCount(1)
  await expect.poll(() => sizes).toEqual(['20'])
  await page.setViewportSize({ width: 320, height: 420 })
  const history = page.getByRole('region', { name: '路由事件记录' })
  const panel = page.getByRole('region', { name: '最近路由消息' })
  await expect(history.locator('li')).toHaveCount(1)
  const before = [await bounds(history), await bounds(panel)]
  await history.getByRole('button', { name: '加载更多事件' }).click()
  await expect(history.locator('li')).toHaveCount(2)
  await reachEnd(history.locator('ol'))
  expect([await bounds(history), await bounds(panel)]).toEqual(before)
  expect(sizes).toEqual(['20', '20'])
  await page.getByRole('combobox', { name: '最近路由消息每页条数' }).selectOption('50')
  await expect(page).toHaveURL(/id=selected&limit=50/)
  await expect(history.locator('li')).toHaveCount(2)
  await expect(flow.locator('[data-flow-id]')).toHaveCount(12)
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
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.goto('/console/ticket?id=task')
  const flow = page.getByRole('region', { name: 'Ticket 进展流程' })
  const events = page.getByRole('region', { name: '进展记录' })
  await expect(events.locator('li')).toHaveCount(1)
  await expect(flow.locator('[data-flow-id]')).toHaveCount(3)
  await expect(flow).toHaveCSS('height', '540px')
  const before = await Promise.all([flow, events].map(bounds))
  await flow.getByRole('button', { name: /再看/ }).click()
  await expect(flow.locator('.flow-session')).toHaveCount(3)
  await flow.locator('.flow-more').click()
  await expect(flow.locator('.flow-reply')).toHaveCount(1)
  await expect(flow.locator('.flow-session')).toHaveCount(3)
  await expect(flow.locator('.flow-session').first()).toContainText('当前会话')
  await expect(events.locator('li')).toHaveCount(1)
  expect(await Promise.all([flow, events].map(bounds))).toEqual(before)
  await expect(page.getByLabel(/每页条数/)).toHaveCount(0)
  await events.getByRole('button', { name: '加载更早事件' }).click()
  await expect(events.locator('li')).toHaveCount(2)
  expect(reads.slice(2)).toEqual(['sessions/20', 'events/20'])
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
  await reachEnd(history.locator('.page-body'))
  const more = history.getByRole('button', { name: /加载更多/ })
  await more.click()
  await expect(items).toHaveCount(62)
  await expect(more).toHaveCount(0)
  await reachEnd(history.locator('.page-body'))
  await page.reload()
  await expect(items).toHaveCount(62)
  await expect(page.getByLabel(/每页条数/)).toHaveCount(0)
})

test('Bento Message restores the same drag and keyboard maximum and pages each path collection', async ({ page }) => {
  await page.setViewportSize({ width: 2560, height: 1800 })
  const reads: string[] = []
  await page.route(/\/(internal-events|tickets|outbox-messages)\?/, route => {
    const url = new URL(route.request().url())
    const query = url.searchParams
    if (!query.has('messageId')) return route.continue()
    const collection = url.pathname.split('/').pop()!
    const limit = Number(query.get('limit'))
    const start = Number(query.get('cursor'))
    reads.push([collection, limit, start].join('/'))
    const items = Array.from({ length: start ? 1 : limit }, (_, i) => ({
      id: 'id' + (i + start), event_id: 'event' + (i + start), kind: 'routed_message',
      sender: { kind: 'router' }, recipient: { kind: 'issue', issue_id: 'i' }, issueId: 'i',
      preview: 'receipt', status: 'sent',
    }))
    return route.fulfill({ json: { items, nextCursor: start ? '' : String(limit) } })
  })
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
  await expect(page.locator('.path-outbox details')).toHaveCount(6)
  reads.length = 0
  await page.reload()
  await expect(list).toHaveCSS('width', '560px')
  await page.setViewportSize({ width: 1024, height: 900 })
  await expect(list).toHaveCSS('width', '536px')
  await expect(page.getByRole('region', { name: '消息详情' })).toHaveCSS('width', '360px')
  await page.setViewportSize({ width: 1440, height: 900 })
  await expect(list).toHaveCSS('width', '560px')
  const path = page.getByRole('region', { name: '消息路径' })
  await expect(page.getByLabel(/每页条数/)).toHaveCount(0)
  const original = await bounds(path)
  for (const [name, collection, selector, limit] of [
    ['路由事件', 'internal-events', '[data-target-event]', 20],
    ['Ticket 引用', 'tickets', '.path-references li', 6],
    ['渠道回执', 'outbox-messages', '.path-outbox details', 6],
  ] as const) {
    const items = path.locator(selector)
    await expect(items).toHaveCount(limit)
    const more = path.getByRole('button', { name: '加载更多' + name })
    await more.scrollIntoViewIfNeeded()
    await expect(more).toBeInViewport()
    await more.click()
    await expect(items).toHaveCount(limit + 1)
    await expect(more).toHaveCount(0)
    expect(reads.filter(read => read.startsWith(collection + '/'))).toEqual([
      collection + '/' + limit + '/0', collection + '/' + limit + '/' + limit,
    ])
    expect(await bounds(path)).toEqual(original)
  }
})

for (const [name, path, endpoint, size, panel, selector, action] of [
  ['Sessions', 'sessions', 'session-bindings', 20, '.sessions-rows', '.sessions-row', '加载更多会话'],
  ['Message', 'message', 'trigger-messages', 50, '.object-list .object-scroll', '.message-row', '加载更多'],
  ['diagnostics', '?view=internal-events', 'internal-events', 50, '.diag-scroll', 'tbody tr', '加载更多'],
  ['manual board', 'board?prototype=legacy', 'tickets', 100, '.board-column-items', '.board-card-ticket', '加载更多 Ticket'],
] as const) {
  test('Bento ' + name + ' keeps fixed batches and reaches the last row', async ({ page }) => {
    await page.addInitScript(() => {
      const stale = { size: 100, shown: 100 }
      history.replaceState({ ...history.state, observerBatches: {
        'session-bindings?view=workspace&limit=20': stale,
        'messages?limit=50&preview=true&order=newest': stale,
        'internal-events?limit=50&preview=true&trace=true': stale,
        'tickets?limit=100&order=newest&preview=true': { size: 20, shown: 20 },
      } }, '')
    })
    const reads: number[] = []
    await page.route('**/issues?*', route => route.fulfill({ json: { items: [] } }))
    await page.route('**/' + endpoint + '?*', route => {
      const query = new URL(route.request().url()).searchParams
      if (query.has('messageId')) return route.continue()
      reads.push(Number(query.get('limit')))
      const start = Number(query.get('cursor'))
      const items = Array.from({ length: start ? 1 : size }, (_, i) => ({
        id: 'row' + (i + start), title: 'Record ' + (i + start), event_id: 'id' + (i + start),
        role: 'ticket', activityAt: at, createdAt: at, receivedAt: at, status: 'active',
        sender: { kind: 'ticket' }, recipient: { kind: 'issue' }, kind: 'ticket_reply',
        text: 'Message', source: 'dws', acceptance: 'accepted',
      }))
      return route.fulfill({ json: { items, nextCursor: start ? '' : String(size) } })
    })
    await page.goto('/console/' + path)
    const scroll = page.locator(panel)
    const rows = scroll.locator(selector)
    const more = page.getByRole('button', { name: action, exact: true })
    await expect(rows).toHaveCount(size)
    await expect(page.getByLabel(/每页条数/)).toHaveCount(0)
    if (name === 'Sessions') await expect(page.locator('.sessions-roles + .sessions-group')).toHaveCount(1)
    if (name === 'Message') await expect(page.locator('.object-list > .list-search:first-child')).toHaveCount(1)
    const card = name === 'diagnostics' ? page.locator('.diag-table-panel') : scroll
    const before = await bounds(card)
    await rows.last().scrollIntoViewIfNeeded()
    expect(await scroll.evaluate(el => el.scrollTop)).toBeGreaterThan(0)
    await more.scrollIntoViewIfNeeded()
    await expect(more).toBeInViewport()
    expect(reads).toEqual([size])
    await more.click()
    await expect(rows).toHaveCount(size + 1)
    await expect(more).toHaveCount(0)
    await expect(page.locator('.board-pagination')).toHaveCount(0)
    await rows.last().scrollIntoViewIfNeeded()
    await expect(rows.last()).toBeInViewport()
    expect(await bounds(card)).toEqual(before)
    expect(reads).toEqual([size, size])
    await page.reload()
    await expect(rows).toHaveCount(size + 1)
  })
}

const at = '2026-01-01T00:00:00Z'

for (const [sessions, replies] of [[40, 3], [42, 20]] as const) {
  const size = 3
  test('Bento Ticket keeps visible replies when adding sessions with ' + sessions + ' Sessions', async ({ page }) => {
    await page.route('**/tickets/task?*', route => route.fulfill({ json: {
      id: 'task', title: 'Build', createdAt: at, status: 'active', currentSessionBindingId: sessions === 42 ? 's0' : undefined,
    } }))
    await page.route('**/session-bindings?*', route => {
      const query = new URL(route.request().url()).searchParams
      const start = Number(query.get('cursor'))
      const end = start + Number(query.get('limit'))
      const rows = Array.from({ length: sessions }, (_, i) => ({ id: 's' + i, createdAt: at, state: 'ready' }))
      return route.fulfill({ json: { items: rows.slice(start, end), nextCursor: end < sessions ? String(end) : '' } })
    })
    await page.route('**/internal-events?*', route => route.fulfill({ json: {
      items: Array.from({ length: replies }, (_, i) => ({
        event_id: 'r' + i, kind: 'ticket_reply', createdAt: at, sender: { kind: 'ticket' }, recipient: { kind: 'issue' },
      })),
    } }))
    await page.goto('/console/ticket?id=task')
    const flow = page.locator('.perspective-flow')
    const lanes = flow.locator('[data-flow-id]')
    await expect(flow.locator('.flow-session').first()).toBeVisible()
    await expect(lanes).toHaveCount(3)
    const total = 1 + sessions + replies
    let previous: string[] = []
    for (let count = size; ; count = Math.min(count + size, total)) {
      await expect(lanes).toHaveCount(count)
      const ids = await lanes.evaluateAll(rows => rows.map(row => row.getAttribute('data-flow-id')!))
      expect(ids.slice(0, 2)).toEqual(['task', 's0'])
      expect(ids.slice(0, previous.length)).toEqual(previous)
      expect(new Set(ids).size).toBe(count)
      if (count === 24 || count === 39 || count === 51) {
        await expect(flow.locator('.flow-reply')).toHaveCount(Math.min(count - 21, replies))
      }
      previous = ids
      if (count === total) break
      await flow.locator('.flow-more').click()
    }
    await expect(flow.locator('.flow-reply')).toHaveCount(replies)
    await expect(flow.locator('.flow-more')).toHaveCount(0)
    await page.reload()
    await expect(lanes).toHaveCount(total)
    expect(await lanes.evaluateAll(rows => rows.map(row => row.getAttribute('data-flow-id')))).toEqual(previous)
  })
}

test('Bento Issue waits for delayed activity and restores independent windows after manual appends', async ({ page }) => {
  let release!: () => void
  const gate = new Promise<void>(resolve => { release = resolve })
  const reads: string[] = []
  await page.route('**/issues/slow', route => route.fulfill({ json: { id: 'slow', title: 'Slow', status: 'active', createdAt: at } }))
  await page.route('**/issues/slow/activity?*', async route => {
    const query = new URL(route.request().url()).searchParams
    const start = Number(query.get('cursor'))
    const limit = Number(query.get('limit'))
    await gate
    if (query.get('filter') !== 'all') return route.fulfill({ json: { items: [] } })
    reads.push(limit + '/' + start)
    const items = Array.from({ length: limit }, (_, i) => ({
      id: 'e' + (start + i), kind: 'ticket_reply', at, ticketId: 't', title: 'Activity', sender_kind: 'ticket', eventId: 'e' + (start + i),
    }))
    return route.fulfill({ json: { items, nextCursor: String(start + limit) } })
  })
  await page.goto('/console/issue?id=slow')
  const flow = page.locator('.perspective-flow')
  const lanes = page.locator('[data-flow-id]')
  const feed = page.locator('.issue-feed > li')
  await expect(lanes).toHaveCount(0)
  release()
  await expect(lanes).toHaveCount(3)
  expect(reads).toEqual(['10/0'])
  await advance(flow, 21)
  await expect(feed).toHaveCount(10)
  const more = page.getByRole('button', { name: '加载更多活动' })
  await more.click()
  await expect(feed).toHaveCount(20)
  await expect(lanes).toHaveCount(21)
  expect(reads).toEqual(['10/0', '10/10', '10/20'])
  await page.reload()
  await expect(lanes).toHaveCount(21)
  await expect(feed).toHaveCount(20)
  await more.click()
  await expect(feed).toHaveCount(30)
  expect(reads.slice(3)).toEqual(['10/0', '10/10', '10/20'])
})

test('Bento Trace keeps the last Span inside the waterfall on tall screens', async ({ page }) => {
  const traceId = 'a'.repeat(32)
  const spans = Array.from({ length: 60 }, (_, i) => ({
    id: (i + 1).toString(16).padStart(16, '0'), name: 'span' + i, service: 'core', offsetUs: i * 100, durationUs: 90, status: 0,
  }))
  await page.route('**/telemetry/traces/**', route => route.fulfill({ json: { traceId, startedAt: at, truncated: false, spans } }))
  await page.setViewportSize({ width: 2560, height: 1800 })
  await page.goto('/console/trace?id=' + traceId)
  await page.getByRole('separator', { name: '调整 Span 面板宽度' }).press('End')
  await expect(page.locator('.span-details')).toHaveCSS('width', '420px')
  const last = page.locator('.waterfall-row').last()
  await expect(last).toContainText('span59')
  const positions = await page.locator('.waterfall-rows').evaluate(rows => {
    rows.scrollTop = rows.scrollHeight
    return [rows.parentElement!, rows, rows.lastElementChild!].map(node => node.getBoundingClientRect().bottom)
  })
  console.log('Trace bottoms', positions)
  expect(positions[2]).toBeLessThanOrEqual(positions[0] + 1)
  await last.locator('.span-name').click()
  await expect(page.locator('.span-details')).toContainText('span59')
})

test('Bento Message path displays every Markdown paragraph in the routing reason', async ({ page }) => {
  const row = { event_id: 'e', kind: 'routed_message', sender: { kind: 'router' }, recipient: { kind: 'issue', issue_id: 'i' },
    internal_info: '**第一段** 这是路由说明，描述为什么把这个消息分配给这个任务。\n\n第二段\n\n第三段' }
  await page.route('**/trigger-messages/m?*', route => route.fulfill({ json: { id: 'm', text: 'hi' } }))
  await page.route('**/internal-events?*', route => route.fulfill({ json: { items: [row] } }))
  await page.route('**/internal-events/e?*', route => route.fulfill({ json: row }))
  await page.goto('/console/message?id=m')
  await page.locator('[data-event-id=e]').click()
  const paragraphs = page.locator('.path-fields dd:has(strong) p')
  await expect(paragraphs).toHaveCount(3)
  for (const width of [1440, 390, 320]) {
    await page.setViewportSize({ width, height: 800 })
    const rects = await paragraphs.evaluateAll(nodes => nodes.map(node => {
      const { width, top, bottom } = node.getBoundingClientRect()
      return { width, top, bottom }
    }))
    console.log('Message', width, rects)
    for (const [index, rect] of rects.entries()) {
      expect(rect.width).toBeGreaterThan(0)
      if (index) expect(rect.top).toBeGreaterThanOrEqual(rects[index - 1].bottom)
      await paragraphs.nth(index).scrollIntoViewIfNeeded()
      await expect(paragraphs.nth(index)).toBeInViewport()
    }
  }
})

test('Bento Ticket waits for both sources and pauses a sparse event stream', async ({ page }) => {
  let release!: () => void
  const gate = new Promise<void>(resolve => { release = resolve })
  const cursors: number[] = []
  await page.route('**/tickets/task?*', route => route.fulfill({ json: {
    id: 'task', title: 'Build', createdAt: at, status: 'active', currentSessionBindingId: 's',
  } }))
  await page.route('**/session-bindings?*', async route => {
    await gate
    return route.fulfill({ json: { items: [{ id: 's', createdAt: at, state: 'ready' }] } })
  })
  await page.route('**/internal-events?*', route => {
    const start = Number(new URL(route.request().url()).searchParams.get('cursor'))
    cursors.push(start)
    const reply = start === 3
    const row = { event_id: 'e' + start, kind: reply ? 'ticket_reply' : 'ticket_created',
      createdAt: at, sender: { kind: 'ticket' }, recipient: { kind: 'issue' } }
    return route.fulfill({ json: { items: [row], nextCursor: reply ? '' : String(start + 1) } })
  })
  await page.goto('/console/ticket?id=task')
  const flow = page.locator('.perspective-flow')
  await expect(flow.locator('.flow-more')).toBeDisabled()
  await expect.poll(() => cursors).toEqual([0])
  release()
  await expect(flow.locator('.flow-more')).toBeEnabled()
  for (const cursor of [1, 2]) {
    await flow.locator('.flow-more').click()
    await expect.poll(() => cursors.length).toBe(cursor + 1)
    await expect(flow.locator('.flow-more')).toBeEnabled()
  }
  expect(cursors).toEqual([0, 1, 2])
  await flow.locator('.flow-more').click()
  await expect(flow.locator('.flow-reply')).toHaveCount(1)
  await expect(flow.locator('.flow-session')).toHaveCount(1)
  await expect(flow.locator('.flow-more')).toHaveCount(0)
  expect(cursors).toEqual([0, 1, 2, 3])
})

async function mockRouterPages(page: Page) {
  const reads: string[] = []
  await page.route('**/trigger-messages?*', route => {
    const query = new URL(route.request().url()).searchParams
    const start = Number(query.get('cursor'))
    const limit = Number(query.get('limit'))
    reads.push(limit + '/' + start)
    const items = Array.from({ length: limit }, (_, i) => ({
      id: 'm' + (start + i), text: 'Message', targets: [], activityAt: at, routing: { state: 'pending' },
    }))
    return route.fulfill({ json: { items, nextCursor: String(start + limit) } })
  })
  return reads
}

for (const [limit, other, visible] of [[50, 20, 51], [20, 50, 30], [20, 50, 3]] as const) {
  test(`Bento Router restores only cached pages consumed by ${visible} lanes at limit ${limit}`, async ({ page }) => {
    const reads = await mockRouterPages(page)
    await page.goto('/console/router?limit=' + limit)
    const flow = page.locator('.perspective-flow')
    const lanes = flow.locator('[data-flow-id]')
    const rows = page.locator('.router-row')
    const size = page.getByLabel('最近路由消息每页条数')
    await expect(lanes).toHaveCount(3)
    await page.getByRole('button', { name: '加载更多消息' }).click()
    await expect(rows).toHaveCount(limit * 2)
    await expect(lanes).toHaveCount(3)
    await advance(flow, visible)
    const ids = await laneIds(flow)
    await expect(rows).toHaveCount(limit * 2)
    const first = limit + '/0'
    const second = limit + '/' + limit
    expect(reads).toEqual([first, second])

    await size.selectOption(String(other))
    await expect(rows).toHaveCount(other)
    await size.selectOption(String(limit))
    await expect(rows).toHaveCount(limit)
    expect(await laneIds(flow)).toEqual(ids)
    expect(reads).toEqual([first, second, other + '/0'])

    reads.length = 0
    await page.reload()
    await expect(rows).toHaveCount(limit)
    await expect(lanes).toHaveCount(visible)
    expect(await laneIds(flow)).toEqual(ids)
    expect(reads).toEqual(visible > limit ? [first, second] : [first])
  })
}

test('Bento Router shares sparse flow pages with the list and retries the same cursor', async ({ page }) => {
  const reads: string[] = []
  const message = { id: 'm', text: 'Message', activityAt: at, routing: { state: 'routed' },
    targets: ['a', 'b', 'c'].map(id => ({ id, issueId: id, sender: 'router', status: 'sent' })) }
  await page.route('**/internal-events?*', route => route.fulfill({ json: { items: [] } }))
  await page.route('**/trigger-messages?*', route => {
    const cursor = new URL(route.request().url()).searchParams.get('cursor') || ''
    reads.push(cursor)
    if (!cursor) return route.fulfill({ json: { items: [], nextCursor: 'targets' } })
    if (cursor === 'targets') return route.fulfill({ json: { items: [message], nextCursor: 'last' } })
    if (reads.length === 3) return route.fulfill({ status: 503 })
    return route.fulfill({ json: { items: [{ ...message, id: 'other', targets: [], routing: { state: 'pending' } }] } })
  })
  await page.goto('/console/router')
  const flow = page.locator('.perspective-flow')
  const more = flow.locator('.flow-more')
  const rows = page.locator('.router-row')
  await more.click()
  await expect(flow.locator('li')).toHaveCount(3)
  expect(reads).toEqual(['', 'targets'])
  await flow.locator('summary').first().click()
  await more.click()
  await expect(flow.getByRole('alert')).toContainText('503')
  await more.click()
  await expect(flow.locator('li')).toHaveCount(4)
  const ids = ['a', 'b', 'c', 'other-outcome']
  expect(await laneIds(flow)).toEqual(ids)
  await expect(rows).toHaveCount(0)
  const load = page.getByRole('button', { name: '加载更多消息' })
  await load.click()
  await expect(rows).toHaveCount(1)
  await load.click()
  await expect(rows).toHaveCount(2)
  await expect(flow.locator('details').first()).toHaveAttribute('open', '')
  expect(reads).toEqual(['', 'targets', 'last', 'last'])
  await rows.first().locator('.router-toggle').click()
  await expect(flow.locator('li')).toHaveCount(3)
  expect(await laneIds(flow)).toEqual(ids.slice(0, 3))
  await page.goBack()
  await expect(flow.locator('li')).toHaveCount(4)
  expect(await laneIds(flow)).toEqual(ids)
  await page.goForward()
  await expect(flow.locator('li')).toHaveCount(3)
  expect(await laneIds(flow)).toEqual(ids.slice(0, 3))
  expect(reads).toHaveLength(4)
})

test('Bento Router restores the flow when the recent message limit changes', async ({ page }) => {
  const reads = await mockRouterPages(page)
  await page.goto('/console/router?limit=50')
  const lanes = page.locator('[data-flow-id]')
  const flow = page.locator('.perspective-flow')
  await expect(lanes).toHaveCount(3)
  await advance(flow, 48)
  const before = await laneIds(flow)
  const details = lanes.nth(23).locator('details')
  await details.locator('summary').click()
  await expect(details).toHaveAttribute('open', '')
  await page.getByLabel('最近路由消息每页条数').selectOption('20')
  await expect(page.locator('.router-row')).toHaveCount(20)
  expect(await laneIds(flow)).toEqual(before)
  await expect(details).toHaveAttribute('open', '')
  expect(reads).toEqual(['50/0', '20/0'])
  await advance(flow, 51)
  await expect(page.locator('.router-row')).toHaveCount(20)
  expect(reads.at(-1)).toBe('50/50')
  const continued = await laneIds(flow)
  await page.reload()
  await expect(page.locator('.router-row')).toHaveCount(20)
  await expect(lanes).toHaveCount(51)
  expect(await laneIds(flow)).toEqual(continued)
  await page.goBack()
  await expect(page.locator('.router-row')).toHaveCount(50)
  expect((await laneIds(flow)).slice(0, 48)).toEqual(before)
  await expect(page.getByLabel('最近路由消息每页条数')).toHaveValue('50')
})

function laneIds(flow: Locator) {
  return flow.locator('[data-flow-id]').evaluateAll(rows => rows.map(row => row.getAttribute('data-flow-id')!))
}

test('Bento Ticket keeps both continuations and an expanded reply during list and flow appends', async ({ page }) => {
  const reads: string[] = []
  await page.route('**/tickets/task?*', route => route.fulfill({ json: {
    id: 'task', title: 'Build', createdAt: at, status: 'active', currentSessionBindingId: 's0',
  } }))
  await page.route(/\/(session-bindings|internal-events)\?/, route => {
    const url = new URL(route.request().url())
    const sessions = url.pathname.endsWith('/session-bindings')
    const start = Number(url.searchParams.get('cursor'))
    const limit = Number(url.searchParams.get('limit'))
    reads.push([sessions ? 'sessions' : 'events', limit, start].join('/'))
    const rows = Array.from({ length: 60 }, (_, i) => sessions
      ? { id: 's' + i, createdAt: at, state: 'ready' }
      : { event_id: 'r' + i, kind: 'ticket_reply', createdAt: at, sender: { kind: 'ticket' }, recipient: { kind: 'issue' } })
    const end = start + limit
    return route.fulfill({ json: { items: rows.slice(start, end), nextCursor: end < rows.length ? String(end) : '' } })
  })
  await page.goto('/console/ticket?id=task')
  const flow = page.locator('.perspective-flow')
  const sessions = flow.locator('.flow-session')
  const events = page.locator('.ticket-events > li')
  const reply = flow.locator('[data-flow-id=r23] details')
  await expect(flow.locator('li')).toHaveCount(3)
  await expect(page.getByLabel(/每页条数/)).toHaveCount(0)
  await expect(events).toHaveCount(20)
  await reachEnd(page.locator('.ticket-events'))
  await page.getByRole('button', { name: '加载更早事件' }).click()
  await expect(events).toHaveCount(40)
  await advance(flow, 51)
  await expect(flow.locator('.flow-reply')).toHaveCount(30)
  const before = await laneIds(flow)
  expect(before.slice(0, 2)).toEqual(['task', 's0'])
  await reply.locator('summary').click()
  await expect(reply).toHaveAttribute('open', '')
  expect(reads).toHaveLength(3)
  await expect(sessions).toHaveCount(20)
  await advance(flow, 63)
  await expect(sessions).toHaveCount(22)
  expect((await laneIds(flow)).slice(0, 51)).toEqual(before)
  await expect(reply).toHaveAttribute('open', '')
  await expect(events).toHaveCount(40)
  await advance(flow, 121)
  expect((await laneIds(flow)).slice(0, 51)).toEqual(before)
  expect(new Set(await laneIds(flow)).size).toBe(121)
  await expect(reply).toHaveAttribute('open', '')
  await expect(events).toHaveCount(40)
  await expect(sessions).toHaveCount(60)
  expect(reads.slice(2)).toEqual(['events/20/20', 'sessions/20/20', 'sessions/20/40', 'events/20/40'])
  await expect(flow.locator('.flow-more')).toHaveCount(0)
  await page.reload()
  await expect(flow.locator('[data-flow-id]')).toHaveCount(121)
  expect((await laneIds(flow)).slice(0, 51)).toEqual(before)
  await expect(sessions).toHaveCount(60)
  await expect(events).toHaveCount(40)
})

test('Bento Issue preserves representative lanes across out-of-order times, appends and refresh', async ({ page }) => {
  test.setTimeout(60_000)
  const reads: string[] = []
  const rows = Array.from({ length: 90 }, (_, i) => ({
    id: 'e' + i, seq: 1000 - i, at: new Date(Date.parse(at) + (i % 3) * 1000).toISOString(),
    title: 'Row ' + i, ticketId: 'task', eventId: 'event' + i, sender_kind: 'ticket',
    kind: i < 80 ? (i === 1 ? 'ticket_created' : 'ticket_reply') : (i === 81 ? 'route_request' : 'routed_message'),
  }))
  await page.route('**/issues/mixed', route => route.fulfill({ json: { id: 'mixed', title: 'Mixed', status: 'active', createdAt: at } }))
  await page.route('**/tickets?*', route => route.fulfill({ json: { items: [] } }))
  await page.route('**/internal-events/*', route => route.fulfill({ json: { internal_info: 'Delivery details' } }))
  await page.route('**/issues/mixed/activity?*', route => {
    const query = new URL(route.request().url()).searchParams
    const start = Number(query.get('cursor'))
    const limit = Number(query.get('limit'))
    const end = start + limit
    const filter = query.get('filter')
    const source = filter === 'message' ? rows.slice(80) : filter === 'ticket' ? rows.slice(0, 80) : rows
    if (filter === 'all') reads.push(limit + '/' + start)
    return route.fulfill({ json: { items: source.slice(start, end), nextCursor: end < source.length ? String(end) : '' } })
  })
  await page.clock.install()
  await page.goto('/console/issue?id=mixed')
  const flow = page.locator('.perspective-flow')
  const expanded = flow.locator('[data-flow-id=e89] details')
  await expect(flow.locator('[data-flow-id]')).toHaveCount(3)
  await advance(flow, 21)
  let previous = await laneIds(flow)
  expect(previous.slice(0, 4)).toEqual(['e80', 'e81', 'e0', 'e1'])
  expect(previous[19]).toBe('e89')
  await expanded.locator('summary').click()
  await expect(expanded).toHaveAttribute('open', '')
  expect(reads).toEqual(['10/0', '10/10'])
  for (let count = 24; count <= 90; count += 3) {
    await flow.locator('.flow-more').click()
    await expect(flow.locator('[data-flow-id]')).toHaveCount(count)
    const ids = await laneIds(flow)
    expect(ids.slice(0, previous.length)).toEqual(previous)
    expect(new Set(ids).size).toBe(count)
    await expect(expanded).toHaveAttribute('open', '')
    previous = ids
  }
  await flow.locator('.flow-more').click()
  await expect(flow.locator('.flow-more')).toHaveCount(0)
  expect(await laneIds(flow)).toEqual(previous)
  await expect(page.locator('.issue-feed > li')).toHaveCount(10)
  await page.getByRole('button', { name: '加载更多活动' }).click()
  await expect(page.locator('.issue-feed > li')).toHaveCount(20)
  expect(await laneIds(flow)).toEqual(previous)
  await expect(expanded).toHaveAttribute('open', '')
  expect(reads.at(-1)).toBe('10/80')
  await page.getByRole('link', { name: '消息', exact: true }).click()
  await expect(flow.locator('.flow-ticket')).toHaveCount(0)
  await expect(flow.locator('details[open]')).toHaveCount(0)
  await page.goBack()
  await expect(flow.locator('[data-flow-id]')).toHaveCount(90)
  expect(await laneIds(flow)).toEqual(previous)
  await expanded.locator('summary').click()
  rows[0] = { ...rows[0], id: 'fresh' }
  rows[2].title = 'Updated on poll'
  await page.getByRole('button', { name: '恢复自动刷新' }).click()
  await expect(page.getByRole('button', { name: '暂停自动刷新' })).toBeVisible()
  await page.clock.fastForward(5000)
  await expect(flow.locator('[data-flow-id=e2]')).toContainText('Updated on poll')
  expect(await laneIds(flow)).toEqual(previous)
  await expect(expanded).toHaveAttribute('open', '')
  await page.getByRole('button', { name: '暂停自动刷新' }).click()
  await page.getByRole('button', { name: '刷新', exact: true }).click()
  await expect(flow.locator('[data-flow-id=fresh]')).toHaveCount(1)
  await expect(flow.locator('[data-flow-id=e0]')).toHaveCount(0)
})

test('Bento Router replaces obsolete decisions and targets for a selected message', async ({ page }) => {
  let target = ''
  await page.route('**/trigger-messages?*', route => route.fulfill({ json: { items: [{
    id: 'chosen', text: 'Chosen', activityAt: at, routing: { state: target ? 'routed' : 'pending' },
    targets: target ? [{ id: target, issueId: target, status: 'sent', sender: 'router' }] : [],
  }, { id: 'other', text: 'Other', activityAt: at, routing: { state: 'pending' }, targets: [] }] } }))
  await page.route('**/internal-events?*', route => route.fulfill({ json: { items: [] } }))
  await page.clock.install()
  await page.goto('/console/router?id=chosen')
  const flow = page.locator('.perspective-flow')
  await expect(flow.locator('[data-flow-id=chosen-outcome]')).toBeVisible()
  target = 'first'
  await page.getByRole('button', { name: '刷新', exact: true }).click()
  await expect(page.locator('.router-row.expanded')).toContainText(target)
  expect(await laneIds(flow)).toEqual([target])
  target = 'second'
  await page.getByRole('button', { name: '恢复自动刷新' }).click()
  await page.clock.fastForward(5000)
  await expect(page.locator('.router-row.expanded')).toContainText(target)
  expect(await laneIds(flow)).toEqual([target])
})

test('Bento Ticket completes a manual refresh requested during a continuation', async ({ page }) => {
  const started = Promise.withResolvers<void>()
  const release = Promise.withResolvers<void>()
  let reads = 0
  await page.route('**/tickets/task?*', route => route.fulfill({ json: {
    id: 'task', title: 'Build', createdAt: at, status: 'active', currentSessionBindingId: 's0',
  } }))
  await page.route('**/internal-events?*', route => route.fulfill({ json: { items: [] } }))
  await page.route('**/session-bindings?*', async route => {
    const older = new URL(route.request().url()).searchParams.has('cursor')
    if (older) {
      started.resolve()
      await release.promise
    } else reads++
    const items = (older ? ['s2', 's3', 's4', 's5'] : ['s0', 's1']).map(id => ({ id, createdAt: at, state: 'ready' }))
    await route.fulfill({ json: { items, nextCursor: older ? '' : 'next' } })
  })
  await page.goto('/console/ticket?id=task')
  const flow = page.locator('.perspective-flow')
  await expect(flow.locator('li')).toHaveCount(3)
  await flow.locator('.flow-more').click()
  await started.promise
  await page.getByRole('button', { name: '刷新', exact: true }).click()
  release.resolve()
  await expect(flow.locator('li')).toHaveCount(6)
  await expect(flow.locator('.flow-more')).toBeEnabled()
  expect(reads).toBe(2)
  await flow.locator('.flow-more').click()
  await expect(flow.locator('li')).toHaveCount(7)
})
