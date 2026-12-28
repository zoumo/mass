import { expect } from '@playwright/test'
import { fixtureEndpoint, usingFixtures } from './browser-fixtures'

const test = usingFixtures('watchdog')

test('real managed Watchdog authenticates and forgets the credential on disconnect', async ({ page, fixtureEndpoints }) => {
  const origin = fixtureEndpoint(fixtureEndpoints, 'watchdog')
  const credential = fixtureEndpoints.get('watchdog')?.token
  if (!credential) throw new Error('Watchdog fixture lacks a synthetic credential')
  const statusURL = origin + '/apis/supervisor/v1/components/watchdog/status'
  const sent: string[] = []
  page.on('request', request => {
    if (request.url() === statusURL) {
      sent.push(request.method())
    }
  })
  const input = page.getByLabel('Supervisor 管理凭据')
  const disconnect = page.getByRole('button', { name: '断开', exact: true })
  const refresh = page.getByRole('button', { name: '刷新', exact: true })
  const prompt = page.getByText('输入当前部署的管理凭据以读取巡检结果。')
  const record = page.getByRole('heading', { name: '最近一次巡检' })
  const connect = async (token: string) => {
    await input.fill(token)
    const response = page.waitForResponse(async candidate => candidate.url() === statusURL &&
      await candidate.request().headerValue('authorization') === 'Bearer ' + token)
    await page.getByRole('button', { name: '连接', exact: true }).click()
    return response
  }
  await page.goto(origin + '/console/watchdog')
  await expect(prompt).toBeVisible()
  expect(sent).toHaveLength(0)
  expect((await connect('intentionally-wrong-fixture-credential')).status()).toBe(401)
  await expect(page.getByRole('alert')).toContainText('HTTP 401')
  const ready = await connect(credential)
  expect(ready.status()).toBe(200)
  expect(await ready.json()).toMatchObject({ enabled: true, state: 'ready', observation: { latest: { reason: 'no_candidate' } } })
  await expect(record).toBeVisible()
  await expect(page.getByRole('alert')).toHaveCount(0)

  await disconnect.click()
  const disconnectedAt = sent.length
  const assertDisconnected = async () => {
    await expect(prompt).toBeVisible()
    await expect(input).toHaveValue('')
    await expect(record).toHaveCount(0)
    await expect(page.getByRole('alert')).toHaveCount(0)
    await expect(disconnect).toHaveCount(0)
    await refresh.click()
    await page.evaluate(() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve))))
    expect(sent.slice(disconnectedAt)).toEqual([])
  }
  await assertDisconnected()
  await page.getByRole('link', { name: '诊断', exact: true }).click()
  await expect(page).not.toHaveURL(origin + '/console/watchdog')
  await page.goBack()
  await expect(page).toHaveURL(origin + '/console/watchdog')
  await assertDisconnected()
  await page.reload()
  await assertDisconnected()

  expect((await connect(credential)).status()).toBe(200)
  await expect(record).toBeVisible()
  expect(sent.slice(disconnectedAt)).not.toHaveLength(0)
  expect(sent.every(method => method === 'GET')).toBe(true)
})
