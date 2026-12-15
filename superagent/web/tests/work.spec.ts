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
 await page.getByRole('button', { name: '投往 Issue', exact: true }).click()
 await expect(dialog.getByText('Session 已受理', { exact: true }).first()).toBeVisible()
 await page.goto(messageURL)
 await dialog.getByRole('button', { name: /^查看线程 / }).click()
 await expect(dialog.getByRole('button', { name: '查看线程消息' })).toBeVisible()
 expect((await request.get('/apis/core/v1/scheduled-tasks')).status()).toBe(401)
 expect((await request.get('/apis/core/v1/trigger-messages?source=core%3Ascheduled-task')).status()).toBe(401)
 expect((await request.get('/apis/core/v1/trigger-messages?scheduledTaskId=mass-st1')).status()).toBe(401)
})

test('Ticket requirements, replies, input evidence and business acceptance are read only', async ({ page, request }, testInfo) => {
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
 await expect(dialog.getByText('运行时', { exact: true }).locator('xpath=following-sibling::dd[1]')).toHaveText('agent')
 await expect(dialog.getByText('模型', { exact: true }).locator('xpath=following-sibling::dd[1]')).toHaveText('ticket-model')
 await expect(dialog.getByText('推理强度', { exact: true }).locator('xpath=following-sibling::dd[1]')).toHaveText('medium')
 await expect(dialog.getByText('Reviewed the sample build log', { exact: true })).toBeVisible()
 await expect(dialog).toHaveCSS('transform', /^(none|matrix\(1, 0, 0, 1, 0, 0\))$/)
 await page.screenshot({ path: testInfo.outputPath('ticket-acceptance.png'), fullPage: true, animations: 'disabled' })
 const ticketId = new URL(page.url()).searchParams.get('id')!
 await dialog.getByRole('button', {name:'事件历史', exact:true}).click()
 await expect(page).toHaveURL(new RegExp('ticketId=' + ticketId))
 await page.getByRole('button',{name:'启动 Ticket Session'}).click()
 await expect(dialog.getByTestId('structured-content')).toContainText('artifacts/build-notes.md')
 await dialog.getByRole('button',{name:'关闭'}).click()
 await page.getByRole('button',{name:'验收 Ticket'}).click()
 await dialog.getByRole('link',{name:/^evt_/}).click()
 await expect(dialog.getByTestId('structured-content')).toContainText('Build exited with code 0.')
 await expect(dialog.getByTestId('structured-content')).toContainText('artifacts/build.log')
 await dialog.getByRole('button', { name: '查看 SessionBinding', exact: true }).click()
 await expect(page).toHaveURL(/view=session-bindings&id=/)
 await expect(dialog.getByRole('link', { name: '此会话绑定的工具调用' })).toHaveCount(0)
 await expect(dialog.getByText('回复提醒', { exact: true }).locator('xpath=following-sibling::dd[1]')).toHaveText('会话绑定已停用')
 await expect(dialog.getByText('Session 已受理', { exact: true })).toBeVisible()
 await expect(dialog.getByText('原生任务状态', { exact: true })).toBeVisible()
 await expect(dialog.getByText('无活跃任务', { exact: true })).toBeVisible()
 await expect(dialog).toHaveCSS('transform', /^(none|matrix\(1, 0, 0, 1, 0, 0\))$/)
 await page.screenshot({ path: testInfo.outputPath('session-binding-evidence.png'), fullPage: true, animations: 'disabled' })
 await expect(dialog.getByRole('button', { name: /^(启动|完成|停止|回复|取消|重开)$/ })).toHaveCount(0)
 await dialog.getByRole('button', { name: '此 Ticket 的事件历史', exact: true }).click()
 expect(new URL(page.url()).searchParams.get('id')).toBe(ticketId)
 expect((await request.get('/apis/core/v1/tickets/' + ticketId + '/reports/old')).status()).toBe(404)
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

test('Blocked Ticket shows structured status and links its work history', async ({ page }) => {
 await page.goto('/console/?view=tickets&mode=records')
 await page.getByRole('button', {name:'Review blocked build'}).click()
 const dialog = page.getByRole('dialog')
 await expect(dialog.getByTestId('structured-content')).toContainText('Confirm the archive with the reviewer')
 await dialog.getByRole('button', { name:'事件历史', exact:true }).click()
 await page.getByRole('button', { name:'发送指令' }).click()
 await expect(dialog.getByTestId('structured-content')).toContainText('Inspect the archived build output.')
 await expect(dialog.getByText('Session 已受理', { exact: true })).toBeVisible()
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
 await expect(dialog.getByTestId('structured-content')).toContainText('The sample build was withdrawn')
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


test('A reopened Ticket links each reply to its own binding and retains shared MASS history', async ({ page, request }) => {
 const seed = await request.get(`${audit}/session-reuse-fixture`)
 expect(seed.ok()).toBeTruthy()
 const fixture = await seed.json()
 const { endpoint, ticketId, originalSessionBindingId, currentSessionBindingId, originalReplyId, currentReplyId, retainedHistory } = fixture
 const [original, current, savedTicket] = await Promise.all([
  request.get(`${endpoint}/apis/core/v1/session-bindings/${originalSessionBindingId}`),
  request.get(`${endpoint}/apis/core/v1/session-bindings/${currentSessionBindingId}`),
  request.get(`${endpoint}/apis/core/v1/tickets/${ticketId}?trace=true`),
 ].map(async response => (await response).json()))
 expect(original).toMatchObject({ id: originalSessionBindingId, state: 'revoked' })
 expect(current).toMatchObject({ id: currentSessionBindingId, state: 'ready', sessionId: original.sessionId, sessionUid: original.sessionUid })
 expect(savedTicket.currentSessionBindingId).toBe(currentSessionBindingId)
 await page.goto(`${endpoint}/console/ticket?id=${ticketId}`)
 const ticket = page.getByRole('article',{name:'当前 Ticket'})
 const currentSession = ticket.getByRole('link',{name:'查看当前会话'})
 for (const [index, eventId, bindingId] of [[0,currentReplyId,currentSessionBindingId],[1,originalReplyId,originalSessionBindingId]] as const) {
   await ticket.getByRole('button',{name:'Ticket 回复'}).nth(index).click()
   await expect(ticket.getByRole('link',{name:'查看事件'})).toHaveAttribute('href',new RegExp(eventId))
   await expect(ticket.getByRole('link',{name:'查看关联会话'})).toHaveAttribute('href',new RegExp(bindingId))
 }
 await ticket.getByRole('link',{name:'查看关联会话'}).click()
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
