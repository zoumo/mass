import { expect, type Locator, type Page } from '@playwright/test'

export const markdownFixture = [
  '# Markdown fixture',
  '',
  'Read the **important** text and [fixture guide](https://example.invalid/markdown-guide).',
  '',
  '- First item',
  '- Second item',
  '',
  '> A quoted line.',
  '',
  '```ts',
  'const value = 1',
  '```',
  '',
  '![remote image](https://markdown-image.invalid/markdown.png)',
  '',
  '<div data-raw-html>Untrusted HTML</div>',
  '<img src="https://markdown-image.invalid/raw.png">',
  '<script>window.injected = true</script>',
  '',
].join('\n')

export async function expectMarkdown(rendered: Locator, code = 'const value = 1\n') {
  await expect(rendered.getByRole('heading', { name: 'Markdown fixture' })).toBeVisible()
  await expect(rendered.locator('strong')).toHaveText('important')
  await expect(rendered.getByRole('listitem')).toHaveText(['First item', 'Second item'])
  await expect(rendered.locator('blockquote')).toHaveText('A quoted line.')
  await expect(rendered.getByRole('link', { name: 'fixture guide' })).toHaveAttribute('href', 'https://example.invalid/markdown-guide')
  await expect(rendered.locator('pre code.language-ts')).toHaveJSProperty('textContent', code)
  await expect(rendered.locator('img, script, [data-raw-html]')).toHaveCount(0)
}

export async function trackMarkdownImages(page: Page) {
  const requests: string[] = []
  await page.route('https://markdown-image.invalid/**', route => {
    requests.push(route.request().url())
    return route.abort()
  })
  return requests
}
