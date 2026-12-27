import { expect, type Locator, type Page } from '@playwright/test'
import { routingTest as test, observerTest } from './browser-fixtures'
import { main, routing } from './endpoints.mjs'
import { mockBoard, type BoardRecord } from './board-fixture'

test.use({ baseURL: routing })

async function checkPanes(page: Page, panes: Locator[], width = 1440) {
  for (const height of [900, 600, 420, 1000]) {
    await page.setViewportSize({ width, height })
    for (const pane of panes) {
      await expect(pane).toBeVisible()
      const bounds = await pane.evaluate(node => {
        const { top } = (node.closest('.board-viewport') || node).getBoundingClientRect()
        const { bottom } = node.getBoundingClientRect()
        const rows = node.querySelector(':scope > .object-scroll')
        const contentEnd = rows && (rows.nextElementSibling || rows).getBoundingClientRect().bottom
        return { top, bottom: innerHeight - bottom, unused: contentEnd ? bottom - contentEnd : 0 }
      })
      const label = `${pane} at ${width} × ${height}`
      expect([bounds.top, bounds.bottom], label).toEqual([24, 24])
      // Allow the panel border and subpixel rounding at the end of a list or footer.
      expect(Math.abs(bounds.unused), label).toBeLessThanOrEqual(2)
    }
    expect(await page.evaluate(() => document.documentElement.scrollHeight)).toBe(height)
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(width)
  }
}

async function scrollToEnd(pane: Locator, gutterX = 6) {
  const distance = await pane.evaluate(node => {
    node.scrollTop = 0
    return node.scrollHeight - node.clientHeight
  })
  expect(distance, String(pane)).toBeGreaterThan(0)
  // Use the pane gutter so a nested Markdown preview cannot take the wheel event.
  await pane.hover({ position: { x: gutterX, y: 16 } })
  await pane.page().mouse.wheel(0, distance)
  await expect(pane).toHaveJSProperty('scrollTop', distance)
  return distance
}

observerTest('Message fits short and long records and scrolls the list and detail independently', async ({ page }) => {
  await page.goto(main + '/console/message')
  const list = page.getByLabel('最近消息', { exact: true })
  const rows = list.locator('.object-scroll')
  const detail = page.getByRole('region', { name: '消息详情' })
  const receipt = detail.getByRole('button', { name: 'Core 接收记录' })
  await expect(list.getByText('已显示 50 条消息')).toBeVisible()
  await expect(receipt).toBeVisible()
  await checkPanes(page, [list, detail])
  expect(await detail.getByRole('article').evaluate(node => node.getBoundingClientRect().top)).toBe(24)

  await list.getByRole('button', { name: '加载更多' }).click()
  await list.getByRole('link', { name: /Browser original body/ }).click()
  await expect(detail.getByTestId('message-body')).toContainText('Long original text')
  await expect(receipt).toBeVisible()
  await checkPanes(page, [list, detail])
  const position = await scrollToEnd(rows)
  await expect(detail).toHaveJSProperty('scrollTop', 0)
  await scrollToEnd(detail)
  await expect(receipt).toBeInViewport()
  await expect(rows).toHaveJSProperty('scrollTop', position)
  await list.getByRole('link', { name: /Browser row 0\b/ }).click()
  await expect(detail.getByRole('heading', { name: 'Browser row 0', exact: true })).toBeInViewport()
  await expect(detail).toHaveJSProperty('scrollTop', 0)
  await checkPanes(page, [list, detail])
})

observerTest('Message keeps filtered rows, read errors and the footer reachable at low heights', async ({ page, request }) => {
  const response = await request.get(main + '/apis/core/v1/trigger-messages?limit=1')
  const { threadId } = (await response.json()).items[0]
  await page.goto(main + '/console/message')
  const list = page.getByLabel('最近消息', { exact: true })
  await list.getByRole('button', { name: '按线程 ID 筛选' }).click()
  await list.getByRole('searchbox').fill(threadId)
  await list.getByRole('button', { name: '筛选', exact: true }).click()
  await expect(list.getByRole('button', { name: '清除搜索' })).toBeVisible()
  const footer = list.getByText('已显示 50 条消息')
  await expect(footer).toBeVisible()
  await page.route('**/apis/core/v1/trigger-messages?*', route => route.fulfill({ status: 503 }))
  await page.getByRole('button', { name: '刷新', exact: true }).click()
  const alert = list.getByRole('alert')
  await expect(alert).toContainText('503')
  await page.setViewportSize({ width: 1024, height: 300 })
  await alert.scrollIntoViewIfNeeded()
  await expect(alert).toBeInViewport()
  const row = list.locator('.message-row').first()
  await row.scrollIntoViewIfNeeded()
  await expect(row).toBeInViewport()
  await footer.scrollIntoViewIfNeeded()
  await expect(footer).toBeInViewport()
  expect(await footer.evaluate(node => node.getBoundingClientRect().bottom)).toBeLessThanOrEqual(300 - 24)
  expect(await page.evaluate(() => document.documentElement.scrollHeight)).toBe(300)
})

for (const name of ['Issue', 'Ticket']) {
  test(`${name} fills the workspace with the board or its two detail columns on resize`, async ({ page }) => {
    const [issues, tickets] = await Promise.all(['issues', 'tickets'].map(async collection => {
      const response = await page.request.get(routing + '/apis/core/v1/' + collection + '?preview=true')
      expect(response.ok()).toBe(true)
      return (await response.json()).items as BoardRecord[]
    }))
    let revision = 'initial'
    await mockBoard(page, () => ({ issues, tickets }), { revision: () => revision })
    await page.goto('/console/board')
    const board = page.getByLabel('Issue 与 Ticket 看板')
    const cards = board.getByRole('link', { name: new RegExp('^' + name) })
    const detail = page.getByRole('region', { name: name + ' 详情', exact: true })
    const overview = detail.getByRole('region', { name: '基础信息' })
    const sidebar = detail.getByLabel(name + ' 侧栏', { exact: true })
    const first = cards.first()
    await expect(first).toBeVisible()
    await expect(detail).toHaveCount(0)
    await checkPanes(page, [board])
    const width = await board.evaluate(node => node.clientWidth)
    const rows = name === 'Issue' ? issues : tickets
    const firstID = new URL(await first.evaluate((link: HTMLAnchorElement) => link.href)).searchParams.get('id')
    const selected = rows.find(row => row.id === firstID)!
    rows.push(...Array.from({ length: 20 }, (_, index) => ({
      ...selected, id: 'extra-' + index, title: 'Extra row ' + index,
    })))
    revision = 'overflow'
    await page.getByRole('button', { name: '刷新', exact: true }).click()
    const last = cards.filter({ hasText: 'Extra row 19' })
    await expect(last).toBeVisible()
    await checkPanes(page, [board])
    await page.setViewportSize({ width: 1440, height: 420 })
    const column = board.getByRole('region').filter({ hasText: 'Extra row 19' })
    await scrollToEnd(column.locator('.lane-items'))
    await expect(column.getByRole('link').last()).toBeInViewport()
    await last.scrollIntoViewIfNeeded()
    await expect(last).toBeInViewport()
    await expect(column.getByRole('heading')).toBeInViewport()
    expect(await page.evaluate(() => scrollY)).toBe(0)

    await first.scrollIntoViewIfNeeded()
    const href = await first.evaluate((link: HTMLAnchorElement) => link.href)
    await first.click()
    await expect(page).toHaveURL(href)
    await expect(board).toHaveCount(0)
    await expect(sidebar).toBeVisible()
    await checkPanes(page, [detail])
    for (const panel of [overview, sidebar]) {
      expect(await panel.evaluate(node => node.getBoundingClientRect().top)).toBe(24)
    }
    const sidebarWidth = await sidebar.evaluate(node => node.getBoundingClientRect().width)
    expect(sidebarWidth).toBeGreaterThanOrEqual(260)
    expect(sidebarWidth).toBeLessThanOrEqual(300)
    expect(await overview.evaluate(node => node.clientWidth)).toBeGreaterThan(width - sidebarWidth - 20)
    await expect(overview.locator('.source-line code')).toHaveText(new URL(href).searchParams.get('id')!)
    await expect(overview.getByRole('button', { name: '复制链接' })).toBeInViewport()
    await page.setViewportSize({ width: 1920, height: 420 })
    const viewport = await detail.evaluate(node => ({
      left: node.getBoundingClientRect().left, right: node.getBoundingClientRect().right, width: node.clientWidth,
    }))
    expect(viewport.right).toBe(1920)
    const contentLeft = (await overview.boundingBox())!.x
    const sidebarBox = (await sidebar.boundingBox())!
    const contentRight = sidebarBox.x + sidebarBox.width
    expect(contentRight - contentLeft).toBe(1624)
    expect(contentLeft - viewport.left).toBeCloseTo(viewport.left + viewport.width - contentRight, 0)
    await scrollToEnd(detail, viewport.width - 6)
    await expect(sidebar).toBeInViewport()
    expect((await sidebar.boundingBox())!.y).toBeCloseTo(sidebarBox.y, 0)
    await expect(sidebar.getByText('打开 Session', { exact: true })).toBeInViewport()
    const metrics = sidebar.getByRole('link', { name: '查看 Metrics' })
    await metrics.scrollIntoViewIfNeeded()
    await expect(metrics).toBeInViewport()
    expect(await page.evaluate(() => scrollY)).toBe(0)
  })
}

for (const [view, listName, detailName] of [
  ['message', '最近消息', '消息详情'],
  ['issue', 'Issue 与 Ticket 看板', 'Issue 详情'],
  ['ticket', 'Issue 与 Ticket 看板', 'Ticket 详情'],
]) {
  const scenario = view === 'message' ? observerTest : test
  scenario(`${view} shows one pane at a time and returns to the selected row on mobile`, async ({ page }) => {
    await page.setViewportSize({ width: 390, height: 844 })
    await page.goto(view === 'message' ? main + '/console/message' : routing + '/console/board')
    const list = page.getByLabel(listName, { exact: true })
    const detail = page.getByLabel(detailName, { exact: true })
    const row = view === 'message' ? list.getByRole('link').last() : list.locator(`a[href^="/console/${view}?"]`).last()
    await expect(row).toBeVisible()
    await expect(detail).toBeHidden()
    await checkPanes(page, [list], 390)
    await row.click()
    await expect(detail.getByRole('button', { name: '复制链接' })).toBeVisible()
    await expect(list).toBeHidden()
    await checkPanes(page, [detail], 390)
    await detail.getByRole('link', { name: view === 'message' ? '返回消息列表' : '返回看板' }).click()
    await expect(row).toBeFocused()
    if (view === 'message') await expect(row).toHaveAttribute('aria-current', 'true')
    await expect(row).toBeInViewport()
    await expect(detail).toBeHidden()
  })
}

const messages = Array.from({ length: 50 }, (_, index) => ({
  id: 'message-' + index, text: 'Example incoming message ' + index + ' example',
  source: 'dws', acceptance: 'accepted', receivedAt: '2026-01-01T00:00:00Z',
}))

test('Message returns to the same visible row after wrapping changes in detail', async ({ page }) => {
  await page.route('**/apis/core/v1/trigger-messages?*', route => route.fulfill({ json: { items: messages } }))
  await page.route('**/apis/core/v1/trigger-messages/message-45?*', route => route.fulfill({ json: messages[45] }))
  await page.setViewportSize({ width: 760, height: 400 })
  await page.goto('/console/message?threadId=release')
  const row = page.locator('.message-row').nth(45)
  for (const width of [390, 320]) {
    await page.setViewportSize({ width: 760, height: 400 })
    await row.press('Enter')
    const back = page.getByRole('link', { name: '返回消息列表' })
    await expect(back).toBeVisible()
    await page.setViewportSize({ width, height: 844 })
    await back.press('Enter')
    await expect(page).toHaveURL('/console/message?threadId=release')
    await expect(row).toBeFocused()
    await expect(row.locator('.row-title')).toBeInViewport({ ratio: 1 })
    // Nearest scrolling rounds to CSS pixels on fractional row boundaries.
    await expect(row).toBeInViewport({ ratio: 0.99 })
    const list = page.locator('.object-scroll')
    const position = await list.evaluate(node => node.scrollTop)
    await page.keyboard.press('Enter')
    await back.press('Enter')
    await expect(row).toBeFocused()
    await expect(list).toHaveJSProperty('scrollTop', position)
  }
})

for (const view of ['board', 'message']) {
  test(`${view} keeps keyboard focus visible on disconnect and respects manual scrolling`, async ({ page, context }) => {
    await page.clock.install()
    await page.setViewportSize({ width: 390, height: 300 })
    const tickets = messages.map(({ id, receivedAt }, index) => ({
      id, issueId: 'parent', title: 'Task ' + index, status: 'active', createdAt: receivedAt,
    }))
    await mockBoard(page, () => ({ tickets }))
    await page.route('**/apis/core/v1/trigger-messages?*', route => route.fulfill({ json: { items: messages } }))
    await page.goto('/console/' + view)
    const rows = page.locator(view === 'board' ? '.lane-card' : '.message-row')
    await rows.first().focus()
    await page.keyboard.press('Tab')
    await page.keyboard.press('Tab')
    const third = rows.nth(2)
    const alert = page.getByRole('alert').filter({ hasText: '浏览器已离线' })
    const list = third.locator('..')
    for (const offline of [true, false]) {
      await context.setOffline(offline)
      await expect(alert).toBeVisible({ visible: offline })
      await expect(third).toBeFocused()
      if (offline) await expect(alert).toBeInViewport({ ratio: 1 })
      await expect(third).toBeInViewport({ ratio: 0.99 })
    }

    await list.evaluate(node => node.scrollTop = 600)
    await expect(third).not.toBeInViewport()
    await page.clock.fastForward(6000)
    for (const offline of [true, false]) {
      await context.setOffline(offline)
      await expect(alert).toBeVisible({ visible: offline })
      await expect(third).toBeFocused()
      await expect(list).toHaveJSProperty('scrollTop', 600)
    }
    await page.keyboard.press('Tab')
    await expect(rows.nth(3)).toBeFocused()
    await expect(rows.nth(3)).toBeInViewport({ ratio: 0.99 })
  })
}

async function expectCardFocus(card: Locator) {
  await expect(card).toBeFocused()
  await expect(card).toHaveCSS('outline-style', 'solid')
  await expect(card).toHaveCSS('outline-width', '2px')
  await expect(card).toHaveCSS('outline-offset', '-2px')
  await expect(card).toBeInViewport({ ratio: 1 })
}

for (const [width, height] of [[320, 300], [390, 300], [390, 320], [390, 340]]) {
  test(`board keeps wrapped Tickets and the offline notice visible at ${width} × ${height}`, async ({ page, context }) => {
    await page.setViewportSize({ width, height })
    const titles = ['Task', '核对发布配置'.repeat(4), '检查子任务的状态和依赖'.repeat(6)]
    const tickets = Array.from({ length: 12 }, (_, index) => ({
      id: 'task-' + index, issueId: 'parent', status: 'active', title: titles[index % 3],
      createdAt: '2026-01-01T00:00:00Z',
    }))
    await mockBoard(page, () => ({ tickets }))
    await page.goto('/console/board')
    const cards = page.getByLabel('Issue 与 Ticket 看板').getByRole('link')
    const alert = page.getByRole('alert').filter({ hasText: '浏览器已离线' })
    await page.getByRole('radio', { name: '全部' }).focus()
    for (const index of [0, 1, 2]) {
      await page.keyboard.press('Tab')
      const card = cards.nth(index)
      await expectCardFocus(card)
      const lines = await card.locator('strong').evaluate(title =>
        Math.round(title.getBoundingClientRect().height / parseFloat(getComputedStyle(title).lineHeight)))
      expect(lines).toBe(index + 1)
      await expect(card.locator('time')).toBeVisible()
      await expect(card).toContainText('属于 parent')
      await context.setOffline(true)
      await expect(alert).toBeInViewport({ ratio: 1 })
      await expectCardFocus(card)
      await context.setOffline(false)
      await expect(alert).toHaveCount(0)
      await expectCardFocus(card)
    }
    await page.keyboard.press('Tab')
    for (const index of [2, 1, 0]) {
      await page.keyboard.press('Shift+Tab')
      await expectCardFocus(cards.nth(index))
    }
    await page.keyboard.press('Shift+Tab')
    await expect(page.getByRole('radio', { name: '全部' })).toBeFocused()
    await page.keyboard.press('Shift+Tab')
    await expect(page.getByRole('searchbox')).toBeFocused()
    await expect(page.getByRole('search')).toBeInViewport({ ratio: 1 })
  })
}
