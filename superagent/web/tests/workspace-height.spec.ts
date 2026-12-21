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
        const rows = node.querySelector(':scope > :is(.object-scroll, .conversation-issues, .conversation-scroll)')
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
  test(`${name} aligns the overview and properties with the list on selection and resize`, async ({ page }) => {
    await page.goto('/console/' + name.toLowerCase())
    const list = page.getByLabel('最近的 ' + name)
    const detail = page.getByRole('region', { name: name + ' 详情', exact: true })
    const overview = detail.locator('.detail-body, .ticket-overview')
    const properties = detail.getByLabel(name + ' 属性', { exact: true })
    const selected = list.locator('a[aria-current="true"]')
    await expect(selected).toBeVisible()
    const href = await selected.evaluate((link: HTMLAnchorElement) => link.href)
    for (const explicit of [false, true]) {
      if (explicit) {
        await selected.click()
        await expect(page).toHaveURL(href)
      }
      await expect(properties).toBeVisible()
      await checkPanes(page, [list, detail])
      for (const panel of [overview, properties]) {
        expect(await panel.evaluate(node => node.getBoundingClientRect().top)).toBe(24)
      }
      await expect(overview.locator('.source-line code')).toHaveText(new URL(href).searchParams.get('id')!)
      await expect(overview.getByRole('button', { name: '复制链接' })).toBeInViewport()
    }

    await extendList(page, name.toLowerCase() + 's')
    await page.getByRole('button', { name: '刷新', exact: true }).click()
    const last = list.getByRole('link', { name: /Extra row 19/ })
    await expect(last).toBeVisible()
    await checkPanes(page, [list, detail])
    await page.setViewportSize({ width: 1440, height: 420 })
    const rows = list.locator('.object-scroll')
    const position = await scrollToEnd(rows)
    await expect(last).toBeInViewport()
    await expect(detail).toHaveJSProperty('scrollTop', 0)
    await scrollToEnd(detail)
    await expect(rows).toHaveJSProperty('scrollTop', position)
    await expect(list.getByRole('heading')).toBeInViewport()
    expect(await page.evaluate(() => scrollY)).toBe(0)
  })
}

for (const [view, listName, detailName] of [
  ['message', '最近消息', '消息详情'],
  ['issue?list=1', '最近的 Issue', 'Issue 详情'],
  ['ticket?list=1', '最近的 Ticket', 'Ticket 详情'],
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
    await expect(row).toHaveAttribute('aria-current', 'true')
    await expect(row).toBeInViewport()
    await expect(detail).toBeHidden()
  })
}

test('Issue conversation panes fill the viewport and keep the timeline controls visible', async ({ page, context }) => {
  await page.goto('/console/issue-conversation')
  const timeline = page.getByRole('region', { name: '群聊时间线' })
  const latest = timeline.getByRole('button', { name: '跳到最新' })
  await expect(latest).toBeVisible()
  const issues = page.getByLabel('Issues', { exact: true })
  const group = page.getByLabel('群组信息')
  await expect(group.getByRole('link', { name: /^Review blocked build/ })).toBeVisible()
  await checkPanes(page, [issues, timeline, group])
  await expect(latest).toBeInViewport()

  await extendList(page, 'issues')
  await extendList(page, 'tickets')
  await page.getByRole('button', { name: '刷新', exact: true }).click()
  await expect(issues.getByText('Extra row 19')).toBeVisible()
  await expect(group.getByText('Extra row 19')).toBeVisible()
  await checkPanes(page, [issues, timeline, group])
  await page.setViewportSize({ width: 1440, height: 600 })
  const rows = issues.getByRole('list')
  const messages = timeline.getByLabel('会话记录')
  const position = await scrollToEnd(rows)
  const end = await scrollToEnd(messages)
  await scrollToEnd(group)
  await expect(group.getByRole('link', { name: /查看 Issue 记录/ })).toBeInViewport()
  await expect(rows).toHaveJSProperty('scrollTop', position)
  await expect(messages).toHaveJSProperty('scrollTop', end)
  await expect(latest).toBeInViewport()

  await context.setOffline(true)
  const alert = page.getByRole('alert').filter({ hasText: '浏览器已离线' })
  await expect(alert).toBeInViewport()
  expect(await timeline.evaluate(node => innerHeight - node.getBoundingClientRect().bottom)).toBe(24)
  await expect(latest).toBeInViewport()
})

test('stacked conversation keeps the timeline footer outside the message scroller', async ({ page }) => {
  await page.goto('/console/issue-conversation')
  const timeline = page.getByRole('region', { name: '群聊时间线' })
  await expect(timeline.getByRole('button', { name: '跳到最新' })).toBeVisible()
  for (const width of [780, 390]) {
    await page.setViewportSize({ width, height: 844 })
    expect(await timeline.evaluate(node => node.scrollHeight - node.clientHeight)).toBe(0)
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(width)
  }
})
