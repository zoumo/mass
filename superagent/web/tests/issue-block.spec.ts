import { expect } from '@playwright/test'
import { fixtureEndpoint, usingFixtures } from './browser-fixtures'

const test = usingFixtures('issue-block')

test('Issue block changes agree across MCP, CLI, HTTP and the refreshed observer', async ({page, request, fixtureEndpoints}) => {
  const audit = fixtureEndpoint(fixtureEndpoints, 'issue-block')
  async function transition(stage: string) {
    const response = await request.post(audit + '/issue-block/' + stage)
    expect(response.ok(), await response.text()).toBeTruthy()
    return response.json()
  }
  const first = await transition('wait')
  const { endpoint, receipt } = first
  const api = endpoint + '/apis/core/v1/'
  const read = async (path: string) => (await request.get(api + path)).json()
  await page.goto(endpoint + '/console/issue?id=' + receipt.id)
  await page.getByRole('button', {name:'暂停自动刷新'}).click()
  const card = page.locator(`.lane-card[href="/console/issue?id=${receipt.id}"]`)
  const detail = page.getByRole('article', {name:'当前 Issue'})
  const explanation = detail.getByLabel('状态说明')
  let since = receipt.createdAt
  for (const [stage, revision, status, label, text] of [
    ['wait', 2, 'blocked', '受阻', 'Confirm design and implementation'],
    ['revise', 3, 'blocked', '受阻', 'Confirm implementation'],
    ['clear', 4, 'active', '进行中', undefined],
    ['again', 5, 'active', '进行中', undefined],
    ['finish', 6, 'completed', '已完成', 'Verified'],
  ] as const) {
    const result = stage === 'wait' ? first : await transition(stage)
    const changes = await read('issues?updatedSince=' + encodeURIComponent(since))
    expect(changes.items).toHaveLength(1)
    const {items} = await read('issues')
    const current = await read('issues/' + receipt.id)
    for (const row of [result.receipt, result.current, result.cli, current, items[0], changes.items[0]]) {
      expect(row).toMatchObject({id:receipt.id, revision, status, updatedAt:current.updatedAt})
      expect(row.statusContent).toEqual(text ? {type:'markdown', data:{text}} : undefined)
    }
    expect(changes.updatedThrough).toBeTruthy()
    since = changes.updatedThrough
    await page.getByRole('button', {name:'刷新', exact:true}).click()
    await expect(detail.getByText(label, {exact:true}).first()).toBeVisible()
    await page.getByRole('link', {name:'返回看板'}).click()
    await expect(card).toContainText(receipt.title)
    await expect(card).toContainText(label)
    await card.click()
    await expect(detail.getByText(label, {exact:true}).first()).toBeVisible()
    if (text) await expect(explanation.getByTestId('structured-content')).toHaveText(text)
    else await expect(explanation).toHaveCount(0)
  }
  const replay = await transition('wait')
  expect(replay.receipt).toEqual(receipt)
  expect(replay.current.status).toBe('completed')
  expect((await read('issues?updatedSince=' + encodeURIComponent(since))).items).toEqual([])
  const history: EventRow[] = (await read('internal-events')).items
  const events = history.filter(event => event.kind.startsWith('issue_'))
  expect(events.map(event => event.kind)).toEqual([
    'issue_blocked', 'issue_blocked', 'issue_unblocked', 'issue_unblocked', 'issue_completed',
  ])
  const rows = detail.locator('.issue-feed > li[data-kind^="issue_"]')
  await expect(rows.locator('summary strong')).toHaveText([
    '完成 Issue', '解除 Issue 阻塞', '解除 Issue 阻塞', '标记 Issue 受阻', '标记 Issue 受阻',
  ])
  for (const [index, reason] of ['Confirm design and implementation', 'Confirm implementation'].entries()) {
    const event = await read('internal-events/' + events[index].event_id)
    expect(event.content.data.text).toBe(reason)
    const entry = rows.nth(events.length - 1 - index)
    await entry.locator('summary').click()
    await expect(entry.getByTestId('structured-content')).toHaveText(reason)
  }
})

type EventRow = {kind: string; event_id: string}
