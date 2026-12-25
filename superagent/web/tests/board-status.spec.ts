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

  await expect(inLane('待处理', 'ticket', 'mass-i1-t1')).toBeVisible()
  await move('issue', 'mass-i1', '已阻塞', 'blocked', 2)
  await move('issue', 'mass-i1', '进行中', 'active', 3)
  await move('ticket', 'mass-i1-t1', '进行中', 'active', 2)
  await move('ticket', 'mass-i1-t1', '已阻塞', 'blocked', 3)
  await move('ticket', 'mass-i1-t1', '进行中', 'active', 4)
  await move('ticket', 'mass-i1-t3', '已阻塞', 'blocked', 2)
  await card('ticket', 'mass-i1-t2').dragTo(lane('已阻塞').locator('header'))
  await expect(inLane('已完成', 'ticket', 'mass-i1-t2')).toBeVisible()
  await move('ticket', 'mass-i1-t2', '进行中', 'active', 2)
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
  await expect(inLane('进行中', 'ticket', 'mass-i1-t1')).toBeVisible()

  await card('issue', 'mass-i1').click()
  const activity = page.locator('.issue-feed')
  await expect(activity.getByText('看板解除 Issue 阻塞')).toHaveCount(2)
  await expect(activity.getByText('看板激活 Ticket')).toHaveCount(2)
  await expect(activity.getByText('看板直接操作：已阻塞 → 进行中').first()).toBeVisible()
  await page.goto(origin + '/console/ticket?id=mass-i1-t1')
  const progress = page.getByRole('region', { name: '进展记录' })
  await expect(progress.getByText('看板直接操作：已阻塞 → 进行中')).toBeVisible()
  await progress.getByRole('button', { name: '看板激活 Ticket' }).first().click()
  await expect(progress.getByRole('link', { name: '查看事件记录' })).toHaveAttribute('href', new RegExp(receipts.get('mass-i1-t1')!))
  const boardHistory = await (await request.get(api + 'internal-events?ticketId=mass-i1-t1')).json()
  expect(boardHistory.items).toHaveLength(3)
  expect(boardHistory.items.every((event: { requires_delivery: boolean }) => !event.requires_delivery)).toBeTruthy()
})
