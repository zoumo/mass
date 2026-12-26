import { expect, test } from '@playwright/test'
import { fixtureOrigin } from './endpoints.mjs'

test('Board drag writes real metadata and refreshes both histories', async ({ page, request }) => {
  const origin = await fixtureOrigin(request, 'board-fixture')
  const api = origin + '/apis/core/v1/'
  await page.setViewportSize({ width: 1840, height: 930 })
  await page.goto(origin + '/console/board')
  await page.getByRole('button', { name: '暂停自动刷新' }).click()
  const board = page.getByLabel('Issue 与 Ticket 看板')
  const card = (kind: string, id: string) => board.locator(`a[href="/console/${kind}?id=${id}"]`)
  const lane = (name: string) => board.getByRole('region', { name, exact: true })
  const inLane = (name: string, kind: string, id: string) => lane(name).locator(`a[href="/console/${kind}?id=${id}"]`)
  const receipts = new Map<string, string>()

  async function move(kind: string, id: string, target: string, status: string, revision: number) {
    const result = page.waitForResponse(response => response.url() === api + kind + 's/' + id + '/status' && response.request().method() === 'POST')
    await card(kind, id).dragTo(lane(target).locator('header'))
    const response = await result
    expect(response.status(), await response.text()).toBe(200)
    expect(await response.request().headerValue('authorization')).toBeNull()
    expect(await response.request().headerValue('cookie')).toBeNull()
    expect(await response.request().headerValue('sec-fetch-site')).toBe('same-origin')
    expect(response.request().postDataJSON()).toEqual({ targetStatus: status, expectedRevision: revision - 1, operationId: expect.any(String) })
    const receipt = await response.json()
    expect(receipt).toEqual({ id, status, revision, eventId: expect.any(String) })
    receipts.set(id, receipt.eventId)
    await expect(inLane(target, kind, id)).toBeVisible()
    const read = await (await request.get(api + kind + 's/' + id)).json()
    expect(read).toMatchObject({ status, revision })
    expect(read.statusContent).toBeUndefined()
    expect(read.currentSessionBindingId || read.sessionBindingId).toBeFalsy()
  }

  await expect(inLane('待处理', 'ticket', 'mass-i1-t3')).toBeVisible()
  const refresh = page.waitForRequest(req => req.url().startsWith(api + 'board/'))
  await move('issue', 'mass-i1', '已阻塞', 'blocked', 2)
  expect(new URL((await refresh).url()).pathname).toBe('/apis/core/v1/board/lane')
  await move('issue', 'mass-i1', '进行中', 'active', 3)
  await move('ticket', 'mass-i1-t3', '进行中', 'active', 2)
  await move('ticket', 'mass-i1-t3', '已阻塞', 'blocked', 3)
  await move('ticket', 'mass-i1-t3', '进行中', 'active', 4)
  await move('ticket', 'mass-i1-t5', '已阻塞', 'blocked', 2)
  await card('ticket', 'mass-i1-t4').dragTo(lane('已阻塞').locator('header'))
  await expect(inLane('已完成', 'ticket', 'mass-i1-t4')).toBeVisible()
  await move('ticket', 'mass-i1-t4', '进行中', 'active', 2)
  await move('issue', 'mass-i2', '进行中', 'active', 2)
  await expect(lane('待处理')).toHaveCount(0)

  const stale = card('issue', 'mass-i1')
  const changed = await request.post(api + 'issues/mass-i1/status', {
    data: { targetStatus: 'blocked', expectedRevision: 3, operationId: 'parallel-tab' },
  })
  expect(changed.ok()).toBeTruthy()
  const conflict = page.waitForResponse(response => response.url() === api + 'issues/mass-i1/status' && response.status() === 409)
  await stale.dragTo(lane('已阻塞').locator('header'))
  await conflict
  await expect(page.getByRole('alert')).toContainText('正在刷新看板')
  await expect(inLane('已阻塞', 'issue', 'mass-i1')).toBeVisible()

  const statusURL = api + 'issues/mass-i1/status'
  let lostBody: unknown
  await page.route(statusURL, async route => {
    lostBody = route.request().postDataJSON()
    const committed = await route.fetch({ maxRedirects: 0 })
    expect(committed.ok(), await committed.text()).toBeTruthy()
    await route.abort()
  }, { times: 1 })
  await card('issue', 'mass-i1').dragTo(lane('进行中').locator('header'))
  const retryResponse = page.waitForResponse(response => response.url() === statusURL && response.ok())
  await page.getByRole('button', { name: '按原请求重试' }).click()
  const replay = await retryResponse
  expect(replay.request().postDataJSON()).toEqual(lostBody)
  expect(await replay.json()).toMatchObject({ id: 'mass-i1', status: 'active', revision: 5 })
  await expect(inLane('进行中', 'issue', 'mass-i1')).toBeVisible()
  await page.reload()
  await expect(inLane('进行中', 'issue', 'mass-i1')).toBeVisible()
  await expect(inLane('进行中', 'ticket', 'mass-i1-t3')).toBeVisible()

  await card('issue', 'mass-i1').click()
  const activity = page.locator('.issue-feed')
  await expect(activity.getByText('看板解除 Issue 阻塞')).toHaveCount(2)
  await expect(activity.getByText('看板激活 Ticket')).toHaveCount(2)
  await expect(activity.getByText('看板直接操作：已阻塞 → 进行中').first()).toBeVisible()
  await page.goto(origin + '/console/ticket?id=mass-i1-t3')
  const progress = page.getByRole('region', { name: '进展记录' })
  await expect(progress.getByText('看板直接操作：已阻塞 → 进行中')).toBeVisible()
  await progress.getByRole('button', { name: '看板激活 Ticket' }).first().click()
  await expect(progress.getByRole('link', { name: '查看事件记录' })).toHaveAttribute('href', new RegExp(receipts.get('mass-i1-t3')!))
  const boardHistory = await (await request.get(api + 'internal-events?ticketId=mass-i1-t3')).json()
  expect(boardHistory.items).toHaveLength(3)
  expect(boardHistory.items.every((event: { requires_delivery: boolean }) => !event.requires_delivery)).toBeTruthy()

  await page.goto(origin + '/console/board')
  await move('ticket', 'mass-i1-t3', '已完成', 'completed', 5)
  await move('ticket', 'mass-i1-t5', '已取消', 'canceled', 3)
  await card('ticket', 'mass-i1-t5').dragTo(lane('已完成').locator('header'))
  await expect(inLane('已取消', 'ticket', 'mass-i1-t5')).toBeVisible()
  await page.reload()
  await expect(inLane('已完成', 'ticket', 'mass-i1-t3')).toBeVisible()
  await expect(inLane('已取消', 'ticket', 'mass-i1-t5')).toBeVisible()
  await card('issue', 'mass-i1').click()
  await expect(activity.getByText('看板完成 Ticket')).toHaveCount(1)
  await expect(activity.getByText('看板取消 Ticket')).toHaveCount(1)
  await page.reload()
  await expect(activity.getByText('看板直接操作：进行中 → 已完成')).toBeVisible()
  await expect(activity.getByText('看板直接操作：已阻塞 → 已取消')).toBeVisible()
  await page.goto(origin + '/console/ticket?id=mass-i1-t3')
  await expect(progress.getByText('看板直接操作：进行中 → 已完成')).toBeVisible()
  await progress.getByRole('button', { name: '看板完成 Ticket' }).click()
  await expect(progress.getByRole('link', { name: '查看事件记录' })).toHaveAttribute('href', new RegExp(receipts.get('mass-i1-t3')!))

  await page.goto(origin + '/console/board')
  let posts = 0
  page.on('request', request => { if (request.url() === statusURL && request.method() === 'POST') posts++ })
  const canceledDialog = page.waitForEvent('dialog')
  const dismissedDrag = card('issue', 'mass-i1').dragTo(lane('已完成').locator('header'))
  const dismissed = await canceledDialog
  expect(dismissed.message()).toContain('1 个未终结 Ticket')
  await dismissed.dismiss()
  await dismissedDrag
  await expect(page.getByText('正在保存看板状态…')).toHaveCount(0)
  expect(posts).toBe(0)
  await expect(inLane('进行中', 'issue', 'mass-i1')).toBeVisible()

  const staleSnapshot = page.waitForResponse(response => response.url() === statusURL && response.status() === 409)
  const staleDialog = page.waitForEvent('dialog')
  const staleDrag = card('issue', 'mass-i1').dragTo(lane('已完成').locator('header'))
  const pendingDialog = await staleDialog
  const blockedChild = await request.post(api + 'tickets/mass-i1-t4/status', {
    data: { targetStatus: 'blocked', expectedRevision: 2, operationId: 'change-during-confirmation' },
  })
  await pendingDialog.accept()
  await staleDrag
  expect(blockedChild.status()).toBe(200)
  expect(await (await staleSnapshot).text()).toContain('preview and confirm again')
  await expect(page.getByRole('alert')).toContainText('状态未变更')
  await expect(inLane('已阻塞', 'ticket', 'mass-i1-t4')).toBeVisible()

  const confirmedResponse = page.waitForResponse(response => response.url() === statusURL && response.ok())
  const confirmedDialog = page.waitForEvent('dialog')
  const confirmedDrag = card('issue', 'mass-i1').dragTo(lane('已完成').locator('header'))
  const confirmed = await confirmedDialog
  expect(confirmed.message()).toContain('完成该 Issue 及 1 个未终结 Ticket')
  await confirmed.accept()
  await confirmedDrag
  const confirmation = await confirmedResponse
  expect(await confirmation.request().headerValue('authorization')).toBeNull()
  expect(await confirmation.request().headerValue('cookie')).toBeNull()
  expect(confirmation.request().postDataJSON()).toEqual({
    targetStatus: 'completed', expectedRevision: 5, operationId: expect.any(String), confirmation: expect.any(String),
  })
  const root = await confirmation.json()
  expect(root).toMatchObject({ id: 'mass-i1', status: 'completed', revision: 6 })
  expect(root.affectedTickets).toEqual([{ id: 'mass-i1-t4', revision: 4, eventId: expect.any(String) }])
  await expect(inLane('已完成', 'issue', 'mass-i1')).toBeVisible()
  await page.reload()
  await expect(inLane('已完成', 'ticket', 'mass-i1-t4')).toBeVisible()
  await expect(inLane('已取消', 'ticket', 'mass-i1-t5')).toBeVisible()
  await card('issue', 'mass-i1').click()
  await expect(activity.getByText('看板完成 Issue')).toBeVisible()
  await expect(activity.getByText('父 Issue mass-i1 在看板改为已完成，级联：已阻塞 → 已完成')).toBeVisible()
  await page.goto(origin + '/console/ticket?id=mass-i1-t4')
  await progress.getByRole('button', { name: '看板完成 Ticket' }).click()
  await expect(progress.getByRole('link', { name: root.eventId })).toHaveAttribute('href', new RegExp(root.eventId))

  await page.goto(origin + '/console/board')
  await move('issue', 'mass-i1', '进行中', 'active', 7)
  const canceled = page.waitForResponse(response => response.url() === statusURL && response.ok())
  await card('issue', 'mass-i1').dragTo(lane('已取消').locator('header'))
  const cancelResponse = await canceled
  expect(cancelResponse.request().postDataJSON()).toMatchObject({ targetStatus: 'canceled', expectedRevision: 7, confirmation: expect.any(String) })
  expect(await cancelResponse.json()).toMatchObject({ id: 'mass-i1', status: 'canceled', revision: 8 })
  await page.reload()
  await expect(inLane('已取消', 'issue', 'mass-i1')).toBeVisible()
})

test('Dragging from page two keeps the parent search and uses the card revision', async ({ page, request }) => {
  const origin = await fixtureOrigin(request, 'board-fixture')
  await page.setViewportSize({ width: 1840, height: 930 })
  await page.goto(origin + '/console/board?kind=ticket&search=Paged+parent')
  const canceled = page.getByRole('region', { name: '已取消', exact: true })
  const active = page.getByRole('region', { name: '进行中', exact: true })
  const cards = canceled.getByRole('link')
  await expect(cards).toHaveCount(50)
  await cards.last().scrollIntoViewIfNeeded()
  await expect(cards).toHaveCount(51)
  const href = await cards.last().getAttribute('href')
  const id = new URL(href!, origin).searchParams.get('id')
  const ticket = origin + '/apis/core/v1/tickets/' + id
  const changed = page.waitForResponse(response => response.url() === ticket + '/status')
  await cards.last().dragTo(active.locator('header'))
  const response = await changed
  expect(response.status(), await response.text()).toBe(200)
  expect(response.request().postDataJSON()).toMatchObject({ targetStatus: 'active', expectedRevision: 7 })
  await expect(active.getByRole('link')).toHaveAttribute('href', href!)
  await expect(cards).toHaveCount(50)
  await page.reload()
  await expect(page.getByRole('searchbox')).toHaveValue('Paged parent')
  await expect(active.getByRole('link')).toHaveAttribute('href', href!)
  expect(await (await request.get(ticket)).json()).toMatchObject({ id, status: 'active', revision: 8 })
})
