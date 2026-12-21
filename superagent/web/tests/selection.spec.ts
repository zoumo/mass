import { expect, test, type Locator } from '@playwright/test'
import { routing } from './endpoints.mjs'

test.use({ baseURL: routing })

function appearance(surface: Locator) {
  return surface.evaluate(element => {
    const style = getComputedStyle(element)
    const { width, height } = element.getBoundingClientRect()
    return {
      fill: style.backgroundColor,
      text: getComputedStyle(element.querySelector('strong') ?? element).color,
      edges: [style.borderTop, style.borderRight, style.borderBottom, style.borderLeft],
      shadow: style.boxShadow,
      size: [width, height],
    }
  })
}

async function checkSelection(link: Locator, surface = link) {
  const page = link.page()
  await expect(link).toBeVisible()
  const normal = await appearance(surface)
  await link.click()
  await page.mouse.move(0, 0)
  await expect(link).toHaveAttribute('aria-current', 'true')
  const selected = await appearance(surface)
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

test('Ticket selection preserves the list separators', async ({ page }) => {
  await page.goto('/console/ticket')
  await checkSelection(page.getByLabel('最近的 Ticket').getByRole('link').nth(1))
})

test('Issue conversation highlights the whole current row', async ({ page }) => {
  await page.goto('/console/issue-conversation')
  const row = page.getByLabel('Issues', { exact: true }).getByRole('listitem').filter({ hasText: 'Archived sample Issue' })
  await checkSelection(row.getByRole('link', { name: /Archived sample Issue/ }), row)
})
