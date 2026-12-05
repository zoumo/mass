import { test, expect } from '@playwright/test'
import { audit, routing } from './endpoints.mjs'

test.use({
 baseURL: routing,
 viewport: { width: 1280, height: 1060 },
})

test('Scheduled Trigger Messages and their delivery use the normal read-only views', async ({ page, request }, testInfo) => {
 page.on('request', r => {
  if (r.url().includes('/v1/')) {
   expect(r.method()).toBe('GET')
   expect(r.headers()['authorization']).toBeUndefined()
  }
 })
 await page.goto('/console/?view=messages&mode=records')
 await expect(page.getByText('定时任务', { exact: true }).locator('xpath=following-sibling::dd[1]')).toContainText('已完成')
 await page.getByRole('button', { name: 'Review the archived build.', exact: true }).click()
 const dialog = page.getByRole('dialog')
 await expect(dialog.getByText('core:scheduled-task', { exact: true })).toBeVisible()
 await expect(dialog.getByTestId('message-body')).toHaveText('Review the archived build.')
 await expect(dialog.getByText('Session 已受理', { exact: false })).toBeVisible()
 await page.screenshot({ path: testInfo.outputPath('scheduled-trigger-message.png'), fullPage: true, animations: 'disabled' })
 const messageURL = page.url()
 await dialog.getByRole('button', { name: '查看路由事件', exact: true }).click()
 await expect(page).toHaveURL(/view=internal-events&messageId=mass-m[1-9]\d*/)
 await page.getByRole('button', { name: 'Issue 消息', exact: true }).click()
 await expect(dialog.getByText('Session 已受理', { exact: true }).first()).toBeVisible()
 await page.goto(messageURL)
 await dialog.getByRole('button', { name: /^查看线程 / }).click()
 await expect(dialog.getByRole('button', { name: '查看线程消息' })).toBeVisible()
 expect((await request.get('/apis/core/v1/scheduled-tasks')).status()).toBe(401)
 expect((await request.get('/apis/core/v1/trigger-messages?source=core%3Ascheduled-task')).status()).toBe(401)
 expect((await request.get('/apis/core/v1/trigger-messages?scheduledTaskId=mass-st1')).status()).toBe(401)
})

test('Ticket requirements, reports, input evidence and business acceptance are read only', async ({ page, request }, testInfo) => {
 const methods: string[] = []
 const errors: string[] = []
 page.on('pageerror', error => errors.push(error.message))
 page.on('request', r => {
  if (r.url().includes('/v1/')) {
   expect(new URL(r.url()).pathname).not.toMatch(/\/v1\/reports(?:\/|$)/)
   methods.push(r.method())
   expect(r.headers()['authorization']).toBeUndefined()
  }
 })
 await page.goto('/console/?view=issues&mode=records')
 await page.getByRole('button', { name: 'Observer routing Issue', exact: true }).click()
 await page.getByRole('button', { name: '查看 Issue 下的 Ticket', exact: true }).click()
 await expect(page).toHaveURL(/view=tickets&issueId=/)
 await page.getByRole('button', { name: 'Verify sample build', exact: true }).click()
 const dialog = page.getByRole('dialog')
 await expect(dialog.getByText('Run the sample build and inspect its exit code.', { exact: true })).toBeVisible()
 await expect(dialog.getByText('运行时', { exact: true }).locator('xpath=following-sibling::dd[1]')).toHaveText('agent')
 await expect(dialog.getByText('模型', { exact: true }).locator('xpath=following-sibling::dd[1]')).toHaveText('ticket-model')
 await expect(dialog.getByText('推理强度', { exact: true }).locator('xpath=following-sibling::dd[1]')).toHaveText('medium')
 await expect(dialog.getByText('Build notes · artifacts/build-notes.md', { exact: true })).toBeVisible()
 await expect(dialog.getByRole('heading', { name: '业务验收' })).toBeVisible()
 await expect(dialog.getByText('Reviewed the sample build log', { exact: true })).toBeVisible()
 await expect(dialog.getByText('artifacts/build.log', { exact: true })).toBeVisible()
 await expect(dialog).toHaveCSS('transform', /^(none|matrix\(1, 0, 0, 1, 0, 0\))$/)
 await page.screenshot({ path: testInfo.outputPath('ticket-acceptance.png'), fullPage: true, animations: 'disabled' })
 const ticketId = new URL(page.url()).searchParams.get('id')!
 const historyLink = dialog.getByRole('link', { name: 'Sample build verified', exact: true })
 const reportURL = new URL((await historyLink.getAttribute('href'))!, page.url())
 const reportId = reportURL.searchParams.get('id')!
 expect(reportURL.searchParams.get('ticketId')).toBe(ticketId)
 await historyLink.click()
 await expect(page).toHaveURL(reportURL.href)
 await expect(dialog.getByText('Build exited with code 0.', { exact: true })).toBeVisible()
 expect(await dialog.locator('pre.body-text').textContent()).toBe('Build exited with code 0.')
 await expect(dialog.getByText('artifacts/build.log', { exact: true })).toBeVisible()
 await expect(dialog.getByText('历史报告', { exact: false })).toBeVisible()
 await dialog.getByRole('button', { name: '查看 SessionBinding', exact: true }).click()
 await expect(page).toHaveURL(/view=session-bindings&id=/)
 await expect(dialog.getByRole('link', { name: '此会话绑定的工具调用' })).toHaveCount(0)
 await expect(dialog.getByText('报告提醒', { exact: true }).locator('xpath=following-sibling::dd[1]')).toHaveText('会话绑定已停用')
 await expect(dialog.getByText('Session 已受理', { exact: true })).toBeVisible()
 await expect(dialog.getByText('原生任务状态', { exact: true })).toBeVisible()
 await expect(dialog.getByText('无活跃任务', { exact: true })).toBeVisible()
 await expect(dialog).toHaveCSS('transform', /^(none|matrix\(1, 0, 0, 1, 0, 0\))$/)
 await page.screenshot({ path: testInfo.outputPath('session-binding-evidence.png'), fullPage: true, animations: 'disabled' })
 await expect(dialog.getByRole('button', { name: /^(启动|完成|停止|提交报告|取消|重开)$/ })).toHaveCount(0)
 await dialog.getByRole('button', { name: '此 Ticket 的报告历史', exact: true }).click()
 await expect(historyLink).toBeVisible()
 expect(new URL(page.url()).searchParams.get('id')).toBe(ticketId)
 for (const path of ['reports', 'reports?ticketId=' + ticketId, 'reports/' + reportId, 'tickets/' + ticketId + '/reports']) {
  expect((await request.get('/apis/core/v1/' + path)).status()).toBe(404)
 }
 for (const collection of ['tickets', 'session-bindings']) {
  expect((await request.get(`/apis/core/v1/${collection}`)).status()).toBe(200)
  expect((await request.head(`/apis/core/v1/${collection}`)).status()).toBe(200)
  expect((await request.post(`/apis/core/v1/${collection}`, { data: {} })).status()).toBe(405)
 }
 await expect(page.getByRole('navigation').getByRole('button', { name: '执行记录', exact: true })).toHaveCount(0)
 expect((await request.get('/apis/core/v1/executions')).status()).toBe(404)
 expect((await request.get('/apis/core/v1/bindings')).status()).toBe(404)
 expect(errors).toEqual([])
 expect(methods.length).toBeGreaterThan(0)
 expect(methods.every(method => method === 'GET')).toBeTruthy()
})

test('Report bookmarks require their owning Ticket and never search for a Report', async ({ page, request }) => {
 const tickets = (await (await request.get('/apis/core/v1/tickets')).json()).items as { id: string; title: string }[]
 const owner = tickets.find(ticket => ticket.title === 'Verify sample build')!
 const other = tickets.find(ticket => ticket.title === 'Review blocked build')!
 const { reports } = await (await request.get('/apis/core/v1/tickets/' + owner.id)).json()
 const report = reports[0]
 const reads: string[] = []
 page.on('request', req => {
  const url = new URL(req.url())
  if (/\/v1\/(tickets|reports)(\/|$)/.test(url.pathname)) reads.push(url.pathname + url.search)
 })

 await page.goto('/console/?view=reports&id=' + report.id)
 await expect(page.getByRole('link', { name: '前往 Ticket 列表' })).toBeVisible()
 await expect(page.getByRole('navigation', { name: '诊断列表' }).getByRole('button', { name: '报告' })).toHaveCount(0)
 const refreshed = page.waitForResponse(response => new URL(response.url()).pathname === '/status')
 await page.getByRole('button', { name: '刷新', exact: true }).click()
 await refreshed
 expect(reads).toEqual([])

 const bookmark = '/console/?' + new URLSearchParams({ view: 'reports', id: report.id, ticketId: other.id })
 await page.goto(bookmark)
 const dialog = page.getByRole('dialog', { name: '报告详情' })
 await expect(dialog.getByRole('alert')).toHaveText('记录缺失（404）')
 await expect(dialog.getByText(report.summary, { exact: true })).toHaveCount(0)
 expect(new Set(reads)).toEqual(new Set([`/apis/core/v1/tickets/${other.id}/reports/${report.id}?trace=true`]))
})

test('Blocked Ticket shows separate Ticket Session observation, dependency and requirements delivery', async ({ page }, testInfo) => {
 await page.goto('/console/?view=tickets&mode=records')
 await page.getByRole('button', { name: 'Review blocked build', exact: true }).click()
 const dialog = page.getByRole('dialog')
 await expect(dialog.getByText('受阻', { exact: true })).toBeVisible()
 await expect(dialog.getByText('Inspect the archived build output.', { exact: true })).toBeVisible()
 await expect(dialog.getByText('目标版本', { exact: true }).locator('xpath=following-sibling::dd[1]')).toHaveText('2')
 const session = dialog.getByText('Ticket Session', { exact: true }).locator('xpath=following-sibling::dd[1]')
 await expect(session).toContainText(/未知 · .+ · massd_session_state_unknown/)
 await expect(dialog.getByText('Confirm the archive with the reviewer', { exact: false }).first()).toBeVisible()
 await expect(dialog.getByText('依赖的 Ticket', { exact: true })).toBeVisible()
 await expect(dialog.getByText('Session 已受理 · 目标版本 2', { exact: false }).first()).toBeVisible()
 const firstObservation = await session.textContent()
 await expect(session).not.toHaveText(firstObservation ?? '', { timeout: 8000 })
 await expect(session).toContainText(/未知 · .+ · massd_session_state_unknown/)
 await expect(dialog).toHaveCSS('transform', /^(none|matrix\(1, 0, 0, 1, 0, 0\))$/)
 await page.screenshot({ path: testInfo.outputPath('ticket-blocked.png'), fullPage: true, animations: 'disabled' })
 await dialog.getByRole('button', { name: '通知事件', exact: true }).click()
 await expect(dialog.getByTestId('routing-record')).toContainText('ticket_session_update')
 await page.goto('/console/?view=tickets&mode=records')
 await page.getByRole('button', { name: 'Review blocked build', exact: true }).click()
 await dialog.getByRole('button', { name: /^查看依赖的 Ticket mass-i[1-9]\d*-t[1-9]\d*$/ }).click()
 await expect(dialog.getByText('Reviewed the sample build log', { exact: true })).toBeVisible()
})

test('Cancellation and native stop evidence remain separate and read only', async ({ page, request }, testInfo) => {
 const paths: string[] = []
 page.on('request', r => {
  if (r.url().includes('/v1/')) {
   paths.push(new URL(r.url()).pathname)
   expect(r.method()).toBe('GET')
   expect(r.headers()['authorization']).toBeUndefined()
  }
 })
 await page.goto('/console/?view=tickets&mode=records')
 await page.getByRole('button', { name: 'Canceled sample validation', exact: true }).click()
 const dialog = page.getByRole('dialog')
 await expect(dialog.getByText('已取消', { exact: true })).toBeVisible()
 await expect(dialog.getByTestId('lifecycle-history')).toContainText('The sample build was withdrawn')
 await dialog.getByRole('button', { name: '会话绑定历史' }).click()
 await expect(page).toHaveURL(/view=session-bindings&ticketId=/)
 await page.getByRole('row').filter({ hasText: '已撤销' }).getByRole('button').click()
 const evidence = dialog.getByTestId('stop-evidence')
 await expect(evidence).toContainText('停止请求')
 await expect(evidence).toContainText('未知')
 await expect(evidence).toContainText('无活跃任务')
 await expect(dialog.getByTestId('release-evidence')).toHaveCount(0)
 await expect(dialog.getByRole('button', { name: /^(取消|重开|恢复|替换|重试|核销)$/ })).toHaveCount(0)
 await expect(dialog).toHaveCSS('transform', /^(none|matrix\(1, 0, 0, 1, 0, 0\))$/)
 await page.screenshot({ path: testInfo.outputPath('cancellation-stop-unknown.png'), fullPage: true, animations: 'disabled' })
 expect(paths.length).toBeGreaterThan(0)
 expect(paths.every(p => p.startsWith('/apis/core/v1/'))).toBeTruthy()
 expect((await request.post('/apis/core/v1/session-bindings', { data: {} })).status()).toBe(405)
 expect((await request.post('/v1/operator/input-recovery', { data: {} })).status()).toBe(404)
})


test('A reopened Ticket links each report to its own binding and retains shared MASS history', async ({ page, request }) => {
 const seed = await request.get(`${audit}/session-reuse-fixture`)
 expect(seed.ok()).toBeTruthy()
 const fixture = await seed.json()
 const { endpoint, ticketId, originalSessionBindingId, currentSessionBindingId, originalReportId, currentReportId, retainedHistory } = fixture
 const [original, current, savedTicket] = await Promise.all([
  request.get(`${endpoint}/apis/core/v1/session-bindings/${originalSessionBindingId}`),
  request.get(`${endpoint}/apis/core/v1/session-bindings/${currentSessionBindingId}`),
  request.get(`${endpoint}/apis/core/v1/tickets/${ticketId}?trace=true`),
 ].map(async response => (await response).json()))
 expect(original).toMatchObject({ id: originalSessionBindingId, state: 'revoked' })
 expect(current).toMatchObject({ id: currentSessionBindingId, state: 'ready', sessionId: original.sessionId, sessionUid: original.sessionUid })
 expect(savedTicket.reports).toEqual([
  expect.objectContaining({ id: originalReportId, current: false, sessionBindingId: originalSessionBindingId }),
  expect.objectContaining({ id: currentReportId, current: true, sessionBindingId: currentSessionBindingId }),
 ])
 await page.goto(`${endpoint}/console/ticket?id=${ticketId}`)
 const ticket = page.getByRole('article', { name: '当前 Ticket' })
 const currentSession = ticket.getByRole('link', { name: '查看当前会话 →' })
 await expect(currentSession).toHaveAttribute('href', `/console/?view=session-bindings&id=${currentSessionBindingId}&mode=records`)
 await ticket.getByRole('button', { name: /Report after Session reuse/ }).click()
 await expect(ticket.getByRole('link', { name: '查看报告记录' })).toHaveAttribute('href', `/console/?view=reports&id=${currentReportId}&ticketId=${ticketId}`)
 await expect(ticket.getByText(/^当前报告 · 目标版本/)).toBeVisible()
 await expect(ticket.getByRole('link', { name: '查看提交报告的会话' })).toHaveAttribute('href', `/console/?view=session-bindings&id=${currentSessionBindingId}&mode=records`)
 const originalEvent = ticket.locator('.ticket-events li').filter({ hasText: 'Report before Session reuse' })
 await originalEvent.getByRole('button').click()
 const submission = savedTicket.reports[0]
 const traceId = submission.traceAssociations.find((trace: { phase: string }) => trace.phase === 'enqueue').traceId
 await expect(originalEvent.getByRole('link', { name: '查看 Trace ' + traceId })).toHaveAttribute('href', '/console/trace?' + new URLSearchParams({ id: traceId, at: submission.createdAt }))
 const originalLink = ticket.getByRole('link', { name: '查看报告记录' })
 await expect(originalLink).toHaveAttribute('href', `/console/?view=reports&id=${originalReportId}&ticketId=${ticketId}`)
 await originalLink.click()
 await expect(page.getByRole('dialog').getByRole('link', { name: '查看 Trace ' + traceId }).first()).toBeVisible()
 await page.getByRole('dialog').getByRole('button', { name: '关闭' }).click()
 await originalEvent.getByRole('button').click()
 await expect(ticket.getByText(/^历史报告 · 目标版本/)).toBeVisible()
 await ticket.getByRole('link', { name: '查看提交报告的会话' }).click()
 await expect(page).toHaveURL(new RegExp(`view=session-bindings&id=${originalSessionBindingId}(?:&|$)`))
 const dialog = page.getByRole('dialog')
 await expect(dialog.getByTestId('recovery-evidence')).toContainText('已完成 · settle')
 await expect(dialog.getByTestId('release-evidence')).toContainText('native_session_closed')
 const history = dialog.getByRole('region', { name: 'Session 历史' })
 await expect(history.getByText(retainedHistory, { exact: true })).toBeVisible()
 await page.goBack()
 await currentSession.click()
 await expect(history.getByText(retainedHistory, { exact: true })).toBeVisible()
 await dialog.getByRole('button', { name: '查看上一个会话绑定' }).click()
 await expect(page).toHaveURL(new RegExp(`view=session-bindings&id=${originalSessionBindingId}(?:&|$)`))
})
