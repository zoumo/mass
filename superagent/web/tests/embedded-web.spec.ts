import { expect } from '@playwright/test'
import { fixtureEndpoint, observerTest, routingTest, usingFixtures } from './browser-fixtures'
import { fixtureOrigin, main, routing } from './endpoints.mjs'

observerTest('Core redirects to the console, serves built assets, and applies the HTTP boundary', async ({ page, request }) => {
  for (const path of ['/', '/console']) {
    const redirect = await request.get(path + '?view=internal-events', { maxRedirects: 0 })
    expect(redirect.status()).toBe(308)
    expect(redirect.headers()['location']).toBe('/console/?view=internal-events')
  }
  const stylesheet = page.waitForResponse(result => result.url().startsWith(main + '/console/assets/') && result.url().endsWith('.css'))
  const response = await page.goto('/?view=internal-events')
  expect(response?.status()).toBe(200)
  await expect(page).toHaveURL(main + '/console/?view=internal-events')
  expect(response?.headers()).toMatchObject({
    'x-content-type-options': 'nosniff',
    'referrer-policy': 'no-referrer',
    'cross-origin-resource-policy': 'same-origin',
    'cache-control': 'no-store',
  })
  expect(response?.headers()['content-security-policy']).toContain("script-src 'self'; style-src 'self'; style-src-attr 'unsafe-inline'; connect-src 'self'")
  await expect(page).toHaveTitle('Superagent Web')
  await expect(page.getByRole('link', { name: 'Superagent Web 首页' })).toBeVisible()
  await expect(page.getByText('核心服务已就绪', { exact: true })).toBeVisible()

  const asset = await page.locator('script[type="module"]').getAttribute('src')
  expect(asset).toMatch(/^\/console\/assets\/.+\.js$/)
  const css = await stylesheet
  expect(css.status()).toBe(200)
  expect(css.headers()['content-type']).toContain('text/css')
  const code = await request.get(asset!)
  expect(code.status()).toBe(200)
  expect(code.headers()['content-type']).toContain('javascript')
  expect((await request.head(asset!)).status()).toBe(200)
  for (const path of ['/console/', '/console/ticket', '/console/issue', '/console/new/deep/page']) {
    const head = await request.head(path + '?id=fixture')
    expect(head.status(), path).toBe(200)
    expect(head.headers()['content-type']).toContain('text/html')
    expect(await head.body()).toHaveLength(0)
  }
  await page.goto('/console/watchdog')
  await expect(page.getByRole('link', { name: 'Watchdog', exact: true })).toHaveCount(0)
  await expect(page.getByLabel('Issue 与 Ticket 看板')).toBeVisible()
  await page.getByRole('link', { name: 'Sessions', exact: true }).click()
  await expect(page).toHaveURL(main + '/console/sessions')
  await expect(page.getByRole('link', { name: 'Superagent Web 首页' })).toBeVisible()

  for (const path of ['/', '/console/ticket', asset!]) {
    const result = await request.post(path)
    expect(result.status(), path).toBe(405)
    expect(result.headers()['allow']).toBe('GET, HEAD')
  }
  for (const path of ['/console/assets', '/console/assets/', '/console/assets/missing', '/console/assets/missing.js',
    '/console/missing.css', '/console/index.html', '/assets/', '/assets/missing.js', '/ticket', '/issue', '/unknown', '/superagent', '/superagent/',
    '/superagent/issue', '/v1/core/issues', '/massd/jsonrpc', '/apis', '/apis/unknown', '/apis/core/v1/unknown',
    '/apis/massd/unknown', '/status/unknown', '/livez/unknown', '/readyz/unknown']) {
    const result = await request.get(path)
    expect(result.status(), path).toBe(404)
    expect(result.headers()['content-type']).not.toContain('text/html')
  }

  const query = '/apis/core/v1/threads'
  expect((await request.get(query, { headers: { Origin: main, 'Sec-Fetch-Site': 'same-origin' } })).status()).toBe(200)
  const forged = { Forwarded: 'proto=https;host=foreign.example', 'X-Forwarded-Host': 'foreign.example' }
  for (const path of ['/', '/console/', asset!, query, '/apis/massd/readyz']) {
    expect((await request.get(path, { headers: { ...forged, Origin: 'http://foreign.example' } })).status()).toBe(403)
    expect((await request.get(path, { headers: { ...forged, Origin: main, 'Sec-Fetch-Site': 'cross-site' } })).status()).toBe(403)
  }
  const operator = '/apis/core/v1/session-bindings/example/runtime-evidence'
  expect((await request.get(operator)).status()).toBe(401)
  expect((await request.get(operator.replace('/runtime-', '/%72untime-'))).status()).toBe(404)
  expect((await request.get(operator, { headers: { 'Sec-Fetch-Site': 'same-origin' } })).status()).toBe(403)
  for (const path of ['/livez', '/readyz', '/status']) {
    const probe = await request.get(path)
    expect(probe.status(), path).toBe(200)
    expect(probe.headers()['content-type']).toContain('application/json')
  }
})

routingTest('direct Ticket and Issue URLs retain query and selection after refresh', async ({ page, request }) => {
  const tickets = await request.get(routing + '/apis/core/v1/tickets?limit=1')
  expect(tickets.ok()).toBe(true)
  const { id, title, issueId } = (await tickets.json()).items[0]
  const issue = await request.get(routing + '/apis/core/v1/issues/' + issueId)
  expect(issue.ok()).toBe(true)
  const issueTitle = (await issue.json()).title
  for (const [path, name, heading] of [
    [`/console/ticket?id=${id}&issueId=${issueId}`, '当前 Ticket', title],
    [`/console/issue?id=${issueId}&filter=message`, '当前 Issue', issueTitle],
  ]) {
    const url = routing + path
    const detail = page.getByRole('article', { name }).getByRole('heading', { name: heading, exact: true })
    expect((await page.goto(url))?.status()).toBe(200)
    await expect(detail).toBeVisible()
    expect((await page.reload())?.status()).toBe(200)
    await expect(page).toHaveURL(url)
    await expect(detail).toBeVisible()
  }
})

const telemetryPath = '/apis/core/v1/telemetry/'
const telemetrySignals = ['traces', 'metrics'] as const

for (const [mode, traces, metrics] of [
  ['disabled', false, false],
  ['traces', true, false],
  ['metrics', false, true],
  ['both', true, true],
] as const) {
  const test = usingFixtures(mode)
  test(`Web reports only enabled telemetry when ${mode}`, async ({ page, request, fixtureEndpoints }) => {
    const audit = fixtureEndpoint(fixtureEndpoints, mode)
    const endpoint = await fixtureOrigin(request, 'web-telemetry-' + mode, audit)
    const enabled = { traces, metrics }
    const posts: string[] = []
    page.on('request', req => {
      if (req.method() === 'POST' && new URL(req.url()).pathname.startsWith(telemetryPath)) posts.push(req.url())
    })
    const caps = page.waitForResponse(endpoint + telemetryPath + 'capabilities')
    const receivedBefore = await (await request.get(audit + '/web-telemetry')).json()
    const reports = telemetrySignals.filter(signal => enabled[signal]).map(signal =>
      page.waitForResponse(resp => resp.url() === endpoint + telemetryPath + signal && resp.request().method() === 'POST'),
    )
    await page.goto(endpoint + '/console/?view=internal-events')
    const capabilities = await caps
    expect(capabilities.status()).toBe(200)
    expect(capabilities.headers()['cache-control']).toBe('no-store')
    expect(await capabilities.json()).toEqual(enabled)
    const refresh = page.getByRole('button', { name: '刷新', exact: true })
    if (reports.length > 0) {
      await expect.poll(async () => {
        await refresh.click()
        return telemetrySignals.filter(signal => enabled[signal]).every(signal =>
          posts.includes(endpoint + telemetryPath + signal),
        )
      }, { timeout: 12000, intervals: [200, 500, 1000] }).toBe(true)
    } else {
      await refresh.click()
    }
    for (const response of await Promise.all(reports)) expect(response.status()).toBe(200)
    for (const signal of telemetrySignals.filter(signal => !enabled[signal])) {
      const response = await request.post(endpoint + telemetryPath + signal, {
        headers: { 'Content-Type': 'application/x-protobuf' }, data: Buffer.alloc(0),
      })
      expect(response.status()).toBe(404)
    }
    // The browser metrics reader waits five seconds for its first report.
    if (!metrics) {
      await expect(page.waitForRequest(req => req.method() === 'POST' && req.url().endsWith(telemetryPath + 'metrics'),
        { timeout: 5500 })).rejects.toThrow(/Timeout/)
    }
    expect([...new Set(posts)].sort()).toEqual(telemetrySignals.filter(signal => enabled[signal])
      .map(signal => endpoint + telemetryPath + signal).sort())
    const receivedAfter = await (await request.get(audit + '/web-telemetry')).json()
    for (const signal of telemetrySignals) {
      if (enabled[signal]) expect(receivedAfter[signal]).toBeGreaterThan(receivedBefore[signal])
    }
  })
}

const bothTest = usingFixtures('both')
bothTest('Web loads without reporting telemetry when capability discovery fails', async ({ page, request, fixtureEndpoints }) => {
  const endpoint = await fixtureOrigin(request, 'web-telemetry-both', fixtureEndpoint(fixtureEndpoints, 'both'))
  const posts: string[] = []
  page.on('request', req => {
    if (req.method() === 'POST' && new URL(req.url()).pathname.startsWith(telemetryPath)) posts.push(req.url())
  })
  await page.route(endpoint + telemetryPath + 'capabilities', route => route.fulfill({ status: 503 }))
  const caps = page.waitForResponse(endpoint + telemetryPath + 'capabilities')
  await page.goto(endpoint + '/console/?view=internal-events')
  expect((await caps).status()).toBe(503)
  await expect(page.getByText('核心服务已就绪', { exact: true })).toBeVisible()
  await page.getByRole('button', { name: '刷新', exact: true }).click()
  await expect(page.waitForRequest(req => req.method() === 'POST' && new URL(req.url()).pathname.startsWith(telemetryPath),
    { timeout: 5500 })).rejects.toThrow(/Timeout/)
  expect(posts).toEqual([])
})

const metricsTest = usingFixtures('metrics')
metricsTest('Web counts a live Session that connects before metrics startup', async ({ page, request, fixtureEndpoints }) => {
  const audit = fixtureEndpoint(fixtureEndpoints, 'metrics')
  const endpoint = await fixtureOrigin(request, 'web-telemetry-metrics', audit)
  const sessions = await request.get(endpoint + '/apis/core/v1/session-bindings')
  expect(sessions.ok()).toBe(true)
  const { id } = (await sessions.json()).items[0]
  let releaseSDK = () => {}
  const pending = new Promise<void>(resolve => { releaseSDK = resolve })
  const sdkAsset = endpoint + '/console/assets/telemetry_sdk-*.js'
  // Advance one metrics export interval per connection state, keeping real HTTP reports.
  const metricInterval = 5000
  await page.clock.install()
  await page.route(sdkAsset, async route => {
    await pending
    await route.continue()
  })
  const sdkRequest = page.waitForRequest(sdkAsset)
  const live = page.getByRole('region', { name: 'Session 实时预览' })
  try {
    await page.goto(endpoint + '/console/?view=session-bindings&id=' + id, { waitUntil: 'domcontentloaded' })
    await sdkRequest
    await expect(live.getByText('实时连接', { exact: true })).toBeVisible()
  } finally {
    releaseSDK()
  }

  const metricURL = endpoint + telemetryPath + 'metrics'
  const nextReport = () => page.waitForResponse(response =>
    response.url() === metricURL && response.request().method() === 'POST',
  )
  const reportedActive = async () => (await (await request.get(audit + '/web-telemetry')).json()).liveActive
  let uploaded = false
  const connectedReport = nextReport().then(response => { uploaded = true; return response })
  const refresh = page.getByRole('button', { name: '刷新 Session 历史', exact: true })
  let firstRefresh = true
  await expect.poll(async () => {
    if (!uploaded) await refresh.click()
    if (firstRefresh && !uploaded) await page.clock.fastForward(metricInterval)
    firstRefresh = false
    return uploaded
  }, { timeout: 12000, intervals: [200, 500, 1000] }).toBe(true)
  expect((await connectedReport).status()).toBe(200)
  expect.soft(await reportedActive()).toBe(1)

  const disconnectedReport = nextReport()
  await page.getByRole('button', { name: '关闭', exact: true }).click()
  await expect(live).toHaveCount(0)
  await page.clock.fastForward(metricInterval)
  expect((await disconnectedReport).status()).toBe(200)
  expect(await reportedActive()).toBe(0)
})
