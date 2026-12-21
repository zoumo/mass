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
  await expect(flow.getByRole('alert')).toContainText('503')
  await expect(feed.getByRole('alert')).toHaveCount(0)
  await expect(items).toHaveCount(10)
  await flow.getByRole('button', { name: /重试/ }).click()
  await expect(lanes).toHaveCount(20)
  expect(reads).toEqual(['10/0', '10/10', '10/10'])
  await flow.getByRole('button', { name: /再看/ }).click()
  await expect(lanes).toHaveCount(40)
  await flow.getByRole('button', { name: /再看/ }).click()
  await expect(lanes).toHaveCount(43)
  await expect(items).toHaveCount(10)
  const cached = [...reads]
  for (const count of [20, 30, 40, 43]) {
    await feed.getByRole('button', { name: /加载更多/ }).click()
    await expect(items).toHaveCount(count)
  }
  expect(reads).toEqual(cached)
  await expect(feed.getByRole('combobox')).toHaveValue('10')
  await expect(flow.getByRole('combobox')).toHaveValue('20')
  await expect(feed.getByRole('button', { name: /加载更多/ })).toHaveCount(0)
  await expect(flow.locator('.flow-more')).toHaveCount(0)
  expect([await bounds(flow), await bounds(feed)]).toEqual(before)
  await reachEnd(flow.locator('.page-body'))
  await reachEnd(feed.locator('ol'))
  await feed.getByRole('combobox').selectOption('20')
  await expect(items).toHaveCount(20)
  await expect(lanes).toHaveCount(43)
  await feed.getByRole('combobox').selectOption('10')
  await expect(items).toHaveCount(10)
  await feed.getByRole('link', { name: '消息', exact: true }).click()
  await expect(items).toHaveCount(0)
  await page.goBack()
  await expect(items).toHaveCount(10)
  await expect(feed.getByRole('combobox')).toHaveValue('10')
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
  await expect(events.locator('li')).toHaveCount(1)
  await expect(sessions.getByRole('link')).toHaveCount(2)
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

const at = '2026-01-01T00:00:00Z'

for (const [sessions, replies, size] of [[40, 3, 3], [42, 20, 10]] as const) {
  test('Bento Ticket keeps visible replies when adding sessions in batches of ' + size, async ({ page }) => {
    await page.route('**/tickets/task?*', route => route.fulfill({ json: {
      id: 'task', title: 'Build', createdAt: at, status: 'active', currentSessionBindingId: size === 10 ? 's0' : undefined,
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
    await page.getByRole('button', { name: '暂停自动刷新' }).click()
    const flow = page.locator('.perspective-flow')
    const lanes = flow.locator('[data-flow-id]')
    await expect(page.locator('.ticket-sessions li')).toHaveCount(20)
    await expect(lanes).toHaveCount(3)
    if (size === 10) await flow.getByRole('combobox').selectOption('10')
    const total = 1 + sessions + replies
    let previous: string[] = []
    for (let count = size; ; count = Math.min(count + size, total)) {
      await expect(lanes).toHaveCount(count)
      const ids = await lanes.evaluateAll(rows => rows.map(row => row.getAttribute('data-flow-id')!))
      expect(ids.slice(0, 2)).toEqual(['task', 's0'])
      expect(ids.slice(0, previous.length)).toEqual(previous)
      expect(new Set(ids).size).toBe(count)
      if (count === 24 || count === 40 || count === 50) {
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

test('Bento Issue waits for delayed activity and restores independent windows after resizing', async ({ page }) => {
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
  await page.getByRole('button', { name: '暂停自动刷新' }).click()
  const flow = page.locator('.perspective-flow select')
  const lanes = page.locator('[data-flow-id]')
  const feed = page.locator('.issue-feed > li')
  await flow.selectOption('20')
  await expect(flow).toHaveValue('20')
  release()
  await expect(lanes).toHaveCount(20)
  expect(reads).toEqual(['10/0', '10/10'])
  await flow.selectOption('50')
  await expect(lanes).toHaveCount(50)
  await page.getByLabel('最近活动每页条数').selectOption('20')
  await expect(feed).toHaveCount(20)
  await expect(lanes).toHaveCount(50)
  await expect(flow).toHaveValue('50')
  expect(reads.slice(5)).toEqual(['20/0'])
  await page.reload()
  await expect(lanes).toHaveCount(50)
  await expect(feed).toHaveCount(20)
  await page.getByRole('region', { name: '活动流', exact: true }).getByRole('button', { name: /加载更多/ }).click()
  await expect(feed).toHaveCount(40)
  await flow.selectOption('3')
  await expect(lanes).toHaveCount(3)
  await expect(feed).toHaveCount(40)
  expect(reads.slice(6)).toEqual(['20/0', '20/20', '20/40'])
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
  await page.getByRole('button', { name: '暂停自动刷新' }).click()
  const flow = page.locator('.perspective-flow')
  await expect(flow.locator('.flow-more')).toBeDisabled()
  await flow.getByRole('combobox').selectOption('20')
  expect(cursors).toEqual([0])
  release()
  await expect(flow.locator('.flow-more')).toBeEnabled()
  expect(cursors).toEqual([0, 1, 2])
  await flow.locator('.flow-more').click()
  await expect(flow.locator('.flow-reply')).toHaveCount(1)
  await expect(flow.locator('.flow-session')).toHaveCount(1)
  await expect(flow.locator('.flow-more')).toHaveCount(0)
  expect(cursors).toEqual([0, 1, 2, 3])
})

test('Bento Router restores the flow when the recent message limit changes', async ({ page }) => {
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
  await page.goto('/console/router?limit=50')
  await page.getByRole('button', { name: '暂停自动刷新' }).click()
  const lanes = page.locator('[data-flow-id]')
  await page.getByLabel('Router 处理流程每页条数').selectOption('50')
  await expect(lanes).toHaveCount(50)
  await page.getByLabel('最近路由消息每页条数').selectOption('20')
  await expect(page.locator('.router-row')).toHaveCount(20)
  await expect(lanes).toHaveCount(50)
  expect(reads).toEqual(['50/0', '20/0'])
  await page.goBack()
  await expect(page.locator('.router-row')).toHaveCount(50)
  await expect(lanes).toHaveCount(50)
  await expect(page.getByLabel('最近路由消息每页条数')).toHaveValue('50')
})

function laneIds(flow: Locator) {
  return flow.locator('[data-flow-id]').evaluateAll(rows => rows.map(row => row.getAttribute('data-flow-id')!))
}

test('Bento Ticket keeps both continuations and an expanded reply across a smaller progress page', async ({ page }) => {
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
  await page.getByRole('button', { name: '暂停自动刷新' }).click()
  const flow = page.locator('.perspective-flow')
  const sessions = page.locator('.ticket-sessions li')
  const events = page.locator('.ticket-events > li')
  const eventSize = page.getByLabel('进展记录每页条数')
  const reply = flow.locator('[data-flow-id=r23] details')
  await expect(flow.locator('li')).toHaveCount(3)
  await eventSize.selectOption('50')
  await expect(events).toHaveCount(50)
  await flow.getByRole('combobox').selectOption('50')
  await expect(flow.locator('.flow-reply')).toHaveCount(29)
  const before = await laneIds(flow)
  expect(before.slice(0, 2)).toEqual(['task', 's0'])
  await reply.locator('summary').click()
  await expect(reply).toHaveAttribute('open', '')
  expect(reads).toHaveLength(3)
  await eventSize.selectOption('20')
  await expect(events).toHaveCount(20)
  await expect(sessions).toHaveCount(20)
  await expect(reply).toHaveAttribute('open', '')
  expect(await laneIds(flow)).toEqual(before)
  expect(reads.slice(3)).toEqual(['events/20/0'])
  await flow.locator('.flow-more').click()
  await expect(flow.locator('[data-flow-id]')).toHaveCount(100)
  expect((await laneIds(flow)).slice(0, 50)).toEqual(before)
  await expect(reply).toHaveAttribute('open', '')
  await expect(sessions).toHaveCount(20)
  await expect(events).toHaveCount(20)
  await flow.locator('.flow-more').click()
  await expect(flow.locator('[data-flow-id]')).toHaveCount(121)
  expect(new Set(await laneIds(flow)).size).toBe(121)
  await expect(flow.locator('.flow-more')).toHaveCount(0)
  expect(reads.slice(4)).toEqual(['sessions/20/20', 'sessions/20/40', 'events/50/50'])
  await flow.getByRole('combobox').selectOption('20')
  await flow.getByRole('combobox').selectOption('50')
  await expect(reply).toHaveAttribute('open', '')
  await page.reload()
  await expect(flow.locator('[data-flow-id]')).toHaveCount(50)
  expect(await laneIds(flow)).toEqual(before)
  await expect(sessions).toHaveCount(20)
  await expect(events).toHaveCount(20)
  expect(reads.slice(7).sort()).toEqual(['events/20/0', 'events/20/20', 'sessions/20/0'])
  await expect(flow.locator('.flow-more')).toHaveCount(1)
})

test('Bento Issue preserves representative lanes across out-of-order times, resizing and refresh', async ({ page }) => {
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
  await page.getByRole('button', { name: '暂停自动刷新' }).click()
  const flow = page.locator('.perspective-flow')
  const size = flow.getByRole('combobox')
  const expanded = flow.locator('[data-flow-id=e89] details')
  await size.selectOption('20')
  await expect(flow.locator('[data-flow-id]')).toHaveCount(20)
  let previous = await laneIds(flow)
  expect(previous.slice(0, 4)).toEqual(['e80', 'e81', 'e0', 'e1'])
  expect(previous[19]).toBe('e89')
  await expanded.locator('summary').click()
  await expect(expanded).toHaveAttribute('open', '')
  expect(reads).toEqual(['10/0'])
  for (const count of [40, 60, 80, 90]) {
    await flow.locator('.flow-more').click()
    await expect(flow.locator('[data-flow-id]')).toHaveCount(count)
    const ids = await laneIds(flow)
    expect(ids.slice(0, previous.length)).toEqual(previous)
    expect(new Set(ids).size).toBe(count)
    await expect(expanded).toHaveAttribute('open', '')
    previous = ids
  }
  await expect(page.locator('.issue-feed > li')).toHaveCount(10)
  await page.getByLabel('最近活动每页条数').selectOption('20')
  await expect(page.locator('.issue-feed > li')).toHaveCount(20)
  expect(await laneIds(flow)).toEqual(previous)
  await expect(expanded).toHaveAttribute('open', '')
  expect(reads.slice(-2)).toEqual(['10/80', '20/0'])
  await size.selectOption('3')
  await expect(flow.locator('[data-flow-id]')).toHaveCount(3)
  await size.selectOption('20')
  await expect(expanded).toHaveAttribute('open', '')
  await page.getByRole('link', { name: '消息', exact: true }).click()
  await expect(flow.locator('.flow-ticket')).toHaveCount(0)
  await expect(flow.locator('details[open]')).toHaveCount(0)
  await page.goBack()
  await expect(flow.locator('[data-flow-id]')).toHaveCount(20)
  expect(await laneIds(flow)).toEqual(previous.slice(0, 20))
  await expanded.locator('summary').click()
  rows[0] = { ...rows[0], id: 'fresh' }
  rows[2].title = 'Updated on poll'
  await page.getByRole('button', { name: '恢复自动刷新' }).click()
  await page.clock.fastForward(5000)
  await expect(flow.locator('[data-flow-id=e2]')).toContainText('Updated on poll')
  expect(await laneIds(flow)).toEqual(previous.slice(0, 20))
  await expect(expanded).toHaveAttribute('open', '')
  await page.getByRole('button', { name: '暂停自动刷新' }).click()
  await page.getByRole('button', { name: '刷新', exact: true }).click()
  await expect(flow.locator('[data-flow-id=fresh]')).toHaveCount(1)
  await expect(flow.locator('[data-flow-id=e0]')).toHaveCount(0)
})
