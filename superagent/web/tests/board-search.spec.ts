import { expect, type Locator, type Page } from '@playwright/test'
import { observerTest as test } from './browser-fixtures'
import { lanePath, laneQuery, mockBoard } from './board-fixture'

const createdAt = '2026-12-01T12:00:00Z'
const issue = { id: 'mass-i20', title: 'Release 发布', status: 'active', createdAt }
const ticket = { id: 'mass-i20-t42', title: 'Build', issueId: issue.id, status: 'completed', createdAt }

const boardTickets = [
  ticket, { ...ticket, id: 'mass-i47-t50', issueId: 'mass-i47', issueTitle: 'Fallback' },
  { ...ticket, id: 'mass-i20-t51', title: 'Deploy', status: 'blocked' },
]

async function openBoard(page: Page, path = '/console/board', parent = () => issue, revision?: () => string) {
  await mockBoard(page, () => ({ issues: [parent()], tickets: boardTickets }), { revision })
  await page.route('**/apis/core/v1/issues?*', route => route.fulfill({ json: { items: [issue] } }))
  await page.route('**/apis/core/v1/tickets?*', route => {
    const cursor = new URL(route.request().url()).searchParams.get('cursor')
    const json = cursor
      ? { items: [{ ...ticket, id: 'mass-i20-t51', title: 'Deploy', status: 'blocked' }] }
      : { items: [ticket, { ...ticket, id: 'mass-i47-t50', issueId: 'mass-i47', issueTitle: 'Fallback' }], nextCursor: 'next' }
    return route.fulfill({ json })
  })
  await page.goto(path)
  await expect(page.getByRole('region', { name: '已阻塞' }).getByRole('link')).toHaveText(/Deploy/)
  return page.getByRole('search', { name: '看板筛选' })
}

test('board search matches titles, IDs and parents and preserves actual progress', async ({ page }) => {
  const filters = await openBoard(page)
  const input = filters.getByRole('searchbox')
  const board = page.getByLabel('Issue 与 Ticket 看板')
  const headers = board.locator('header')
  const count = filters.getByRole('status')
  await expect(input).toHaveCSS('height', '32px')
  await input.fill('  ReLeAsE  ')
  await expect(count).toHaveText('3 / 4 项')
  await expect(headers).toHaveText(['进行中1', '已阻塞1', '已完成1', '已取消0'])
  await filters.getByRole('radio', { name: 'Issue' }).check()
  await expect(count).toHaveText('1 / 4 项')
  await expect(board.getByRole('link')).toContainText('1/2')
  await input.fill('t51')
  const empty = page.getByText('没有匹配的工作项')
  await expect(empty).toBeVisible()
  await expect(count).toHaveText('0 / 4 项')
  await expect(headers).toHaveText(['进行中0', '已阻塞0', '已完成0', '已取消0'])
  await filters.getByRole('radio', { name: 'Issue' }).press('ArrowRight')
  const tickets = filters.getByRole('radio', { name: 'Ticket' })
  await expect(tickets).toBeChecked()
  await expect(empty).toBeHidden()
  await expect(board.getByRole('link')).toContainText('Deploy')
  await input.fill('missing')
  await expect(empty).toBeVisible()
  await input.fill('MASS-I20')
  await expect(count).toHaveText('2 / 4 项')
  await input.fill('fallback')
  await expect(board.getByRole('link')).toContainText('MASS-I47-T50')
  await input.press('Tab')
  const clear = filters.getByRole('button', { name: '清除搜索' })
  await expect(clear).toBeFocused()
  await clear.press('Enter')
  await expect(input).toBeFocused()
  await expect(input).toHaveValue('')
  await expect(tickets).toBeChecked()
  await expect(count).toHaveText('3 / 4 项')
  await input.fill('build')
  await input.press('Escape')
  await expect(input).toHaveValue('')
  await expect(tickets).toBeChecked()
  await input.press('Escape')
  await expect(filters.getByRole('radio', { name: '全部' })).toBeChecked()
  await expect(board.getByRole('link')).toHaveCount(4)
  await expect(page).toHaveURL('/console/board')
})

test('board keeps IME drafts local and restores the filtered URL across refresh and history', async ({ page }) => {
  const filters = await openBoard(page, '/console/?filter=all&completed=0&search=Deploy&kind=ticket')
  const input = filters.getByRole('searchbox')
  const cards = page.getByLabel('Issue 与 Ticket 看板').getByRole('link')
  await expect(cards).toHaveCount(1)
  await expect(input).toHaveValue('Deploy')
  const initial = page.url()
  await input.focus()
  await input.dispatchEvent('compositionstart')
  await input.fill('fa')
  await input.dispatchEvent('keydown', { key: 'Escape', isComposing: true })
  await expect(input).toHaveValue('fa')
  await expect(cards).toContainText('Deploy')
  await expect(page).toHaveURL(initial)
  await input.fill('发布')
  await input.dispatchEvent('compositionend', { data: '发布' })
  await expect(cards).toHaveCount(2)
  const filtered = page.url()
  expect(new URL(filtered).pathname).toBe('/console/')
  expect(Object.fromEntries(new URL(filtered).searchParams)).toEqual({
    filter: 'all', completed: '0', search: '发布', kind: 'ticket',
  })
  await page.reload()
  await expect(input).toHaveValue('发布')
  await expect(filters.getByRole('radio', { name: 'Ticket' })).toBeChecked()
  await expect(cards).toHaveCount(2)
  await cards.first().press('Enter')
  await expect(page).toHaveURL('/console/ticket?id=mass-i20-t51')
  await page.goBack()
  await expect(page).toHaveURL(filtered)
  await expect(cards).toHaveCount(2)
  await page.goForward()
  await expect(page).toHaveURL('/console/ticket?id=mass-i20-t51')
  await page.goBack()
  await expect(input).toHaveValue('发布')
  await expect(filters.getByRole('radio', { name: 'Ticket' })).toBeChecked()
})

async function checkEditedBoardReturn(page: Page) {
  const original = '/console/board?filter=all&search=Deploy&kind=ticket'
  const filters = await openBoard(page, original)
  const input = filters.getByRole('searchbox')
  const card = page.getByRole('link', { name: /Deploy/ })
  await card.click()
  await expect(page).toHaveURL('/console/ticket?id=mass-i20-t51')
  await page.goBack()
  await expect(card).toBeFocused()
  await input.fill('Build')
  await expect(card).toHaveCount(0)
  await page.goForward()
  const back = page.getByRole('link', { name: '返回看板' })
  await expect(back).toHaveAttribute('href', original)
  await back.click()
  await expect(page).toHaveURL(original)
  await expect(input).toHaveValue('Deploy')
  await expect(filters.getByRole('radio', { name: 'Ticket' })).toBeChecked()
  await expect(card).toBeFocused()
}

test('board return follows the advertised filter after editing the previous history entry', async ({ page }) => {
  await checkEditedBoardReturn(page)
})

test('board return without the Navigation API keeps the original link and selected card', async ({ page }) => {
  await page.addInitScript(() => Object.defineProperty(window, 'navigation', { value: undefined }))
  await checkEditedBoardReturn(page)
  expect(await page.evaluate(() => 'navigation' in window && window.navigation)).toBeUndefined()
})

async function returnWithTicketsPending(page: Page, interact: () => Promise<void>) {
  await page.reload()
  const release = Promise.withResolvers<void>()
  await page.route(url => url.pathname.endsWith('/board/lane') &&
    ['blocked', 'completed'].includes(url.searchParams.get('status') || ''), async route => {
    await release.promise
    await route.fallback()
  }, { times: 2 })
  try {
    await page.getByRole('link', { name: '返回看板' }).click()
    await interact()
  } finally {
    release.resolve()
  }
}

test('slow board return keeps the newly focused Issue in view when Tickets arrive', async ({ page }) => {
  await page.setViewportSize({ width: 320, height: 640 })
  const filters = await openBoard(page)
  const board = page.getByLabel('Issue 与 Ticket 看板')
  const completed = board.locator('a[href="/console/ticket?id=mass-i20-t42"]')
  const active = board.getByRole('region', { name: '进行中' }).getByRole('link')
  await completed.click()
  await expect(page).toHaveURL('/console/ticket?id=mass-i20-t42')
  await returnWithTicketsPending(page, async () => {
    await expect(active).toBeInViewport({ ratio: 1 })
    await filters.getByRole('radio', { name: '全部' }).press('Tab')
    await expect(active).toBeFocused()
    await expect(completed).toHaveCount(0)
  })
  await expect(active).toContainText('1/2')
  await expect(active).toBeFocused()
  await expect(active).toBeInViewport({ ratio: 1 })
})

for (const [width, control] of [[320, 'search'], [390, 'search'], [320, 'type']] as const) {
  test(`slow board return reveals the completed Ticket with ${control} focused at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 640 })
    const filters = await openBoard(page)
    const input = filters.getByRole('searchbox')
    const kind = filters.getByRole('radio', { name: 'Ticket' })
    await input.fill(ticket.id)
    await kind.check()
    const card = page.getByLabel('Issue 与 Ticket 看板').getByRole('link')
    await expect(card).toBeInViewport({ ratio: 1 })
    await card.click()
    const focused = control === 'search' ? input : kind
    await returnWithTicketsPending(page, async () => {
      await focused.focus()
      await expect(card).toHaveCount(0)
    })
    await expect(filters.getByRole('status')).toHaveText('1 / 4 项')
    await expect(focused).toBeFocused()
    await expect(card).toHaveAttribute('href', '/console/ticket?id=mass-i20-t42')
    await expect(card).toBeInViewport({ ratio: 1 })
  })
}

for (const composing of [false, true]) {
  test(`slow board return respects ${composing ? 'IME composition' : 'search edits'} before cards load`, async ({ page }) => {
    await page.setViewportSize({ width: 320, height: 640 })
    const filters = await openBoard(page, '/console/board?search=Deploy')
    const input = filters.getByRole('searchbox')
    const card = page.getByRole('link', { name: /Deploy/ })
    await card.click()
    await expect(page).toHaveURL('/console/ticket?id=mass-i20-t51')
    await returnWithTicketsPending(page, async () => {
      await input.focus()
      if (composing) await input.dispatchEvent('compositionstart')
      await input.fill('fa')
      await expect(card).toHaveCount(0)
    })
    await expect(filters.getByRole('status')).toHaveText('1 / 4 项')
    await expect(input).toBeFocused()
    await expect(input).toHaveValue('fa')
    if (composing) {
      await expect(card).toBeInViewport({ ratio: 1 })
      await input.fill('发布')
      await input.dispatchEvent('compositionend', { data: '发布' })
      await expect(filters.getByRole('status')).toHaveText('3 / 4 项')
      await expect(page.getByRole('region', { name: '进行中' }).getByRole('link')).toBeInViewport({ ratio: 1 })
    } else {
      await expect(card).toHaveCount(0)
      await expect(page.getByRole('link', { name: /Fallback/ })).toBeInViewport({ ratio: 1 })
    }
    await expect(input).toBeFocused()
  })
}

async function mockIssues(page: Page, items: typeof issue[]) {
  await mockBoard(page, () => ({ issues: items }), { revision: () => items.map(item => item.status).join(',') })
  await page.route('**/apis/core/v1/issues?*', route => route.fulfill({ json: { items } }))
  await page.route('**/apis/core/v1/issues/*', route => {
    const id = new URL(route.request().url()).pathname.split('/').pop()
    return route.fulfill({ json: items.find(item => item.id === id) })
  })
  await page.route('**/apis/core/v1/issues/*/activity?*', route => route.fulfill({ json: { items: [] } }))
  await page.route('**/apis/core/v1/tickets?*', route => route.fulfill({ json: { items: [] } }))
}

test('Watchdog opens an independent Issue after clearing board filters', async ({ page }) => {
  const alpha = { ...issue, title: 'Alpha' }
  const beta = { ...issue, id: 'mass-i21', title: 'Beta' }
  await mockIssues(page, [alpha, beta])
  const latest = { observedAt: createdAt, status: 'finding', reason: 'suspected_missed_acceptance', issueId: beta.id }
  await page.route('**/apis/supervisor/v1/components/watchdog/status', route => route.fulfill({ json: { enabled: true, state: 'ready', observation: { latest } } }))
  await page.goto('/console/board?search=Alpha&kind=issue')
  const board = page.getByLabel('Issue 与 Ticket 看板')
  const card = board.getByRole('link', { name: /Alpha/ })
  const back = page.getByRole('link', { name: '返回看板' })
  const rail = page.getByLabel('主导航')
  await card.click()
  await back.click()
  await expect(card).toBeFocused()
  await page.getByRole('button', { name: '清除搜索' }).click()
  await page.getByRole('radio', { name: '全部' }).check()
  await expect(page).toHaveURL('/console/board')
  await rail.getByRole('link', { name: 'Watchdog' }).click()
  await page.getByLabel('Supervisor 管理凭据').fill('watchdog-fixture')
  await page.getByRole('button', { name: '连接', exact: true }).click()
  await page.getByRole('link', { name: '查看 Issue' }).click()
  await expect(page).toHaveURL('/console/issue?id=mass-i21')
  await expect(back).toHaveAttribute('href', '/console/board')
  await expect(rail.getByRole('link', { name: '看板', exact: true })).toHaveAttribute('href', '/console/board')
  await back.click()
  await expect(page).toHaveURL('/console/board')
  await expect(board.getByRole('link', { name: /Beta/ })).toBeVisible()
  await expect(card).not.toBeFocused()

  // A separate visit from an unfiltered card must also discard its saved focus.
  await card.click()
  await expect(page).toHaveURL('/console/issue?id=mass-i20')
  await rail.getByRole('link', { name: 'Watchdog' }).click()
  await page.getByRole('link', { name: '查看 Issue' }).click()
  await expect(page).toHaveURL('/console/issue?id=mass-i21')
  await rail.getByRole('link', { name: '看板', exact: true }).click()
  await expect(page).toHaveURL('/console/board')
  await expect(card).toBeVisible()
  await expect(card).not.toBeFocused()
})

async function checkRemainingLane(page: Page, focusSearch: boolean) {
  await page.setViewportSize({ width: 320, height: 640 })
  const active = { ...issue, title: 'Alpha active' }
  const blocked = { ...issue, id: 'mass-i21', title: 'Alpha blocked', status: 'blocked' }
  await mockIssues(page, [active, blocked])
  const path = '/console/board?completed=0&search=Alpha&kind=issue'
  await page.goto(path)
  const cards = page.getByLabel('Issue 与 Ticket 看板').getByRole('link')
  await expect(cards).toHaveCount(2)
  await cards.getByText(active.title).click()
  await expect(page).toHaveURL('/console/issue?id=mass-i20')
  active.status = 'completed'
  const input = page.getByRole('searchbox')
  if (focusSearch) {
    await returnWithTicketsPending(page, () => input.focus())
  } else {
    await page.getByRole('link', { name: '返回看板' }).click()
  }
  await expect(page).toHaveURL(path)
  await expect(page.getByRole('search').getByRole('status')).toHaveText('1 / 1 项')
  await expect(cards).toHaveCount(1)
  await expect(cards).toContainText(blocked.title)
  await expect(cards).toBeInViewport({ ratio: 1 })
  if (focusSearch) await expect(input).toBeFocused()
}

test('board reveals the remaining lane when the selected Issue leaves the filter', async ({ page }) => {
  await checkRemainingLane(page, false)
})

test('slow board return reveals the remaining lane while search keeps focus', async ({ page }) => {
  await checkRemainingLane(page, true)
})

test('a failed poll keeps the filtered snapshot until parent titles refresh', async ({ page }) => {
  await page.clock.install()
  let title = issue.title
  let version = '1'
  const filters = await openBoard(page, '/console/board', () => ({ ...issue, title }), () => version)
  const input = filters.getByRole('searchbox')
  await input.fill('发布')
  await filters.getByRole('radio', { name: 'Ticket' }).check()
  await expect(filters.getByRole('status')).toHaveText('2 / 4 项')
  const board = page.getByLabel('Issue 与 Ticket 看板')
  const empty = page.getByText('没有匹配的工作项')
  await page.route(url => url.pathname.endsWith('/board/lane') && url.searchParams.get('status') === 'active',
    route => route.fulfill({ status: 503 }), { times: 1 })
  version = '2'
  await page.clock.fastForward(5000)
  await expect(page.getByRole('alert').filter({ hasText: '503' })).toBeVisible()
  await expect(board.getByRole('link')).toHaveCount(2)
  await expect(empty).toBeHidden()
  title = 'Renamed'
  await page.clock.fastForward(5000)
  await expect(page.getByRole('alert')).toHaveCount(0)
  await expect(empty).toBeVisible()
  await expect(input).toHaveValue('发布')
  await expect(filters.getByRole('status')).toHaveText('0 / 4 项')
  await input.fill('renamed')
  await expect(filters.getByRole('status')).toHaveText('2 / 4 项')
})

for (const width of [320, 390]) {
  test(`board filters fit at ${width}px and reveal matches without losing the original lane`, async ({ page }) => {
    await page.setViewportSize({ width, height: 640 })
    const filters = await openBoard(page)
    const board = page.getByLabel('Issue 与 Ticket 看板')
    const input = filters.getByRole('searchbox')
    await expect(input).toHaveCSS('height', '36px')
    await expect(input).toHaveCSS('font-size', '16px')
    await input.fill('mass-i20-t42')
    await expect(board.getByRole('link')).toBeInViewport({ ratio: 1 })
    await input.fill('missing'.repeat(30))
    await expect(page.getByText('没有匹配的工作项')).toBeInViewport()
    const clear = filters.getByRole('button', { name: '清除搜索' })
    await expect(clear).toHaveCSS('height', '36px')
    for (const control of [input, clear, filters.getByRole('radiogroup')]) {
      await expect(control).toBeInViewport({ ratio: 1 })
    }
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(width)
    await clear.click()
    await expect(input).toBeFocused()
    await expect(board).toHaveJSProperty('scrollLeft', 0)
    await expect(board.getByRole('link')).toHaveCount(4)
  })
}

// Search and radio inputs draw their rings on the surrounding field or label.
async function expectFilterFocus(control: Locator, ring = control.locator('..')) {
  await expect(control).toBeFocused()
  await expect(ring).toHaveCSS('outline-style', 'solid')
  await expect(ring).toHaveCSS('outline-width', '2px')
  await expect(ring).toHaveCSS('outline-offset', '-2px')
  await expect(ring).toBeInViewport({ ratio: 1 })
}

for (const [width, height] of [[320, 300], [390, 300], [1440, 900]]) {
  test(`board filter rings stay visible on keyboard return at ${width} × ${height}`, async ({ page }) => {
    await page.setViewportSize({ width, height })
    const tickets = Array.from({ length: 8 }, (_, index) => ({
      ...ticket, id: 'task-' + index, title: 'Task ' + index, status: 'active',
    }))
    await mockBoard(page, () => ({ tickets }))
    const filters = page.getByRole('search', { name: '看板筛选' })
    for (const query of ['', '?kind=ticket&search=Task']) {
      await page.goto('/console/board' + query)
      await page.getByLabel('Issue 与 Ticket 看板').getByRole('link').first().press('Shift+Tab')
      const selected = filters.getByRole('radio', { name: query ? 'Ticket' : '全部' })
      await expectFilterFocus(selected)
      await page.keyboard.press('Shift+Tab')
      if (query) {
        const clear = filters.getByRole('button', { name: '清除搜索' })
        await expectFilterFocus(clear, clear)
        await page.keyboard.press('Shift+Tab')
      }
      await expectFilterFocus(filters.getByRole('searchbox'))
      await selected.focus()
      for (const name of query ? ['全部', 'Issue'] : ['Issue', 'Ticket']) {
        await page.keyboard.press('ArrowRight')
        await expectFilterFocus(filters.getByRole('radio', { name }))
      }
    }
  })
}

test('a slow old search cannot replace the current lane results or counts', async ({ page }) => {
  const filters = await openBoard(page)
  const input = filters.getByRole('searchbox')
  const started = Promise.withResolvers<void>()
  const release = Promise.withResolvers<void>()
  const canceled = page.waitForEvent('requestfailed', request => new URL(request.url()).searchParams.get('search') === 'Deploy')
  await page.route(lanePath, async route => {
    if (laneQuery(route).get('search') === 'Deploy') {
      started.resolve()
      await release.promise
    }
    await route.fallback()
  })
  try {
    await input.fill('Deploy')
    await started.promise
    await input.fill('Fallback')
    await expect(filters.getByRole('status')).toHaveText('1 / 4 项')
    const cards = page.getByLabel('Issue 与 Ticket 看板').getByRole('link')
    await expect(cards).toHaveText(/Fallback/)
    release.resolve()
    await canceled
    await expect(cards).toHaveText(/Fallback/)
    await expect(input).toHaveValue('Fallback')
  } finally {
    release.resolve()
  }
})

test('search finds a match beyond the first page without paging through the unfiltered lane', async ({ page }) => {
  const tickets = Array.from({ length: 51 }, (_, index) => ({
    ...ticket, id: 'task-' + index, title: index === 50 ? 'Release checklist' : 'Task ' + index,
  }))
  const cursors: string[] = []
  await mockBoard(page, () => ({ tickets }), {
    beforeLane(_route, query) {
      const cursor = query.get('cursor')
      if (cursor) cursors.push(cursor)
    },
  })
  await page.goto('/console/board')
  const board = page.getByLabel('Issue 与 Ticket 看板')
  await expect(board.getByRole('link')).toHaveCount(50)
  await expect(board.getByText('Release checklist')).toHaveCount(0)
  await page.getByRole('searchbox').fill('release')
  await expect(board.getByRole('link')).toHaveText(/Release checklist/)
  await expect(page.getByRole('search').getByRole('status')).toHaveText('1 / 51 项')
  expect(cursors).toEqual([])
})
