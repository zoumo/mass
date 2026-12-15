import { expect, test } from '@playwright/test'
import { routing } from './endpoints.mjs'

test.use({
 baseURL: routing,
 viewport: { width: 1280, height: 1060 },
})

test('PR links appear only on Issue detail and retain their source messages', async ({ page, request }, testInfo) => {
 const internal = 'https://review.example.invalid/code/Repo%2FSDK?change=42&next=a%2fb&utm_source=identity#review%2Fversion'
 const github = 'https://github.com/example/alpha/pull/42'
 const methods: string[] = []
 page.on('request', r => {
  if (r.url().includes('/v1/')) {
   methods.push(r.method())
   expect(r.headers()['authorization']).toBeUndefined()
  }
 })
 await page.goto('/console/issue')
 await page.getByRole('link', { name: /Observer routing Issue/ }).click()
 const workContext = page.getByRole('article')
 await workContext.getByText(/登记的拉取请求/).click()
 await expect(workContext.getByRole('link', { name: internal, exact: true })).toBeVisible()
 await expect(workContext.getByRole('link', { name: github, exact: true })).toHaveAttribute('href', github)
 await expect(workContext.locator('details').filter({ hasText: '登记的拉取请求' }).getByRole('link')).toHaveText([internal, github])
 const links = workContext.locator('.issue-acceptance li')
 await expect(links.filter({hasText:internal})).toContainText('已退订')
 const threadData = await (await request.get('/apis/core/v1/threads/' + encodeURIComponent(github))).json()
 await expect(links.filter({hasText:github})).toContainText('已订阅')
 await expect(links.filter({hasText:github})).toContainText(threadData.subscriptions[0].id)
 await workContext.getByRole('link', { name: '所属 Ticket' }).click()
 await page.getByRole('complementary').getByRole('link', {name:/Verify sample build/}).click()
 await expect(workContext.getByRole('heading', { name: 'Verify sample build' })).toBeVisible()
 await expect(workContext.getByRole('link', { name: github, exact: true })).toHaveCount(0)
 await expect(workContext.getByRole('link', { name: internal, exact: true })).toHaveCount(0)

 // The Thread URL includes nested escapes, slashes, query parameters and a fragment.
 const thread = await request.get('/apis/core/v1/threads/' + encodeURIComponent(internal))
 expect(thread.status()).toBe(200)
 expect(await thread.json()).toMatchObject({ id: internal })
 await page.goto('/console/?view=threads&id=' + encodeURIComponent(internal))
 const detail = page.getByRole('dialog')
 await expect(detail.getByText('暂未收到来源消息', { exact: true })).toBeVisible()
 await page.screenshot({ path: testInfo.outputPath('pr-without-source-input.png'), fullPage: true, animations: 'disabled' })

 await page.goto('/console/?view=threads&id=' + encodeURIComponent(github))
 await detail.getByRole('button', { name: '查看线程消息' }).click()
 await expect(page).toHaveURL(/view=messages&threadId=/)
 await page.getByRole('button', { name: 'Synthetic PR review arrived.', exact: true }).click()
 await expect(detail.getByTestId('message-body')).toHaveText('Synthetic PR review arrived.')
 expect(new Set(methods)).toEqual(new Set(['GET']))
})
