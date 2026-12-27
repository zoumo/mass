import { expect, type Locator } from '@playwright/test'
import { routingTest as test, observerTest } from './browser-fixtures'
import { main, routing } from './endpoints.mjs'

test.use({ baseURL: routing })

function appearance(surface: Locator) {
  return surface.evaluate(element => {
    const style = getComputedStyle(element)
    const { width, height } = element.getBoundingClientRect()
    return {
      fill: style.backgroundColor,
      text: getComputedStyle(element.querySelector('strong, .row-title') ?? element).color,
      edges: [style.borderTop, style.borderRight, style.borderBottom, style.borderLeft],
      shadow: style.boxShadow,
      size: [width, height],
    }
  })
}

async function checkSelection(link: Locator) {
  const page = link.page()
  await expect(link).toBeVisible()
  const normal = await appearance(link)
  await link.click()
  await page.mouse.move(0, 0)
  await expect(link).toHaveAttribute('aria-current', 'true')
  const selected = await appearance(link)
  expect(selected.fill).not.toBe(normal.fill)
  expect(selected.edges).toEqual(normal.edges)
  expect(selected.shadow).toBe(normal.shadow)
  expect(selected.text).not.toBe(normal.text)
  expect(selected.size).toEqual(normal.size)

  await link.press('Tab')
  await page.keyboard.press('Shift+Tab')
  await expect(link).toBeFocused()
  await expect(link).not.toHaveCSS('outline-width', '0px')
  await expect(link).not.toHaveCSS('outline-color', 'rgba(0, 0, 0, 0)')
}

test('Sessions distinguishes the Ticket filter and current row from keyboard focus', async ({ page }) => {
  await page.goto('/console/sessions')
  const roles = page.getByRole('navigation', { name: '角色筛选' })
  await checkSelection(roles.getByRole('link', { name: 'Ticket' }))
  const row = page.getByLabel('Session 列表').getByRole('link', { name: /Canceled sample validation/ })
  await checkSelection(row)
  // The row spans the scroll area, which clips any outline outside the row.
  const overhang = await row.evaluate(element => {
    const style = getComputedStyle(element)
    return parseFloat(style.outlineWidth) + parseFloat(style.outlineOffset)
  })
  expect(overhang).toBeLessThanOrEqual(0)
})

observerTest('Message selection emphasizes the title and preserves list separators', async ({ page }) => {
  await page.goto(main + '/console/message')
  await checkSelection(page.getByLabel('最近消息').getByRole('link').nth(1))
})

async function expectBoardLinkFocus(back: Locator) {
  await expect(back).toBeFocused()
  await expect(back).toBeInViewport({ ratio: 1 })
  await expect(back).toHaveCSS('outline-width', '2px')
  await expect(back).toHaveCSS('outline-style', 'solid')
  await expect(back).toHaveCSS('outline-offset', '-2px')
}

for (const name of ['Issue', 'Ticket']) {
  const view = name.toLowerCase()
  const recordURL = `**/apis/core/v1/${view}s/*`

  test(`${name} keeps focus on the board link through detail loading and restores the card on Enter`, async ({ page }) => {
    await page.goto('/console/board')
    const boardURL = page.url()
    const board = page.getByLabel('Issue 与 Ticket 看板')
    const card = name === 'Ticket'
      ? board.getByRole('link', { name: /Canceled sample validation/ })
      : board.getByRole('link', { name: /^Issue/ }).nth(1)
    const before = await appearance(card)
    const ticketURL = name === 'Ticket' ? new URL((await card.getAttribute('href'))!, boardURL).href : undefined
    const release = Promise.withResolvers<void>()
    await page.route(recordURL, async route => {
      await release.promise
      await route.continue()
    })

    const detail = page.getByRole('region', { name: name + ' 详情', exact: true })
    const back = detail.getByRole('link', { name: '返回看板' })
    try {
      await card.press('Enter')
      if (ticketURL) await expect(page).toHaveURL(ticketURL)
      await expect(board).toHaveCount(0)
      await expect(detail).toBeFocused()
      await page.keyboard.press('Tab')
      await expectBoardLinkFocus(back)
      await expect(detail.getByText('正在读取 ' + name + '…')).toBeVisible()
    } finally {
      release.resolve()
    }
    await expect(detail.getByLabel('基础信息').getByRole('heading', { level: 2 }).first()).toBeVisible()
    await expectBoardLinkFocus(back)
    await page.keyboard.press('Enter')
    await expect(page).toHaveURL(boardURL)
    await expect(card).toBeFocused()
    await expect(card).not.toHaveCSS('outline-width', '0px')
    expect(await appearance(card)).toEqual(before)
  })

  test(`${name} keeps the board link on error and leaves focus on Refresh after retry`, async ({ page }) => {
    await page.goto('/console/board')
    await page.getByRole('button', { name: '暂停自动刷新' }).click()
    await page.route(recordURL, route => route.fulfill({ status: 404 }), { times: 1 })
    await page.getByLabel('Issue 与 Ticket 看板').getByRole('link', { name: new RegExp('^' + name) }).nth(1).press('Enter')
    const detail = page.getByRole('region', { name: name + ' 详情', exact: true })
    await expect(detail.getByRole('alert')).toContainText('404')
    await page.keyboard.press('Tab')
    const back = detail.getByRole('link', { name: '返回看板' })
    await expectBoardLinkFocus(back)
    const refresh = page.getByRole('button', { name: '刷新', exact: true })
    await refresh.press('Enter')
    await expect(detail.getByLabel('基础信息').getByRole('heading', { level: 2 }).first()).toBeVisible()
    await expect(refresh).toBeFocused()
    await expect(back).toBeVisible()
  })
}

test('Issue subtasks show keyboard focus and open the scoped Ticket', async ({ page }) => {
  await page.goto('/console/issue?id=mass-i1')
  const sidebar = page.getByLabel('Issue 侧栏')
  const open = sidebar.getByRole('link', { name: '打开 Session' })
  const first = sidebar.getByRole('region', { name: 'Ticket 子任务' }).getByRole('link').first()
  await expect(first).toBeVisible()
  await open.press('Tab')
  await expect(first).toBeFocused()
  await expect(first).toHaveCSS('outline-style', 'solid')
  await expect(first).toBeInViewport()
  const href = await first.getAttribute('href')
  await first.press('Enter')
  await expect(page).toHaveURL(routing + href)
  await expect(page.getByRole('link', { name: '返回看板' })).toHaveAttribute('href', '/console/board')
  await expect(page.getByLabel('Ticket 侧栏').getByRole('link', { name: 'Observer routing Issue' })).toHaveAttribute('href', '/console/issue?id=mass-i1')
})
