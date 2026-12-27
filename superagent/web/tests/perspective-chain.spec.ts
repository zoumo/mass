import { expect, type Page } from '@playwright/test'
import { messagePathTest as test, fixtureEndpoint } from './browser-fixtures'
import { fixtureOrigin } from './endpoints.mjs'

type Ticket = { id: string; title: string; issueId: string }

for (const [size, width, height] of [
  ['desktop', 1380, 920],
  ['narrow', 390, 844],
] as const) {
  test(`follow one persisted message through Router, Issue, Ticket and back to the source message (${size})`, async ({
    page,
    context,
    request,
    fixtureEndpoints,
  }, info) => {
    const endpoint = await fixtureOrigin(request, 'message-path-fixture', fixtureEndpoint(fixtureEndpoints, 'message-path'))
    const get = async (path: string) => (await request.get(endpoint + '/apis/core/v1/' + path)).json()
    const messages = (await get('trigger-messages?limit=200')).items
    const msg = messages.find((m: { sourceMessageId: string }) => m.sourceMessageId === 'observer-path-rerouted')
    const issue = (await get('issues')).items.find((t: { title: string }) => t.title === '值班交接与发布后验证')
    const tickets: Ticket[] = (await get('tickets?messageId=' + msg.id)).items
    const ticket = tickets.find((i) => i.issueId === issue.id)!
    expect(ticket.issueId).toBe(issue.id)
    const methods = new Set<string>()
    const errors: string[] = []
    page.on('pageerror', (e) => errors.push(e.message))
    page.on('request', (req) => {
      const path = new URL(req.url()).pathname
      expect(path).not.toMatch(/^\/v1(?:\/|$)/)
      if (path.startsWith('/apis/')) {
        expect(path).toMatch(/^\/apis\/core\/v1\//)
        methods.add(req.method())
      }
    })
    await context.grantPermissions(['clipboard-read', 'clipboard-write'])
    await page.addInitScript(() => {
      document.addEventListener(
        'securitypolicyviolation',
        (ev) => (document.documentElement.dataset.cspViolation = ev.effectiveDirective),
      )
    })
    await page.setViewportSize({ width, height })
    const documentResponse = await page.goto(endpoint + '/console/message')
    expect(documentResponse?.headers()['content-security-policy']).toContain("script-src 'self'")
    const capture = async (name: string) => {
      expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(width)
      await page.screenshot({ path: info.outputPath(name + '-' + size + '.png'), animations: 'disabled' })
    }
    const verifyCopy = async (area: ReturnType<Page['locator']>) => {
      await area.getByRole('button', { name: '复制链接' }).click()
      const copied = new URL(await page.evaluate(() => navigator.clipboard.readText()))
      expect(copied.pathname + copied.search).toBe(new URL(page.url()).pathname + new URL(page.url()).search)
    }
    await expect(page.getByRole('heading', { name: 'Message', exact: true })).toBeVisible()
    await page
      .getByRole('complementary', { name: '最近消息' })
      .getByRole('link', { name: /发布前检查/ })
      .click()
    const graph = page.getByRole('region', { name: '消息路径' })
    await expect(graph.getByRole('button', { name: 'Issue 发布准备' }).first()).toBeVisible()
    await page.evaluate(() => scrollTo(0, 0))
    await capture('message')
    const edge = graph.locator('[data-event-id]').first()
    await edge.focus()
    await page.keyboard.press('Enter')
    const facts = graph.getByRole('region', { name: '路径详情' })
    await expect(facts).toBeFocused()
    await expect(facts).toContainText('登记时间')
    await facts.scrollIntoViewIfNeeded()
    await capture('delivery')
    await page.keyboard.press('Escape')
    await expect(edge).toBeFocused()
    await graph.getByRole('button', { name: 'Router', exact: true }).first().click()
    await facts.getByRole('link', { name: '查看 Router' }).click()
    const router = page.locator('article[data-message-id="' + msg.id + '"]')
    await expect(router.getByRole('button', { expanded: true })).toBeVisible()
    await expect(router).toContainText('发布准备与值班交接分别核对各自的检查项')
    await page.getByRole('combobox', { name: '最近路由消息每页条数' }).selectOption('50')
    const routerURL = page.url()
    await verifyCopy(router)
    await page.reload()
    await expect(page.getByRole('combobox', { name: '最近路由消息每页条数' })).toHaveValue('50')
    await expect(router.getByRole('heading', { name: '路由事件记录' })).toBeVisible()
    await router.locator('.router-toggle').scrollIntoViewIfNeeded()
    await capture('router')
    await router.locator('.router-reasons').getByRole('link', { name: issue.title, exact: true }).click()
    const issueView = page.getByRole('article', { name: '当前 Issue' })
    await expect(issueView.getByRole('heading', { name: issue.title, exact: true })).toBeVisible()
    await issueView
      .getByRole('navigation', { name: '筛选活动' })
      .getByRole('link', { name: 'Ticket', exact: true })
      .click()
    await verifyCopy(issueView)
    const issueURL = page.url()
    await page.goBack()
    await page.goBack()
    await expect(page).toHaveURL(routerURL)
    await page.goForward()
    await page.goForward()
    await expect(page).toHaveURL(issueURL)
    await expect(issueView.locator('.issue-feed > li').first()).toBeVisible()
    await page.evaluate(() => scrollTo(0, 0))
    await capture('issue')
    await issueView
      .getByRole('region', { name: 'Ticket 子任务' })
      .getByRole('link', { name: new RegExp(ticket.title) })
      .click()
    const ticketView = page.getByRole('article', { name: '当前 Ticket' })
    await expect(ticketView.getByRole('heading', { name: ticket.title })).toBeVisible()
    await page.evaluate(() => scrollTo(0, 0))
    await capture('ticket')
    await verifyCopy(ticketView)
    await ticketView.getByRole('button', {name:'启动 Ticket Session'}).click()
    const material = ticketView.getByRole('link', { name: msg.id, exact: true })
    await expect(material).toHaveAttribute('href', new RegExp(msg.id))
    await material.click()
    await page.getByText('查看全文', { exact: true }).click()
    await expect(page.getByTestId('message-body')).toHaveText(msg.content[0].text)
    expect(new URL(page.url()).searchParams.get('id')).toBe(msg.id)
    expect([...methods]).toEqual(['GET'])
    expect(errors).toEqual([])
    expect(await page.locator('html').getAttribute('data-csp-violation')).toBeNull()
  })
}

for (const width of [1380, 390]) {
  test(`navigation and board cards open populated flows at ${width}px`, async ({ page, request, fixtureEndpoints }, info) => {
    const endpoint = await fixtureOrigin(request, 'message-path-fixture', fixtureEndpoint(fixtureEndpoints, 'message-path'))
    await page.setViewportSize({ width, height: width === 390 ? 844 : 920 })
    await page.goto(endpoint + '/console/')
    const tabs = page.getByRole('navigation', { name: '观察视角' })
    for (const [tab, region] of [
      ['Message', '消息路径'],
      ['Router', 'Router 处理流程'],
      ['Issue', 'Issue 活动流程'],
      ['Ticket', 'Ticket 进展流程'],
    ]) {
      const detail = tab === 'Issue' || tab === 'Ticket'
      const link = tabs.getByRole('link', { name: detail ? '看板' : tab, exact: true })
      await link.click()
      if (detail) {
        const card = page.getByLabel('Issue 与 Ticket 看板').getByRole('link', { name: new RegExp('^' + tab) }).first()
        const href = await card.getAttribute('href')
        await card.click()
        await expect(page).toHaveURL(endpoint + href)
      } else {
        await expect(page).toHaveURL(`${endpoint}/console/${tab.toLowerCase()}`)
      }
      await expect(link).toHaveAttribute('aria-current', 'page')
      if (tab === 'Message' && width === 390) {
        await page.getByRole('complementary', { name: '最近消息' }).getByRole('link').first().click()
      }
      const graph = page.getByRole('region', { name: region, exact: true })
      await expect(graph).toBeVisible()
      const businessArea =
        tab === 'Router'
          ? page.getByRole('region', { name: '最近路由消息' })
          : page.getByRole('article', { name: '当前' + (tab === 'Message' ? '消息' : ' ' + tab), exact: true })
      await expect(businessArea).toBeVisible()
      if (tab === 'Router') await expect(businessArea.locator('[data-message-id]').first()).toBeVisible()
      else await expect(businessArea.getByRole('heading', { level: 2 }).first()).toBeVisible()
      if (tab==='Message') {
        await expect(graph.locator('.path-node').first()).toBeVisible()
      } else {
        const lane = graph.locator('[data-flow-id]').first()
        await expect(lane.locator('.flow-node').nth(1)).toBeVisible()
        await expect(lane.locator('.flow-edge').first()).toContainText(/\S/)
      }
      await expect(graph).not.toContainText(/正在读取|读取失败/)
      expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(width)
      await graph.scrollIntoViewIfNeeded()
      await page.screenshot({
        path: info.outputPath('tab-' + tab.toLowerCase() + '-' + width + '.png'),
        animations: 'disabled',
      })
    }
  })
}
