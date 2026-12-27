import { expect } from '@playwright/test'
import { observerTest as test, routingTest } from './browser-fixtures'
import { routing as routingURL } from './endpoints.mjs'


routingTest('Issue, Ticket and Trigger workspaces preserve cross-view links and explicit acceptance', async ({
  page,
  request,
}, testInfo) => {
  const errors: string[] = []
  page.on('pageerror', (error) => errors.push(error.message))
  page.on('request', (r) => {
    if (r.url().includes('/v1/')) {
      expect(r.method()).toBe('GET')
      expect(r.headers()['authorization']).toBeUndefined()
    }
  })
  const { items: issues } = await (await request.get(routingURL + '/apis/core/v1/issues')).json()
  const { id: issueID } = issues.find((record: { title: string }) => record.title === 'Observer routing Issue')
  const otherIssue = issues.find((record: { id: string }) => record.id !== issueID).id
  const issueURL = routingURL + '/console/issue?id=' + issueID
  await page.goto(issueURL)
  await expect(page.locator('html')).toHaveAttribute('lang', 'zh-CN')
  const issue = page.getByRole('article', { name: '当前 Issue' })
  const nav = page.getByRole('navigation', { name: '观察视角' })
  await expect(nav.getByRole('link', { name: '看板', exact: true })).toHaveAttribute('aria-current', 'page')
  await issue.getByRole('link', { name: '消息', exact: true }).click()
  const returned = issue.locator('li[data-kind="route_request"]')
  const messageRequested = Promise.withResolvers<void>()
  const releaseMessage = Promise.withResolvers<void>()
  await page.route('**/apis/core/v1/trigger-messages/*', async route => {
    messageRequested.resolve()
    await releaseMessage.promise
    await route.continue()
  }, { times: 1 })
  const messageLink = returned.getByRole('link', { name: '查看此消息' })
  try {
    await returned.locator('summary').click()
    await messageRequested.promise
    await expect(returned).toContainText('Observer return reason')
    await expect(returned).toContainText('Session 已受理')
    await expect(messageLink).toHaveCount(0)
  } finally {
    releaseMessage.resolve()
  }
  await expect(messageLink).toHaveAttribute('href', /[?&]threadId=dws%3A/)
  await messageLink.click()
  const message = page.getByRole('article', { name: '当前消息' })
  await message.getByText('查看全文', { exact: true }).click()
  await expect(message.getByTestId('message-body')).toHaveText('Original input observer-routing')
  await message.getByRole('button', { name: 'Router', exact: true }).first().click()
  await expect(message.getByRole('region', { name: '路径详情' })).toContainText('已忽略 · Observer ignore reason')
  await expect(page.getByRole('button', { name: '按线程 ID 筛选' })).toHaveText(/^dws:/)
  await page.goBack()
  await issue
    .getByRole('region', { name: 'Ticket 子任务' })
    .getByRole('link', { name: /Verify sample build/ })
    .click()
  const ticket = page.getByRole('article', { name: '当前 Ticket' })
  await ticket.getByRole('button',{name:'启动 Ticket Session'}).click()
  await expect(ticket).toContainText('Run the sample build and inspect its exit code.')
  const profile = ticket.getByRole('region', { name: '执行配置' })
  await expect(profile.getByText('运行时', { exact: true }).locator('xpath=following-sibling::dd[1]')).toHaveText('agent')
  await expect(profile.getByText('模型', { exact: true }).locator('xpath=following-sibling::dd[1]')).toHaveText('ticket-model')
  await expect(profile.getByText('推理强度', { exact: true }).locator('xpath=following-sibling::dd[1]')).toHaveText('medium')
  await ticket.getByRole('button', { name: 'Ticket 回复' }).click()
  await expect(ticket.getByRole('link', { name: '查看关联会话' })).toHaveAttribute('href', /view=session-bindings&id=/)
  const ticketID = new URL(page.url()).searchParams.get('id')
  await page.goto(routingURL + '/console/ticket?id=' + ticketID)
  await page.reload()
  await expect(nav.getByRole('link', { name: '看板' })).toHaveAttribute('aria-current', 'page')
  await ticket.getByRole('button', { name: '验收 Ticket' }).click()
  await expect(ticket).toContainText('Reviewed the sample build log')
  await expect(ticket.locator('.ticket-event-detail a').first()).toHaveAttribute('href',/view=internal-events/)
  await ticket.getByRole('region', { name: '父 Issue' }).getByRole('link', { name: /Observer routing Issue/ }).click()
  await issue.getByRole('link', { name: '打开 Session' }).click()
  const bindingId = new URL(page.url()).searchParams.get('id')!
  await expect(page.getByLabel('Session 摘要')).toContainText(bindingId)
  await page.goto(routingURL + '/console/?view=session-bindings&id=' + encodeURIComponent(bindingId))
  const binding = page.getByRole('dialog')
  await expect(binding).toContainText('MASS Session')
  await expect(binding.getByText('运行时', { exact: true }).locator('xpath=following-sibling::dd[1]')).toHaveText('agent')
  await expect(binding.getByText('模型', { exact: true }).locator('xpath=following-sibling::dd[1]')).toHaveText('issue-model')
  await expect(binding.getByText('推理强度', { exact: true }).locator('xpath=following-sibling::dd[1]')).toHaveText('Agent 默认')
  expect(errors).toEqual([])
  const issueEvents = `${routingURL}/apis/core/v1/issues/${issueID}/activity?filter=message`
  const first = await (await request.get(`${issueEvents}&limit=1&order=newest`)).json()
  expect(first.items.map((row: { kind: string }) => row.kind)).toEqual(['routed_message'])
  const cursor = encodeURIComponent(first.nextCursor)
  const next = await (await request.get(`${issueEvents}&limit=1&order=newest&cursor=${cursor}`)).json()
  expect(next.items.map((row: { kind: string }) => row.kind)).toEqual(['routed_message'])
  const scheduledMessage = await (
    await request.get(`${routingURL}/apis/core/v1/trigger-messages/${next.items[0].messageId}`)
  ).json()
  expect(scheduledMessage.source).toBe('core:scheduled-task')
  expect(scheduledMessage.content).toEqual([{ type: 'text', text: 'Review the archived build.' }])
  expect(scheduledMessage.eventId).toBe(next.items[0].eventId)
  expect(next.nextCursor).toBeTruthy()
  const third = await (
    await request.get(`${issueEvents}&limit=1&order=newest&cursor=${encodeURIComponent(next.nextCursor)}`)
  ).json()
  expect(third.items.map((row: { kind: string }) => row.kind)).toEqual(['route_request'])
  expect((await request.get(`${issueEvents}&limit=1&order=oldest&cursor=${cursor}`)).status()).toBe(400)
  expect(
    (
      await request.get(
        `${routingURL}/apis/core/v1/issues/${otherIssue}/activity?filter=message&order=newest&cursor=${cursor}`,
      )
    ).status(),
  ).toBe(400)
})

test('Narrow Trigger view shows the original and supports pagination without page overflow', async ({
  page,
  request,
}, testInfo) => {
  await page.setViewportSize({ width: 390, height: 844 })
  const {
    items: [original],
  } = await (await request.get('/apis/core/v1/trigger-messages?limit=1')).json()
  await page.goto(`/console/message?id=${original.id}`)
  const message = page.getByRole('article', { name: '当前消息' })
  await expect(message.getByTestId('message-body')).toContainText('Long original text '.repeat(1500))
  await message.getByText('查看全文', { exact: true }).click()
  await expect(message.getByTestId('message-body')).toBeVisible()
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(390)
  await page.screenshot({ path: testInfo.outputPath('trigger-narrow.png'), animations: 'disabled' })
  await page.getByRole('link', { name: '返回消息列表' }).click()
  await expect(page.getByText('已显示 50 条消息')).toBeVisible()
  await page.getByRole('button', { name: '加载更多' }).click()
  await expect(page.getByRole('button', { name: '加载更多' })).toHaveCount(0)
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(390)
  const reads = ['active', 'blocked', 'completed', 'canceled'].map(status =>
    page.waitForResponse(response => {
      const url = new URL(response.url())
      return url.pathname === '/apis/core/v1/board/lane' && url.searchParams.get('status') === status && response.ok()
    }))
  await page.getByRole('link', { name: '看板', exact: true }).click()
  for (const response of await Promise.all(reads)) expect((await response.json()).items).toEqual([])
  const board = page.getByLabel('Issue 与 Ticket 看板')
  await expect(board.getByRole('region').locator('header > span')).toHaveText(['0', '0', '0', '0'])
  await expect(board.getByRole('link')).toHaveCount(0)
})
