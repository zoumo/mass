import { expect, test, type Locator, type Page } from '@playwright/test'
import { main, routing } from './endpoints.mjs'

test.use({ baseURL: routing })

async function checkPanes(page: Page, panes: Locator[], width = 1440) {
  for (const height of [900, 600, 420, 1000]) {
    await page.setViewportSize({ width, height })
    for (const pane of panes) {
      await expect(pane).toBeVisible()
      const bounds = await pane.evaluate(node => {
        const { top, bottom } = node.getBoundingClientRect()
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

async function scrollToEnd(pane: Locator) {
  const distance = await pane.evaluate(node => {
    node.scrollTop = 0
    return node.scrollHeight - node.clientHeight
  })
  expect(distance, String(pane)).toBeGreaterThan(0)
  // Use the pane gutter so a nested Markdown preview cannot take the wheel event.
  await pane.hover({ position: { x: 6, y: 16 } })
  await pane.page().mouse.wheel(0, distance)
  await expect(pane).toHaveJSProperty('scrollTop', distance)
  return distance
}

// Preserve the real selected record and append enough preview rows to force overflow.
async function extendList(page: Page, collection: string) {
  await page.route('**/apis/core/v1/' + collection + '?*', async route => {
    const response = await route.fetch()
    const json = await response.json()
    const extra = Array.from({ length: 20 }, (_, index) => ({
      ...json.items[0], id: 'extra-' + index, title: 'Extra row ' + index,
    }))
    await route.fulfill({ response, json: { ...json, items: [...json.items, ...extra] } })
  })
}

test('Message fits short and long records and scrolls the list and detail independently', async ({ page }) => {
  await page.goto(main + '/console/message')
  const list = page.getByLabel('最近消息')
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

test('Message keeps filtered rows, read errors and the footer reachable at low heights', async ({ page, request }) => {
  const response = await request.get(main + '/apis/core/v1/trigger-messages?limit=1')
  const { threadId } = (await response.json()).items[0]
  await page.goto(main + '/console/message')
  const list = page.getByLabel('最近消息')
  await list.getByRole('button', { name: '按线程 ID 筛选' }).click()
  await list.getByRole('textbox').fill(threadId)
  await list.getByRole('button', { name: '筛选', exact: true }).click()
  await expect(list.getByRole('link', { name: '清除筛选' })).toBeVisible()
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
  test(`${name} fills the workspace with its list or its two detail columns on resize`, async ({ page }) => {
    await page.goto('/console/' + name.toLowerCase())
    const list = page.getByLabel('最近的 ' + name)
    const detail = page.getByRole('region', { name: name + ' 详情', exact: true })
    const overview = detail.getByRole('region', { name: '基础信息' })
    const sidebar = detail.getByLabel(name + ' 侧栏', { exact: true })
    const first = list.getByRole('link').first()
    await expect(first).toBeVisible()
    await expect(detail).toHaveCount(0)
    await checkPanes(page, [list])
    const width = await list.evaluate(node => node.clientWidth)
    await extendList(page, name.toLowerCase() + 's')
    await page.getByRole('button', { name: '刷新', exact: true }).click()
    const last = list.getByRole('link', { name: /Extra row 19/ })
    await expect(last).toBeVisible()
    await checkPanes(page, [list])
    await page.setViewportSize({ width: 1440, height: 420 })
    await scrollToEnd(list.locator('.object-scroll'))
    await expect(last).toBeInViewport()
    await expect(list.getByRole('heading')).toBeInViewport()
    expect(await page.evaluate(() => scrollY)).toBe(0)

    await first.scrollIntoViewIfNeeded()
    const href = await first.evaluate((link: HTMLAnchorElement) => link.href)
    await first.click()
    await expect(page).toHaveURL(href)
    await expect(list).toHaveCount(0)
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
    await page.setViewportSize({ width: 1440, height: 420 })
    await scrollToEnd(detail)
    await expect(sidebar).toBeInViewport()
    await expect(sidebar.getByText('打开 Session', { exact: true })).toBeInViewport()
    const metrics = sidebar.getByRole('link', { name: '查看 Metrics' })
    await metrics.scrollIntoViewIfNeeded()
    await expect(metrics).toBeInViewport()
    expect(await page.evaluate(() => scrollY)).toBe(0)
  })
}

for (const [view, listName, detailName] of [
  ['message', '最近消息', '消息详情'],
  ['issue', '最近的 Issue', 'Issue 详情'],
  ['ticket', '最近的 Ticket', 'Ticket 详情'],
]) {
  test(`${view} shows one pane at a time and returns to the selected row on mobile`, async ({ page }) => {
    await page.setViewportSize({ width: 390, height: 844 })
    await page.goto((view === 'message' ? main : routing) + '/console/' + view)
    const list = page.getByLabel(listName, { exact: true })
    const detail = page.getByLabel(detailName, { exact: true })
    const row = list.getByRole('link').last()
    await expect(row).toBeVisible()
    await expect(detail).toBeHidden()
    await checkPanes(page, [list], 390)
    await row.click()
    await expect(detail.getByRole('button', { name: '复制链接' })).toBeVisible()
    await expect(list).toBeHidden()
    await checkPanes(page, [detail], 390)
    await detail.getByRole('link', { name: /^返回.*列表/ }).click()
    await expect(row).toBeFocused()
    if (view === 'message') await expect(row).toHaveAttribute('aria-current', 'true')
    await expect(row).toBeInViewport()
    await expect(detail).toBeHidden()
  })
}
