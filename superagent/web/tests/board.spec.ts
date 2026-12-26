import { expect, test, type Locator } from '@playwright/test'
import { lanePath, laneQuery, mockBoard } from './board-fixture'

const createdAt = '2026-12-01T12:00:00Z'
const issue = { id: 'i-1', title: 'Check the release', status: 'active', createdAt }
const ticket = { id: 't-1', title: 'Build the app', status: 'blocked', issueId: issue.id, createdAt }

function rows(status: string, count: number) {
  return Array.from({ length: count }, (_, index) => ({
    ...ticket, id: status + '-' + index, title: status + ' ' + index, status,
  }))
}

const bottom = (lane: Locator) => lane.locator('.lane-items').evaluate(node => { node.scrollTop = node.scrollHeight })

test('manual refresh and polling recover a failed lane after a paused Sessions visit', async ({ page }) => {
  await page.clock.install()
  let revision = '1'
  let reads = 0
  await mockBoard(page, () => ({ issues: [{ ...issue, title: revision === '1' ? 'Manual refresh' : 'Polling resumed' }] }), {
    revision: () => revision,
    async beforeLane(route, query) {
      if (query.get('status') === 'active' && ++reads === 1) {
        await route.fulfill({ status: 503 })
        return true
      }
    },
  })
  await page.route('**/apis/core/v1/session-bindings?*', route => route.fulfill({ json: { items: [] } }))
  await page.goto('/console/sessions')
  const rail = page.getByLabel('主导航')
  await rail.getByRole('button', { name: '暂停自动刷新' }).click()
  await rail.getByRole('link', { name: '看板', exact: true }).click()
  const board = page.getByLabel('Issue 与 Ticket 看板')
  await expect(board.getByRole('alert')).toContainText('503')
  await page.clock.fastForward(11000)
  expect(reads).toBe(1)
  await rail.getByRole('button', { name: '刷新', exact: true }).click()
  await expect(board.getByText('Manual refresh')).toBeVisible()
  await expect(page.getByRole('alert')).toHaveCount(0)
  await expect(board.getByRole('region')).toHaveCount(4)
  await rail.getByRole('button', { name: '恢复自动刷新' }).click()
  revision = '2'
  await page.clock.fastForward(5000)
  await expect(board.getByText('Polling resumed')).toBeVisible()
})

test('only the scrolled lane continues, preserves its cursor on failure and skips unchanged refreshes', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.clock.install()
  const requests: string[] = []
  const tickets = [...rows('active', 101), ...rows('blocked', 51)]
  let fail = true
  await mockBoard(page, () => ({ tickets }), {
    async beforeLane(route, query) {
      requests.push(query.get('status') + ':' + (query.get('cursor') || 'first'))
      if (query.get('cursor') && fail) {
        fail = false
        await route.fulfill({ status: 503 })
        return true
      }
    },
  })
  await page.goto('/console/')
  const board = page.getByLabel('Issue 与 Ticket 看板')
  const active = board.getByRole('region', { name: '进行中' })
  const blocked = board.getByRole('region', { name: '已阻塞' })
  await expect(board.locator('header')).toHaveText(['进行中101', '已阻塞51', '已完成0', '已取消0'])
  await expect(active.getByRole('link')).toHaveCount(50)
  await expect(blocked.getByRole('link')).toHaveCount(50)
  await expect(active.getByRole('link').first()).toContainText('属于 ' + issue.id)
  const poll = page.waitForResponse('**/apis/core/v1/board/revision')
  await page.clock.fastForward(5000)
  await poll
  expect(requests.sort()).toEqual(['active:first', 'blocked:first', 'canceled:first', 'completed:first', 'pending:first'])
  await bottom(active)
  await expect(active.getByRole('alert')).toContainText('503')
  await expect(active.getByRole('link')).toHaveCount(50)
  await active.getByRole('button', { name: '重试进行中' }).click()
  await expect(active.getByRole('link')).toHaveCount(100)
  await bottom(active)
  await expect(active.getByRole('link')).toHaveCount(101)
  const hrefs = await active.getByRole('link').evaluateAll(cards => cards.map(card => card.getAttribute('href')))
  expect(hrefs).toEqual(rows('active', 101).map(row => '/console/ticket?id=' + row.id))
  await expect(blocked.getByRole('link')).toHaveCount(50)
  await expect(blocked.locator('.lane-items')).toHaveJSProperty('scrollTop', 0)
  expect(requests.slice(5)).toEqual(['active:initial/+50', 'active:initial/+50', 'active:initial/+100'])
})

test('a queued lane continuation runs before another slow revision poll', async ({ page }) => {
  await page.clock.install()
  await page.addInitScript(() => {
    const NativeIntersectionObserver = window.IntersectionObserver
    window.IntersectionObserver = class extends NativeIntersectionObserver {
      constructor(callback: IntersectionObserverCallback, options?: IntersectionObserverInit) {
        super((entries, observer) => {
          callback.call(observer, entries, observer)
          for (const entry of entries) {
            if (entry.isIntersecting && entry.target.matches('.lane-sentinel')) {
              entry.target.setAttribute('data-test-intersected', 'true')
            }
          }
        }, options)
      }
    }
  })
  const firstPoll = Promise.withResolvers<void>()
  const releaseFirst = Promise.withResolvers<void>()
  const releaseLater = Promise.withResolvers<void>()
  const reads: string[] = []
  let polls = 0
  await mockBoard(page, () => ({ tickets: rows('active', 101) }), {
    beforeLane(_route, query) {
      if (query.get('cursor')) reads.push('continuation')
    },
  })
  await page.route('**/apis/core/v1/board/revision', async route => {
    reads.push('revision')
    if (++polls === 1) {
      firstPoll.resolve()
      await releaseFirst.promise
    } else {
      await releaseLater.promise
    }
    await route.fulfill({ json: { revision: 'initial' } })
  })
  try {
    await page.goto('/console/board')
    const lane = page.getByRole('region', { name: '进行中' })
    const cards = lane.getByRole('link')
    await expect(cards).toHaveCount(50)
    await page.clock.fastForward(5000)
    await firstPoll.promise
    await bottom(lane)
    // Advancing the clock does not wait for native intersection delivery.
    await expect(lane.locator('.lane-sentinel')).toHaveAttribute('data-test-intersected', 'true')
    await page.clock.runFor(16000)
    expect(reads).toEqual(['revision'])
    releaseFirst.resolve()
    await expect(cards).toHaveCount(100)
    await expect.poll(() => reads).toEqual(['revision', 'continuation', 'revision'])
  } finally {
    releaseFirst.resolve()
    releaseLater.resolve()
  }
})

test('an underfilled lane follows cursors until it fills or exhausts them', async ({ page }) => {
  await page.route(lanePath, route => {
    const query = laneQuery(route)
    const active = query.get('status') === 'active'
    const cursor = query.get('cursor')
    return route.fulfill({ json: {
      revision: '1', total: active ? 2 : 0, baseTotal: active ? 2 : 0,
      items: active ? [{ ...issue, type: 'issue', ticketCount: 0, completedTickets: 0, id: cursor || issue.id }] : [],
      nextCursor: active && !cursor ? 'second' : '',
    } })
  })
  await page.goto('/console/board')
  const active = page.getByRole('region', { name: '进行中' })
  await expect(active.getByRole('link')).toHaveCount(2)
  await expect(active.locator('time')).toHaveCount(2)
})

test('a failed initial read leaves counts incomplete and allows another lane to continue', async ({ page }) => {
  const tickets = rows('active', 51)
  let fail = true
  await mockBoard(page, () => ({ tickets }), {
    async beforeLane(route, query) {
      if (fail && query.get('status') === 'blocked') {
        await route.fulfill({ status: 503 })
        return true
      }
    },
  })
  await page.goto('/console/board?search=active')
  const board = page.getByLabel('Issue 与 Ticket 看板')
  const active = board.getByRole('region', { name: '进行中' })
  const blocked = board.getByRole('region', { name: '已阻塞' })
  await expect(blocked.getByRole('alert')).toContainText('503')
  await expect(page.getByRole('search').locator('output')).toBeEmpty()
  await bottom(active)
  await expect(active.getByRole('link')).toHaveCount(51)
  fail = false
  await blocked.getByRole('button', { name: '重试已阻塞' }).click()
  await expect(page.getByRole('search').getByRole('status')).toHaveText('51 / 51 项')
  await expect(active.getByRole('link')).toHaveCount(51)
})

test('filter reset and detail navigation restore a deep lane and preserve its position', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 415 })
  const tickets = rows('completed', 102)
  await mockBoard(page, () => ({ tickets }))
  await page.route('**/apis/core/v1/tickets/*', route => route.fulfill({ json: tickets[65] }))
  await page.goto('/console/board')
  const board = page.getByLabel('Issue 与 Ticket 看板')
  const lane = board.getByRole('region', { name: '已完成' })
  await expect(lane.getByRole('link')).toHaveCount(50)
  await expect(lane.locator('header')).toHaveText('已完成102')
  await bottom(lane)
  await expect(lane.getByRole('link')).toHaveCount(100)
  const selected = lane.getByRole('link', { name: /completed 65/ })
  await selected.scrollIntoViewIfNeeded()
  const offsets = () => board.evaluate(node => [
    node.scrollLeft, node.closest('.board-viewport')!.scrollTop,
    ...Array.from(node.querySelectorAll('.lane-items'), list => list.scrollTop),
  ])
  const input = page.getByRole('searchbox')
  await input.evaluate(node => node.focus({ preventScroll: true }))
  const beforeSearch = await offsets()
  await input.fill('completed 1')
  await expect(page.getByRole('search').getByRole('status')).toHaveText('13 / 102 项')
  await input.press('Escape')
  await expect(lane.getByRole('link')).toHaveCount(100)
  await expect.poll(offsets).toEqual(beforeSearch)
  await selected.click()
  await expect(page).toHaveURL('/console/ticket?id=completed-65')
  await page.getByRole('link', { name: '返回看板' }).click()
  await expect(selected).toBeFocused()
  await expect(selected).toBeInViewport({ ratio: 1 })
  await expect(lane.getByRole('link')).toHaveCount(100)
  await page.reload()
  await expect(selected).toBeFocused()
  await expect(lane.getByRole('link')).toHaveCount(100)
})

test('clearing a pending search restores the depth and scroll position of the cached lane', async ({ page }) => {
  const tickets = rows('active', 101)
  const started = Promise.withResolvers<void>()
  const release = Promise.withResolvers<void>()
  const pending = new Set<string>()
  await mockBoard(page, () => ({ tickets }), {
    async beforeLane(_route, query) {
      if (!query.get('search')) return
      pending.add(query.get('status')!)
      if (pending.size === 5) started.resolve()
      await release.promise
    },
  })
  await page.goto('/console/board')
  const lane = page.getByRole('region', { name: '进行中' })
  const cards = lane.getByRole('link')
  await expect(cards).toHaveCount(50)
  await bottom(lane)
  await expect(cards).toHaveCount(100)
  const selected = cards.filter({ hasText: 'active 65' })
  await selected.scrollIntoViewIfNeeded()
  const scrollTop = () => lane.locator('.lane-items').evaluate(node => node.scrollTop)
  const offset = await scrollTop()
  expect(offset).toBeGreaterThan(0)
  const input = page.getByRole('searchbox')
  try {
    await input.fill('active 1')
    await started.promise
    await expect(cards).toHaveCount(0)
    await input.press('Escape')
    await expect(cards).toHaveCount(100)
    await expect.poll(scrollTop).toBe(offset)
    await expect(selected).toBeInViewport()
  } finally {
    release.resolve()
  }
})

for (const visit of ['detail', 'search'] as const) {
  test(`restores the original card after it moves to a deeper page during ${visit}`, async ({ page }) => {
    let revision = '1'
    let tickets = rows('active', 125)
    const ticket = tickets[65]
    await mockBoard(page, () => ({ tickets }), { revision: () => revision })
    await page.route('**/apis/core/v1/tickets/*', route => route.fulfill({ json: ticket }))
    await page.goto('/console/board')
    await page.getByRole('button', { name: '暂停自动刷新' }).click()
    const lane = page.getByRole('region', { name: '进行中' })
    const cards = lane.getByRole('link')
    const selected = cards.filter({ hasText: 'active 65' })
    await expect(cards).toHaveCount(50)
    await bottom(lane)
    await expect(cards).toHaveCount(100)
    await selected.scrollIntoViewIfNeeded()
    const input = page.getByRole('searchbox')
    if (visit === 'detail') {
      await selected.click()
      await expect(page).toHaveURL('/console/ticket?id=active-65')
    } else {
      await input.fill('active 65')
      await expect(cards).toHaveCount(1)
    }

    revision = '2'
    tickets = [
      ...rows('active', 50).map((row, index) => ({ ...row, id: 'new-' + index, title: 'New ' + index })),
      ...tickets,
    ]
    if (visit === 'detail') await page.getByRole('link', { name: '返回看板' }).click()
    else await input.press('Escape')
    await expect(cards).toHaveCount(150)
    await expect(selected).toBeInViewport({ ratio: 1 })
    if (visit === 'detail') await expect(selected).toBeFocused()
    else await expect(input).toBeFocused()
  })
}

for (const deleted of [false, true]) {
  test(`restores focus after 300 cards are inserted before a ${deleted ? 'deleted' : 'selected'} card`, async ({ page }) => {
    let revision = '1'
    let tickets = rows('active', 125)
    const ticket = tickets[65]
    const cursors: string[] = []
    await mockBoard(page, () => ({ tickets }), {
      revision: () => revision,
      beforeLane(_route, query) {
        const cursor = query.get('cursor')
        if (cursor?.startsWith('2/')) cursors.push(cursor)
      },
    })
    await page.route(url => url.pathname.startsWith('/apis/core/v1/tickets/active-'), route => {
      const id = new URL(route.request().url()).pathname.split('/').at(-1)
      const record = tickets.find(row => row.id === id)
      return record ? route.fulfill({ json: record }) : route.fulfill({ status: 404 })
    })
    await page.goto('/console/board')
    await page.getByRole('button', { name: '暂停自动刷新' }).click()
    const lane = page.getByRole('region', { name: '进行中' })
    const cards = lane.getByRole('link')
    await expect(cards).toHaveCount(50)
    await bottom(lane)
    await expect(cards).toHaveCount(100)
    await cards.filter({ hasText: 'active 65' }).click()
    await expect(page).toHaveURL('/console/ticket?id=active-65')

    tickets = [
      ...rows('active', 300).map((row, index) => ({ ...row, id: 'new-' + index, title: 'New ' + index })),
      ...tickets.filter(row => !deleted || row.id !== ticket.id),
    ]
    revision = '2'
    await page.getByRole('link', { name: '返回看板' }).click()
    await expect(lane.locator('header')).toHaveText(deleted ? '进行中424' : '进行中425')
    await expect(cards).toHaveCount(400)
    const selected = cards.filter({ hasText: deleted ? 'New 65' : 'active 65' })
    await expect(selected).toBeFocused()
    await expect(selected).toBeInViewport({ ratio: 1 })
    expect(cursors).toEqual([50, 100, 150, 200, 250, 300, 350].map(offset => '2/+' + offset))
  })
}

for (const change of ['rename', 'move'] as const) {
  test(`restores filtered-board focus with an unfinished lane after a Ticket ${change}`, async ({ page }) => {
    let revision = '1'
    let tickets = [...rows('active', 260), ...rows('blocked', 63)].map(row => ({ ...row, title: 'Candidate ' + row.title }))
    const id = 'active-65'
    await mockBoard(page, () => ({ tickets }), { revision: () => revision })
    await page.route(url => url.pathname.startsWith('/apis/core/v1/tickets/'), route => {
      const id = new URL(route.request().url()).pathname.split('/').at(-1)
      const record = tickets.find(row => row.id === id)
      return record ? route.fulfill({ json: record }) : route.fulfill({ status: 404 })
    })
    await page.goto('/console/board?search=Candidate')
    await page.getByRole('button', { name: '暂停自动刷新' }).click()
    const active = page.getByRole('region', { name: '进行中' })
    const blocked = page.getByRole('region', { name: '已阻塞' })
    const cards = active.getByRole('link')
    await expect(cards).toHaveCount(50)
    await bottom(active)
    await expect(cards).toHaveCount(100)
    const selected = cards.filter({ hasText: 'Candidate active 65' })
    await selected.click()
    await expect(page).toHaveURL('/console/ticket?id=' + id)

    const record = tickets.find(row => row.id === id)!
    const otherTickets = tickets.filter(row => row.id !== id)
    tickets = [...otherTickets, change === 'rename'
      ? { ...record, title: 'No longer matches' }
      : { ...record, status: 'blocked' }]
    revision = '2'
    await page.getByRole('link', { name: '返回看板' }).click()
    await expect(page.getByRole('searchbox')).toHaveValue('Candidate')
    const replacement = change === 'rename'
      ? cards.filter({ hasText: 'Candidate active 66' })
      : blocked.getByRole('link', { name: /Candidate active 65/ })
    await expect(replacement).toBeFocused()
    await expect(replacement).toBeInViewport({ ratio: 1 })
    await expect(cards).toHaveCount(change === 'rename' ? 259 : 100)
    await expect(blocked.getByRole('link')).toHaveCount(change === 'rename' ? 50 : 64)
  })
}

for (const interaction of ['keep focus', 'change focus', 'focus search'] as const) {
  test(`uses the current lane anchors and focus on a revision refresh with ${interaction}`, async ({ page }) => {
    await page.setViewportSize({ width: 1440, height: 900 })
    let revision = '1'
    let tickets = rows('active', 125)
    const started = Promise.withResolvers<void>()
    const release = Promise.withResolvers<void>()
    await mockBoard(page, () => ({ tickets }), {
      revision: () => revision,
      async beforeLane(_route, query) {
        if (query.get('status') === 'active' && query.get('cursor') === '2/+100') {
          started.resolve()
          await release.promise
        }
      },
    })
    await page.route(url => url.pathname.startsWith('/apis/core/v1/tickets/'), route => {
      const id = new URL(route.request().url()).pathname.split('/').at(-1)
      const record = tickets.find(row => row.id === id)
      return record ? route.fulfill({ json: record }) : route.fulfill({ status: 404 })
    })
    await page.goto('/console/board')
    await page.getByRole('button', { name: '暂停自动刷新' }).click()
    const active = page.getByRole('region', { name: '进行中' })
    const blocked = page.getByRole('region', { name: '已阻塞' })
    const cards = active.getByRole('link')
    const firstFocus = page.locator('a[href="/console/ticket?id=active-10"]')
    const laterFocus = page.locator('a[href="/console/ticket?id=active-65"]')
    const search = page.getByRole('searchbox')
    const anchor = () => active.locator('.lane-items').evaluate(lane => {
      const top = lane.getBoundingClientRect().top
      const card = Array.from(lane.querySelectorAll('a')).find(card => card.getBoundingClientRect().bottom > top)!
      return { href: card.getAttribute('href'), offset: card.getBoundingClientRect().top - top }
    })
    await expect(cards).toHaveCount(50)
    await bottom(active)
    await expect(cards).toHaveCount(100)
    await firstFocus.scrollIntoViewIfNeeded()
    await firstFocus.focus()
    const moved = interaction === 'keep focus' ? 'active-10' : 'active-65'
    tickets = [
      ...rows('active', 300).map((row, index) => ({ ...row, id: 'new-' + index, title: 'New ' + index })),
      ...rows('blocked', 50),
      ...tickets.map(row => ({ ...row, status: row.id === moved ? 'blocked' : row.status })),
    ]
    revision = '2'
    try {
      // Dispatching the button click preserves the current card focus.
      await page.getByRole('button', { name: '刷新', exact: true }).dispatchEvent('click')
      await started.promise
      if (interaction !== 'keep focus') {
        await laterFocus.scrollIntoViewIfNeeded()
        if (interaction === 'change focus') await laterFocus.focus()
        else await search.evaluate(input => input.focus({ preventScroll: true }))
      }
      const before = await anchor()
      expect(before.href).not.toBe('/console/ticket?id=' + moved)
      release.resolve()
      const focused = interaction === 'keep focus' ? firstFocus : interaction === 'change focus' ? laterFocus : search
      await expect(active.locator('header')).toHaveText('进行中424')
      if (interaction !== 'focus search') await expect(blocked.getByRole('link')).toHaveCount(51)
      await expect.poll(async () => (await anchor()).href).toBe(before.href)
      await expect.poll(async () => Math.abs((await anchor()).offset - before.offset)).toBeLessThan(1)
      await expect(focused).toBeFocused()
      await expect(focused).toBeInViewport()
      if (interaction === 'focus search') await expect(blocked.getByRole('link')).toHaveCount(50)
    } finally {
      release.resolve()
    }
  })
}

test('a queued refresh rebuilds the requested depth after a stale cursor and mixed revisions', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.clock.install()
  let revision = '1'
  let active = rows('active', 101)
  let title = issue.title
  const continued = Promise.withResolvers<void>()
  const release = Promise.withResolvers<void>()
  let mixed = false
  let held = false
  await mockBoard(page, () => ({ issues: [{ ...issue, status: 'blocked', title }], tickets: active }), {
    revision: () => revision,
    async beforeLane(route, query) {
      if (query.get('cursor') === '1/+50') {
        held = true
        continued.resolve()
        await release.promise
      } else if (held && revision === '2' && !mixed && query.get('status') === 'completed') {
        mixed = true
        await route.fulfill({ json: { revision: '1', total: 0, baseTotal: 0, items: [] } })
        return true
      }
    },
  })
  try {
    await page.goto('/console/board')
    const board = page.getByLabel('Issue 与 Ticket 看板')
    const lane = board.getByRole('region', { name: '进行中' })
    const blocked = board.getByRole('region', { name: '已阻塞' })
    await expect(lane.getByRole('link')).toHaveCount(50)
    await bottom(lane)
    await continued.promise
    revision = '2'
    title = 'Renamed release'
    active = [{ ...active[0], issueId: issue.id, status: 'blocked' }, ...active.slice(1)]
    await page.clock.fastForward(5000)
    await expect(blocked.getByText(issue.title)).toBeVisible()
    await expect(lane.getByRole('link')).toHaveCount(50)
    release.resolve()
    await expect(lane.getByRole('link')).toHaveCount(100)
    await expect(board.locator('header')).toHaveText(['进行中100', '已阻塞2', '已完成0', '已取消0'])
    await expect(blocked.getByRole('link').nth(1)).toContainText('属于 Renamed release')
    await expect(lane.getByRole('link').first()).toContainText('active 1')
    await expect(lane.getByRole('link').last()).toContainText('active 100')
  } finally {
    release.resolve()
  }
})

test('bounded refresh retries keep the visible snapshot and allow recovery while revisions advance', async ({ page }) => {
  let revision = 1
  let writing = false
  const tickets = rows('active', 101)
  await mockBoard(page, () => ({ tickets }), {
    revision: () => String(revision),
    async beforeLane(route, query) {
      if (query.get('cursor') && writing) {
        revision++
        await route.fulfill({ status: 409 })
        return true
      }
    },
  })
  await page.goto('/console/board')
  const lane = page.getByRole('region', { name: '进行中' })
  await expect(lane.getByRole('link')).toHaveCount(50)
  writing = true
  await bottom(lane)
  const alert = page.getByRole('alert').filter({ hasText: '发生变化' })
  await expect(alert).toBeVisible()
  await expect(lane.getByRole('link')).toHaveCount(50)
  expect(revision).toBe(5)
  writing = false
  revision++
  await alert.getByRole('button', { name: '重试看板' }).click()
  await expect(lane.getByRole('link')).toHaveCount(100)
  await expect(alert).toHaveCount(0)
})
