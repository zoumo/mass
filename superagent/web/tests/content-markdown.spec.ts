import { expect } from '@playwright/test'
import { observerTest as test } from './browser-fixtures'
import { trackMarkdownImages } from './markdown-fixture'

const table = [
  '| 原阻塞项 | 复测结论 | 负责人 | 时间 | 证据 |',
  '| --- | --- | --- | --- | --- |',
  '| 构建 | **通过** | QA | 今天 | `build` |',
].join('\n')

test('Message and diagnostic details render GFM while subjects and truncated previews stay readable', async ({ page }) => {
  const title = '## **复查** [发布](https://example.invalid/check)'
  const text = [title, table, '- [x] ~~旧结论~~', '![example](https://markdown-image.invalid/test.png)',
    '<img src="https://markdown-image.invalid/raw.png">', '[unsafe](javascript:alert(1))'].join('\n\n')
  const images = await trackMarkdownImages(page)
  const id = 'formatted'
  await page.route('**/trigger-messages?*', route => route.fulfill({
    json: { items: [{ id, text: title }, { id: 'partial', text: '[未完成](https://example.inva' }] },
  }))
  await page.route('**/trigger-messages/formatted?*', route => route.fulfill({
    json: { id, source: 'dws', content: [{ type: 'text', text }] },
  }))
  await page.goto('/console/message')
  await expect(page.locator('.message-row .row-title')).toHaveText(['复查 发布', '未完成'])
  await page.locator('.message-row').first().click()
  await page.setViewportSize({ width: 390, height: 800 })
  for (const label of ['查看全文', '查看原文']) {
    const body = page.getByTestId('message-body')
    await expect(body.getByRole('columnheader').first()).toHaveText('原阻塞项')
    await expect(body.locator('td strong')).toHaveText('通过')
    await expect(body.getByRole('checkbox')).toBeChecked()
    await expect(body.locator('del')).toHaveText('旧结论')
    await expect(body.locator('img, script, a[href^="javascript:"]')).toHaveCount(0)
    await expect(body.locator('a')).toHaveAttribute('href', 'https://example.invalid/check')
    expect(await body.locator('table').evaluate(table => {
      const scroller = table.parentElement!
      return scroller.scrollWidth > scroller.clientWidth && getComputedStyle(scroller).overflowX === 'auto'
    })).toBe(true)
    expect(await body.evaluate(el => el.scrollWidth <= el.clientWidth && el.clientWidth <= window.innerWidth)).toBe(true)
    await page.getByRole('button', { name: label, exact: true }).click()
    await expect(body).toHaveJSProperty('textContent', text)
    if (label === '查看全文') await page.getByRole('link', { name: '完整记录' }).click()
  }
  expect(images).toEqual([])
})

test('Issue activity and Router use plain labels and expand the same Markdown reason', async ({ page }) => {
  const reason = '按**“分发依据”**查看 [记录](https://example.invalid/event)'
  const event = {
    event_id: 'route-md', kind: 'routed_message', issueId: 'i-md', internal_info: reason,
    sender: { kind: 'router' }, recipient: { kind: 'issue', issue_id: 'i-md' },
  }
  await page.route('**/issues/i-md', route => route.fulfill({ json: {
    id: 'i-md', title: 'Issue', summary: { type: 'markdown', data: { text: table } },
  } }))
  await page.route('**/issues/i-md/activity?*', route => route.fulfill({ json: { items: [{
    id: 'event-md', eventId: event.event_id, messageId: 'm-md', kind: event.kind,
    sender_kind: 'router', title: '## **测试消息**', summary: reason,
  }] } }))
  await page.route('**/trigger-messages/m-md', route => route.fulfill({ json: {
    id: 'm-md', content: [{ type: 'text', text: table }],
  } }))
  await page.route('**/internal-events/route-md', route => route.fulfill({ json: event }))
  await page.goto('/console/issue?id=i-md')
  await expect(page.getByLabel('当前摘要').getByRole('table')).toBeVisible()
  const feed = page.getByRole('region', { name: '活动流', exact: true })
  await expect(feed.locator('summary p')).toHaveText('按“分发依据”查看 记录')
  await expect(feed.locator('.issue-row-object')).toHaveText('测试消息')
  await feed.locator('summary').click()
  await expect(feed.getByRole('table')).toBeVisible()
  await expect(feed.getByRole('link', { name: '记录', exact: true })).toHaveAttribute('href', 'https://example.invalid/event')
  await feed.getByRole('button', { name: '查看原文' }).click()
  await expect(feed.locator('pre')).toHaveJSProperty('textContent', table)

  await page.route('**/trigger-messages?view=router*', route => route.fulfill({ json: { items: [{
    id: 'm-md', text: '## **测试消息**', routing: { state: 'routed' },
    targets: [{ id: event.event_id, issueId: 'i-md', reason, sender: 'router' }],
  }] } }))
  await page.route('**/internal-events?messageId=m-md*', route => route.fulfill({ json: { items: [event] } }))
  await page.goto('/console/router?id=m-md')
  await expect(page.locator('.router-brief > span')).toHaveText('按“分发依据”查看 记录')
  await expect(page.locator('.router-facts strong')).toHaveText('“分发依据”')
})

test('Diagnostic history and interleaved live previews keep sources, chunk boundaries and raw evidence distinct', async ({ page }) => {
  await page.route('**/session-bindings/preview?*', route => route.fulfill({
    json: { id: 'preview', sessionId: 'session', sessionUid: 'uid', role: 'issue' },
  }))
  await page.route('**/session-bindings/preview/history?*', route => route.fulfill({
    json: { events: [
      { id: 'prompt', type: 'user.message', text: table, truncated: true },
      { id: 'tool', type: 'agent.tool_call', text: '**literal**' },
    ] },
  }))
  await page.addInitScript(() => {
    const fetch = window.fetch.bind(window)
    window.fetch = (input, init) => {
      if (!String(input).endsWith('/session-bindings/preview/live')) return fetch(input, init)
      const stream = new ReadableStream({
        start(controller) {
          const send = (frame: unknown) => controller.enqueue(new TextEncoder().encode(JSON.stringify(frame) + '\n'))
          send({ kind: 'connected' })
          const onFrame = (event: Event) => send((event as CustomEvent).detail)
          window.addEventListener('preview-frame', onFrame)
          init?.signal?.addEventListener('abort', () => window.removeEventListener('preview-frame', onFrame))
        },
      })
      return Promise.resolve(new Response(stream))
    }
  })
  await page.goto('/console/?view=session-bindings&id=preview')
  const history = page.getByRole('region', { name: 'Session 历史' })
  await expect(history.getByRole('table')).toBeVisible()
  await expect(history.locator('pre')).toHaveText('**literal**')
  await history.getByRole('button', { name: '查看原文' }).click()
  await expect(history.locator('.markdown-source')).toHaveJSProperty('textContent', table)
  await expect(history).toContainText('预览已截断')
  const live = page.getByRole('region', { name: 'Session 实时预览' })
  await expect(live.getByText('实时连接')).toBeVisible()
  const send = (id: string, sourceThreadId: string, text?: string) => page.evaluate(frame => {
    window.dispatchEvent(new CustomEvent('preview-frame', { detail: frame }))
  }, {
    kind: text ? 'preview' : 'history_changed',
    event: { id, messageId: 'shared', type: text ? 'agent.message_chunk' : 'agent.message', text, _meta: { codex: { sourceThreadId } } },
  })
  await send('one', 'parent', table.slice(0, 8))
  await send('one', 'parent', table.slice(0, 8))
  await send('two', 'child', '**子线程**')
  await send('three', 'parent', table.slice(8))
  await expect(live.getByRole('columnheader').first()).toHaveText('原阻塞项')
  await expect(live.locator('strong')).toHaveText(['通过', '子线程'])
  await send('saved', 'parent')
  await expect(live.getByRole('table')).toHaveCount(0)
  await expect(live.locator('strong')).toHaveText('子线程')
  await send('four', 'parent', '请**“核对”**结果。')
  await expect(live.locator('.markdown-text').last()).toHaveText('请“核对”结果。')
  await send('line-start', 'other-source', '请**“核对\n')
  await send('line-end', 'other-source', '清单”**后继续。')
  await expect(live.locator('.markdown-text').last()).toHaveText('请“核对 清单”后继续。')
  await send('five', 'other', '**待确认')
  await expect(live.locator('strong').last()).toHaveText('待确认')
  await page.evaluate(() => window.dispatchEvent(new CustomEvent('preview-frame', { detail: {
    kind: 'preview', event: { id: 'end', type: 'session.state_update', text: 'idle' },
  } })))
  await expect(live.locator('.markdown-text').last()).toHaveText('**待确认')
})
