import { expect, test, type Locator } from '@playwright/test'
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

test('Message selection emphasizes the title and preserves list separators', async ({ page }) => {
  await page.goto(main + '/console/message')
  await checkSelection(page.getByLabel('最近消息').getByRole('link').nth(1))
})

test('Ticket list restores keyboard focus and preserves row separators on return', async ({ page }) => {
  await page.goto('/console/ticket')
  const list = page.getByLabel('最近的 Ticket')
  const row = list.getByRole('link').nth(1)
  const before = await appearance(row)
  await row.press('Enter')
  await expect(list).toHaveCount(0)
  await page.getByRole('link', { name: '返回 Ticket 列表' }).press('Enter')
  await expect(row).toBeFocused()
  await expect(row).not.toHaveCSS('outline-width', '0px')
  expect(await appearance(row)).toEqual(before)
})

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
  await expect(page.getByRole('link', { name: '返回 Ticket 列表' })).toHaveAttribute('href', '/console/ticket?issueId=mass-i1')
})
