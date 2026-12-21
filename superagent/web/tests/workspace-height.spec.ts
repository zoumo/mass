import { expect, test, type Locator, type Page } from '@playwright/test'
import { routing } from './endpoints.mjs'

test.use({ baseURL: routing })

async function checkPanes(page: Page, panes: Locator[]) {
  for (const height of [900, 600]) {
    await page.setViewportSize({ width: 1440, height })
    for (const pane of panes) {
      const edges = await pane.evaluate(node => {
        const { top, bottom } = node.getBoundingClientRect()
        return [top, innerHeight - bottom]
      })
      expect(edges, String(pane)).toEqual([24, 24])
    }
    expect(await page.evaluate(() => document.documentElement.scrollHeight)).toBe(height)
  }
}

for (const name of ['Issue', 'Ticket']) {
  test(`${name} fills the workspace with its list or its two detail columns on resize`, async ({ page }) => {
    await page.goto('/console/' + name.toLowerCase())
    const list = page.getByLabel('最近的 ' + name)
    const detail = page.getByRole('region', { name: name + ' 详情', exact: true })
    const overview = detail.locator('.detail-body, .ticket-overview')
    const properties = detail.getByLabel(name + ' 属性', { exact: true })
    const first = list.getByRole('link').first()
    await expect(first).toBeVisible()
    await expect(detail).toHaveCount(0)
    await checkPanes(page, [list])
    const width = await list.evaluate(node => node.clientWidth)
    const href = await first.evaluate((link: HTMLAnchorElement) => link.href)
    await first.click()
    await expect(page).toHaveURL(href)
    await expect(list).toHaveCount(0)
    await expect(properties).toBeVisible()
    await checkPanes(page, [detail])
    for (const panel of [overview, properties]) {
      expect(await panel.evaluate(node => node.getBoundingClientRect().top)).toBe(24)
    }
    const sidebar = await properties.evaluate(node => node.getBoundingClientRect().width)
    expect(sidebar).toBeGreaterThanOrEqual(260)
    expect(sidebar).toBeLessThanOrEqual(300)
    expect(await overview.evaluate(node => node.clientWidth)).toBeGreaterThan(width - sidebar - 20)
    await expect(overview.locator('.source-line code')).toHaveText(new URL(href).searchParams.get('id')!)
    await expect(overview.getByRole('button', { name: '复制链接' })).toBeInViewport()
  })
}

test('Issue conversation panes fill the viewport and keep the timeline controls visible', async ({ page, context }) => {
  await page.goto('/console/issue-conversation')
  const timeline = page.getByRole('region', { name: '群聊时间线' })
  const latest = timeline.getByRole('button', { name: '跳到最新' })
  await expect(latest).toBeVisible()
  const issues = page.getByLabel('Issues', { exact: true })
  const group = page.getByLabel('群组信息')
  await checkPanes(page, [issues, timeline, group])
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
