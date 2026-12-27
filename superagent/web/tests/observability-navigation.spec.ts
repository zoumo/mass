import { expect, type Page } from '@playwright/test'
import { routingTest as test } from './browser-fixtures'
import { routing } from './endpoints.mjs'

test.use({ baseURL: routing })

const traceId = 'a'.repeat(32)
const otherTraceId = 'b'.repeat(32)
const anchor = '2026-11-20T00:00:00Z'
const parent = '1'.repeat(16)
const child = '2'.repeat(16)
const issuePath = '/console/issue?id=mass-i1&filter=ticket'

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => sessionStorage.setItem('observer-paused', 'true'))
})

async function serveTraces(page: Page) {
  const requests: URL[] = []
  await page.route('**/apis/core/v1/telemetry/traces/**', route => {
    const url = new URL(route.request().url())
    requests.push(url)
    const id = url.pathname.split('/').at(-1)
    return route.fulfill({ json: {
      traceId: id, startedAt: anchor, truncated: false, spans: [
        { id: parent, name: 'root request', service: 'core', offsetUs: 0, durationUs: 4200, status: 0,
          eventId: id === otherTraceId ? 'new-event' : undefined },
        { id: child, parentId: parent, name: 'handler', tool: 'reply_issue', service: 'core', offsetUs: 130, durationUs: 610, status: 0 },
      ],
    } })
  })
  return requests
}

test('Span details resize independently and stack below the waterfall', async ({ page }) => {
  await serveTraces(page)
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.goto('/console/trace?id=' + traceId)
  const resize = page.getByRole('separator', { name: '调整 Span 面板宽度' })
  const details = page.getByRole('complementary', { name: 'Span 详情' })
  await resize.press('End')
  await page.reload()
  await expect(details).toHaveCSS('width', '420px')
  await page.setViewportSize({ width: 390, height: 844 })
  await expect(resize).toBeHidden()
  const waterfall = (await page.getByLabel('Trace 瀑布图').boundingBox())!
  expect((await details.boundingBox())!.y).toBeGreaterThan(waterfall.y + waterfall.height)
  await page.setViewportSize({ width: 1440, height: 900 })
  await resize.press('Home')
  await expect(details).toHaveCSS('width', '220px')
})

test('Trace restores waterfall controls and reveals a filtered parent without extra reads', async ({ page }) => {
  const requests = await serveTraces(page)
  await page.goto('/console/trace?' + new URLSearchParams({ id: traceId, at: anchor }))
  const zoom = page.getByLabel('时间轴缩放')
  const tool = page.getByRole('button', { name: /reply_issue/ })
  await zoom.selectOption('4')
  await page.getByRole('button', { name: '折叠 root request' }).click()
  await expect(page.getByRole('button', { name: '展开 root request' })).toBeVisible()
  await expect(tool).toHaveCount(0)
  expect(new URL(page.url()).searchParams.get('collapsed')).toBe(parent)
  await page.getByRole('button', { name: '展开 root request' }).click()
  await tool.click()
  await page.getByRole('button', { name: '折叠 root request' }).click()
  await page.getByRole('button', { name: 'MCP 工具' }).click()
  await expect(tool).toHaveAttribute('aria-pressed', 'true')
  expect(Object.fromEntries(new URL(page.url()).searchParams)).toEqual({
    id: traceId, at: anchor, span: child, tools: '1', zoom: '4', collapsed: parent,
  })
  expect.soft(requests).toHaveLength(1)

  await page.reload()
  await expect(zoom).toHaveValue('4')
  await expect(tool).toHaveAttribute('aria-pressed', 'true')
  await expect(page.getByRole('button', { name: 'MCP 工具' })).toHaveAttribute('aria-pressed', 'true')
  await page.getByRole('button', { name: '跳转父 Span' }).click()
  await expect(page.getByLabel('Span 详情')).toContainText('root request')
  expect(Object.fromEntries(new URL(page.url()).searchParams)).toEqual({ id: traceId, at: anchor, span: parent, zoom: '4' })
  await expect(page.getByRole('button', { name: /root request/, pressed: true })).toBeVisible()
  await expect(tool).toBeVisible()
  expect(requests.map(url => url.searchParams.get('at'))).toEqual([anchor, anchor])
})

test('Trace restores the source filter and a new query uses its own event context', async ({ page }) => {
  await serveTraces(page)
  await page.route('**/internal-events/new-event?*', route => route.fulfill({ json: { issueId: 'mass-i2' } }))
  await page.goto('/console/trace?' + new URLSearchParams({ id: traceId, issueId: 'mass-i1', ticketId: 'mass-i1-t4', returnTo: issuePath }))
  const overview = page.getByRole('region', { name: 'Trace 概览' })
  const issue = overview.getByRole('link', { name: 'Issue · mass-i1' })
  await expect(issue).toBeVisible()
  expect.soft(await issue.getAttribute('href')).toBe(issuePath)
  await page.getByLabel('Trace ID', { exact: true }).fill(otherTraceId)
  await page.getByRole('button', { name: '查询 Trace' }).click()
  await expect(overview).toContainText(otherTraceId)
  expect(Object.fromEntries(new URL(page.url()).searchParams)).toEqual({ id: otherTraceId })
  await expect(overview.getByRole('link', { name: 'Issue · mass-i2' })).toBeVisible()
  await expect(overview.getByRole('link', { name: /Ticket/ })).toHaveCount(0)
  await page.goBack()
  await issue.click()
  await expect(page.getByRole('navigation', { name: '筛选活动' }).getByText('Ticket')).toHaveAttribute('aria-current', 'true')
})

test('Trace links from Issue activity and old bookmarks return to the source Issue', async ({ page }) => {
  await serveTraces(page)
  const issueFeed = (url: URL) => url.pathname.endsWith('/issues/mass-i1/activity') && url.searchParams.get('filter') === 'all'
  await page.route(issueFeed, async route => {
    const response = await route.fetch()
    const result = await response.json()
    result.items[0].traceAssociations = [{ traceId, phase: 'enqueue' }, { traceId, phase: 'dispatch' }]
    await route.fulfill({ response, json: result })
  }, { times: 1 })
  const detail = '/console/issue?id=mass-i1'
  await page.goto(detail)
  const activity = page.getByRole('region', { name: '活动流', exact: true })
  await activity.locator('summary').first().click()
  const link = activity.getByRole('link', { name: '查看 Trace ' + traceId })
  await expect(link).toHaveText('aaaaaa…aaaa')
  await expect(link).toHaveAttribute('title', traceId)
  await link.focus()
  await expect(activity.getByRole('button', { name: '复制 Trace ID' })).toHaveCount(1)
  await link.press('Enter')
  await expect(page.getByRole('region', { name: 'Trace 瀑布图' })).toBeVisible()
  await page.getByRole('button', { name: /reply_issue/ }).click()
  const span = page.getByRole('complementary', { name: 'Span 详情' })
  await expect(span).toContainText('610 µs')
  await span.getByRole('button', { name: '跳转父 Span' }).click()
  await expect(span).toContainText('root request')
  await page.reload()
  await expect(page.getByText('2 spans', { exact: true })).toBeVisible()
  await page.goBack()
  await expect(activity).toBeVisible()

  const returnTo = '/console/issue-conversation?id=mass-i1&event=reply'
  await page.goto('/console/trace?' + new URLSearchParams({ id: traceId, issueId: 'mass-i1', returnTo }))
  const issue = page.getByRole('region', { name: 'Trace 概览' }).getByRole('link', { name: 'Issue · mass-i1' })
  await expect(issue).toHaveAttribute('href', detail)
  await issue.click()
  await expect(page).toHaveURL(routing + detail)
  await expect(activity).toBeVisible()
})

test('Metrics opens the matching source directly and ignores unrelated or external targets', async ({ page }) => {
  const ticketPath = '/console/ticket?id=mass-i1-t4&issueId=mass-i1&filter=current'
  const context = page.getByRole('region', { name: 'Metrics 上下文' })
  const issue = context.getByRole('link', { name: /^Issue ·/ })
  const ticket = context.getByRole('link', { name: /^Ticket ·/ })
  const open = (returnTo: string) => page.goto('/console/metrics?' + new URLSearchParams({ issueId: 'mass-i1', ticketId: 'mass-i1-t4', returnTo }))
  await open(ticketPath)
  await expect(ticket).toHaveAttribute('href', ticketPath)
  await expect(issue).toHaveAttribute('href', /^\/console\/issue\?id=mass-i1(&|$)/)
  for (const invalid of ['https://example.org' + issuePath, '/outside?id=mass-i1', '/console/issue?id=other', 'http://[']) {
    await open(invalid)
    await expect(issue).toHaveAttribute('href', /^\/console\/issue\?id=mass-i1(&|$)/)
  }
  await open(issuePath)
  await issue.click()
  await expect(page.getByRole('navigation', { name: '筛选活动' }).getByText('Ticket')).toHaveAttribute('aria-current', 'true')
})

test('Metrics hover previews other samples after keyboard and click selection without changing the URL', async ({ page }) => {
  const from = Date.UTC(2026, 10, 20) / 1000
  await page.route('**/apis/core/v1/telemetry/performance?*', route => route.fulfill({ json: {
    from, until: from + 120, stepSeconds: 60,
    metrics: [{ id: 'cpu', series: [{ dimensions: {}, points: [[from, 1], [from + 60, 2], [from + 120, 3]] }] }],
  } }))
  await page.goto('/console/metrics?metric=cpu')
  const sample = page.getByRole('slider', { name: 'CPU 使用量采样点' })
  const plot = page.locator('.performance-plot svg')
  await sample.press('Home')
  await expect(sample).toHaveValue('0')
  const width = await plot.evaluate(element => element.getBoundingClientRect().width)
  for (const at of [from, from + 60]) {
    if (at !== from) await plot.click({ position: { x: width / 2, y: 10 } })
    await expect(page).toHaveURL(new RegExp('at=' + at + '$'))
    await plot.hover({ position: { x: width - 2, y: 10 } })
    await expect(sample).toHaveValue('2')
    await expect(page.getByLabel('CPU 使用量样本')).toContainText('3 核')
    expect(new URL(page.url()).searchParams.get('at')).toBe(String(at))
  }
  await page.reload()
  await expect(sample).toHaveValue('1')
})
