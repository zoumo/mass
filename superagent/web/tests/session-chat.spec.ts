import { expect, test, type Page } from '@playwright/test'
import { expectMarkdown, markdownFixture, trackMarkdownImages } from './markdown-fixture'

const message = (sessionId: string, number: number) => ({
  namespace: 'fixture', sessionName: sessionId, sessionId, eventId: sessionId + '-' + number,
  time: '2026-12-01T12:00:00Z', type: 'user.message',
  payload: { content: [{ type: 'text', text: sessionId + ' message ' + number }] },
})

const usage = (sessionId: string, number: number, payload: Record<string, unknown>) => ({
  namespace: 'fixture', sessionName: sessionId, sessionId, eventId: sessionId + '-usage-' + number,
  time: '2026-12-07T12:00:00Z', type: 'session.usage_update', payload,
})

async function mockSessionStream(page: Page) {
  await page.addInitScript(() => {
    const fetch = window.fetch.bind(window)
    window.fetch = (input, init) => {
      if (!String(input).endsWith('/chat/live')) return fetch(input, init)
      const stream = new ReadableStream({
        start(controller) {
          const send = (frame: unknown) => controller.enqueue(new TextEncoder().encode(JSON.stringify(frame) + '\n'))
          send({ kind: 'connected', state: 'idle' })
          const onEvent = (event: Event) => send({ kind: 'event', event: (event as CustomEvent).detail })
          const close = () => {
            window.removeEventListener('fixture-session-event', onEvent)
            window.removeEventListener('fixture-disconnect', close)
            init?.signal?.removeEventListener('abort', close)
            controller.close()
          }
          window.addEventListener('fixture-session-event', onEvent)
          window.addEventListener('fixture-disconnect', close)
          init?.signal?.addEventListener('abort', close, { once: true })
        },
      })
      return Promise.resolve(new Response(stream))
    }
  })
  return (event: unknown) => page.evaluate(detail => window.dispatchEvent(new CustomEvent('fixture-session-event', { detail })), event)
}

test('Session chat retries a pending Ticket Session until it becomes ready', async ({ page }) => {
  let bindingReads = 0
  await page.route('**/apis/core/v1/tickets/pending-ticket', route => route.fulfill({
    json: { title: 'Pending Ticket', currentSessionBindingId: 'pending-binding' },
  }))
  await page.route('**/apis/core/v1/session-bindings/pending-binding', route => {
    bindingReads++
    return route.fulfill({ json: {
      id: 'pending-binding', name: 'pending-binding', namespace: 'fixture',
      role: 'ticket', ownerId: 'pending-ticket', state: bindingReads === 1 ? 'pending' : 'ready',
      sessionId: bindingReads === 1 ? '' : 'pending-session',
      sessionUid: bindingReads === 1 ? '' : 'pending-session-uid',
    } })
  })
  await page.route('**/session-bindings/pending-binding/chat/live', route => route.fulfill({
    contentType: 'text/plain',
    body: JSON.stringify({ kind: 'connected', state: 'idle' }) + '\n',
  }))
  await page.route('**/session-bindings/pending-binding/chat/history', route => route.fulfill({ json: { events: [] } }))

  await page.goto('/console/?chat=ticket&id=pending-ticket')
  await expect(page.getByText('正在等待 Session 就绪…', { exact: true })).toBeVisible()
  await expect(page.locator('.sc-chat')).toBeVisible({ timeout: 5000 })
  expect(bindingReads).toBeGreaterThanOrEqual(2)
})

test('Session chat explains a blocked Issue and opens the original chat after recovery', async ({ page }) => {
  let ready = false
  let issueResumeStatus = ''
  const privateValue = 'synthetic-private-binding-value'
  await page.route('**/apis/core/v1/issues/blocked-issue', route => route.fulfill({
    json: { title: 'Blocked Issue', sessionBindingId: 'original-binding' },
  }))
  await page.route('**/apis/core/v1/session-bindings/original-binding', route => route.fulfill({
    json: {
      id: 'original-binding', name: 'original-session', namespace: 'fixture',
      role: 'issue', ownerId: 'blocked-issue', state: ready ? 'ready' : 'blocked',
      lastError: ready ? '' : 'session_native_owner_unknown',
      issueResumeStatus,
      sessionId: 'original-session', sessionUid: 'original-uid', token: privateValue,
    },
  }))
  await page.addInitScript(() => {
    const fetch = window.fetch.bind(window)
    window.fetch = (input, init) => {
      if (!String(input).endsWith('/original-binding/chat/live')) return fetch(input, init)
      const stream = new ReadableStream({
        start(controller) {
          controller.enqueue(new TextEncoder().encode('{"kind":"connected","state":"idle"}\n'))
          init?.signal?.addEventListener('abort', () => controller.close(), { once: true })
        },
      })
      return Promise.resolve(new Response(stream))
    }
  })
  await page.route('**/session-bindings/original-binding/chat/history', route => route.fulfill({
    json: { events: [message('original-session', 1)] },
  }))

  await page.goto('/console/?chat=issue&id=blocked-issue')
  const status = page.getByRole('status')
  await expect(status).toContainText('无法确认原 Session 的归属')
  await expect(status).toContainText('original-binding')
  await expect(page.getByText(privateValue)).toHaveCount(0)
  await expect(page.getByRole('textbox', { name: '消息' })).toHaveCount(0)
  await expect(page.getByRole('button', { name: /发送|取消工作|回答/ })).toHaveCount(0)

  issueResumeStatus = 'waiting_online'
  await expect(status).toContainText('正在等待连接上线')
  await expect(page.getByRole('textbox', { name: '消息' })).toHaveCount(0)

  ready = true
  await expect(page.getByText('original-session message 1')).toBeVisible({ timeout: 7000 })
  await page.getByRole('textbox', { name: '消息' }).fill('继续原会话')
  const sent = page.waitForRequest(request => request.url().endsWith('/original-binding/chat') && request.method() === 'POST')
  await page.route('**/session-bindings/original-binding/chat', route => route.fulfill({ json: { result: 'applied_new_work' } }))
  await page.getByRole('button', { name: '发送' }).click()
  expect((await sent).postDataJSON()).toEqual({ action: 'prompt', text: '继续原会话' })
})

test('Session chat shows only the public Issue resume classification', async ({ page }) => {
  let issueResumeStatus = ''
  const privateReason = '/private/provider/material.json'
  await page.route('**/apis/core/v1/issues/blocked-issue', route => route.fulfill({
    json: { title: 'Blocked Issue', sessionBindingId: 'original-binding' },
  }))
  await page.route('**/apis/core/v1/session-bindings/original-binding', route => route.fulfill({
    json: {
      id: 'original-binding', name: 'original-session', namespace: 'fixture',
      role: 'issue', ownerId: 'blocked-issue', state: 'blocked',
      lastError: 'session_resume_failed', issueResumeStatus, errorReason: privateReason,
    },
  }))
  const classifications = {
    temporarily_unavailable: '原 Session 暂时无法恢复',
    owner_conflict: '原 Session 已有控制者或仍有操作未结算',
    recovery_material_missing: '缺少原 Session 的恢复材料',
    outcome_unknown: '无法确认原 Session 的恢复结果',
    failed: '原 Session 恢复失败，原因未分类',
  }
  for (const [classification, hint] of Object.entries(classifications)) {
    issueResumeStatus = classification
    await page.goto('/console/?chat=issue&id=blocked-issue')
    await expect(page.getByRole('status')).toContainText(hint)
    await expect(page.getByText(privateReason)).toHaveCount(0)
    await expect(page.getByRole('textbox', { name: '消息' })).toHaveCount(0)
  }
})

test('Session chat shows Issue Session rebuild progress and links the retired conversation', async ({ page }) => {
  let rebuilt = false
  await page.route('**/apis/core/v1/issues/rebuilt-issue', route => route.fulfill({
    json: { title: 'Rebuilt Issue', sessionBindingId: rebuilt ? 'rebuilt-binding' : 'original-binding' },
  }))
  await page.route('**/apis/core/v1/session-bindings/original-binding', route => route.fulfill({
    json: {
      id: 'original-binding', name: 'original-session', namespace: 'fixture',
      role: 'issue', ownerId: 'rebuilt-issue', state: 'blocked',
      lastError: 'session_native_owner_unknown', issueRebuildStatus: 'rebuilding',
      sessionId: 'original-session', sessionUid: 'original-uid',
    },
  }))
  await page.route('**/apis/core/v1/session-bindings/rebuilt-binding', route => route.fulfill({
    json: {
      id: 'rebuilt-binding', name: 'rebuilt-session', namespace: 'fixture',
      role: 'issue', ownerId: 'rebuilt-issue', state: 'ready',
      sessionId: 'rebuilt-session', sessionUid: 'rebuilt-uid',
      issueRebuildStatus: 'rebuilt', previousSessionBindingId: 'original-binding',
    },
  }))
  await page.addInitScript(() => {
    const fetch = window.fetch.bind(window)
    window.fetch = (input, init) => {
      if (!String(input).endsWith('/rebuilt-binding/chat/live')) return fetch(input, init)
      const stream = new ReadableStream({
        start(controller) {
          controller.enqueue(new TextEncoder().encode('{"kind":"connected","state":"idle"}\n'))
          init?.signal?.addEventListener('abort', () => controller.close(), { once: true })
        },
      })
      return Promise.resolve(new Response(stream))
    }
  })
  await page.route('**/session-bindings/rebuilt-binding/chat/history', route => route.fulfill({
    json: { events: [message('rebuilt-session', 1)] },
  }))

  await page.goto('/console/?chat=issue&id=rebuilt-issue')
  const status = page.getByRole('status')
  await expect(status).toContainText('正在重建新的 Session')

  rebuilt = true
  await expect(page.getByText('rebuilt-session message 1')).toBeVisible({ timeout: 7000 })
  await expect(page.getByText('已在新的 Session 上恢复，可继续对话。')).toBeVisible()
  await expect(page.getByRole('link', { name: '查看原会话绑定' }))
    .toHaveAttribute('href', /view=session-bindings&id=original-binding/)
  await expect(page.getByRole('textbox', { name: '消息' })).toBeVisible()
})

test('Session chat distinguishes a failed read from an Issue with no binding', async ({ page }) => {
  await page.route('**/apis/core/v1/issues/failed-read', route => route.fulfill({
    json: { title: 'Failed read', sessionBindingId: 'failed-binding' },
  }))
  await page.route('**/apis/core/v1/session-bindings/failed-binding', route => route.fulfill({
    status: 503, json: { message: 'fixture-secret' },
  }))
  await page.route('**/apis/core/v1/issues/no-binding', route => route.fulfill({
    json: { title: 'No binding' },
  }))

  await page.goto('/console/?chat=issue&id=failed-read')
  await expect(page.getByRole('status')).toHaveText('无法读取 Session 绑定，正在重试。')
  await expect(page.getByText('fixture-secret')).toHaveCount(0)
  await page.goto('/console/?chat=issue&id=no-binding')
  await expect(page.getByRole('status')).toHaveText('当前没有 Session 绑定')
})

test('Session chat keeps paged and live durable messages across reconnect and isolates the next binding', async ({ page }) => {
  const stored = Array.from({ length: 101 }, (_, i) => message('first', i + 1))
  await page.route('**/apis/core/v1/issues/*', route => {
    const id = new URL(route.request().url()).pathname.split('/').at(-1)!
    return route.fulfill({ json: { title: id, sessionBindingId: id } })
  })
  await page.route('**/apis/core/v1/session-bindings/*', route => {
    const id = new URL(route.request().url()).pathname.split('/').at(-1)!
    return route.fulfill({ json: {
      id, name: id, namespace: 'fixture', role: 'issue', ownerId: id,
      sessionId: id, sessionUid: id, state: 'ready',
    } })
  })
  await page.route('**/session-bindings/first/chat/history*', route => route.fulfill({
    json: new URL(route.request().url()).searchParams.get('cursor') === 'second-page'
      ? { events: stored.slice(100) } : { events: stored.slice(0, 100), next: 'second-page' },
  }))
  await page.route('**/session-bindings/second/chat/history', route => route.fulfill({ json: { events: [message('second', 1)] } }))
  const send = await mockSessionStream(page)

  await page.goto('/console/?chat=issue&id=first')
  const more = page.getByRole('button', { name: '继续读取历史' })
  await more.click()
  const messages = page.locator('.sc-prompt .markdown-text')
  await expect(messages).toHaveCount(101)
  const live = message('first', 102)
  stored.push(live)
  await send(live)
  await expect(messages.last()).toHaveText('first message 102')
  await send({
    ...live, eventId: 'running-before-disconnect', type: 'session.state_update', payload: { state: 'running' },
  })
  const cancel = page.getByRole('button', { name: '取消工作' })
  await expect(cancel).toBeEnabled()
  await page.evaluate(() => window.dispatchEvent(new Event('fixture-disconnect')))
  stored.push(message('first', 103))
  await page.getByRole('button', { name: '重新连接' }).click()
  await expect(more).toBeEnabled()
  await expect(cancel).toBeDisabled()
  await expect(messages.filter({ hasText: /^first message 10[12]$/ })).toHaveText(['first message 101', 'first message 102'])
  await more.click()
  await expect(messages).toHaveText(stored.map(event => event.payload.content[0].text))

  await page.getByRole('button', { name: '查看事件流' }).click()
  await expect(page.getByText('103 条事件', { exact: true })).toBeVisible()

  await page.evaluate(() => {
    history.pushState(null, '', '?chat=issue&id=second')
    window.dispatchEvent(new PopStateEvent('popstate'))
  })
  await expect(messages).toHaveText(['second message 1'])
})

test('Session chat renders message bodies, assembles a split fence, and keeps originals and diagnostics', async ({ page }) => {
  const sessionId = 'markdown'
  const textBlock = (text: string) => ({ type: 'text', text })
  const sessionEvent = (number: number, type: string, itemId: string, payload: unknown) => ({
    ...message(sessionId, number), type, itemId, payload,
  })
  const prompt = sessionEvent(1, 'user.message', 'prompt', { content: [textBlock(markdownFixture)] })
  await page.route('**/apis/core/v1/issues/markdown', route => route.fulfill({
    json: { title: 'Markdown session', sessionBindingId: sessionId },
  }))
  await page.route('**/apis/core/v1/session-bindings/markdown', route => route.fulfill({
    json: { id: sessionId, name: sessionId, namespace: 'fixture', role: 'issue', ownerId: sessionId,
      sessionId, sessionUid: sessionId, state: 'ready' },
  }))
  await page.route('**/session-bindings/markdown/chat/history', route => route.fulfill({ json: { events: [prompt] } }))
  const send = await mockSessionStream(page)
  const imageRequests = await trackMarkdownImages(page)
  await page.goto('/console/?chat=issue&id=markdown')

  const user = page.locator('.sc-prompt')
  await expectMarkdown(user.locator('.markdown-text'))
  await user.getByText('查看原文', { exact: true }).click()
  await expect(user.locator('.markdown-text')).toBeHidden()
  await expect(user.locator('pre.markdown-source')).toHaveJSProperty('textContent', markdownFixture)

  const split = markdownFixture.indexOf('```ts') + 2
  const firstChunk = markdownFixture.slice(0, split)
  const secondChunk = markdownFixture.slice(split)
  await send(sessionEvent(2, 'agent.message_chunk', 'reply', { content: [textBlock(firstChunk)] }))
  const reply = page.locator('.sc-response').first()
  const rendered = reply.locator('.markdown-text').first()
  await expect(rendered.getByRole('heading', { name: 'Markdown fixture' })).toBeVisible()
  await expect(rendered.locator('pre code')).toHaveCount(0)
  await send(sessionEvent(3, 'agent.message_chunk', 'different-reply', { content: [textBlock('A separate message.')] }))
  const second = sessionEvent(4, 'agent.message_chunk', 'reply', { content: [textBlock(secondChunk)] })
  await send(second)
  await send(second)
  await expectMarkdown(rendered)
  await expect(page.locator('.sc-response').nth(1)).toHaveText(/A separate message/)
  await expect(reply.locator('.markdown-text')).toHaveCount(1)
  await reply.getByText('查看原文', { exact: true }).click()
  const source = reply.locator('pre.markdown-source').first()
  await expect(source).toBeVisible()
  await expect(source).toHaveJSProperty('textContent', markdownFixture)

  const final = markdownFixture.replace('const value = 1', 'const value = 2')
  const resourceText = '**Keep resource text literal**'
  const image = { type: 'image', mimeType: 'image/gif', data: 'R0lGODlhAQABAIAAAAAAAP///yH5BAEAAAAALAAAAAABAAEAAAIBRAA7' }
  await send(sessionEvent(5, 'agent.message', 'reply', { content: [
    textBlock(final), image,
    { type: 'resource', resource: { uri: 'file:///fixture.txt', text: resourceText } },
  ] }))
  await expect(source).toHaveJSProperty('textContent', final)
  await reply.getByText('查看原文', { exact: true }).click()
  await expectMarkdown(rendered, 'const value = 2\n')
  await expect(page.locator('.sc-response')).toHaveCount(2)
  await expect(reply.getByRole('img', { name: '消息图片' })).toHaveAttribute('src', /^data:image\/gif;base64,/)
  await reply.getByText('file:///fixture.txt', { exact: true }).click()
  await expect(reply.locator('details').filter({ hasText: 'file:///fixture.txt' }).locator('pre')).toHaveText(resourceText)

  const rawInput = { argument: '**literal tool input**' }
  await send(sessionEvent(6, 'agent.tool_call', 'tool', { id: 'tool', title: 'Fixture tool', rawInput }))
  await page.locator('.sc-activity > summary').click()
  await page.getByText('Fixture tool', { exact: true }).click()
  await expect(page.locator('.sc-tool-section pre')).toHaveJSProperty('textContent', JSON.stringify(rawInput, null, 2))

  await page.getByRole('button', { name: '查看事件流' }).click()
  await expect(page.getByRole('heading', { name: 'Markdown fixture' })).toHaveCount(0)
  const chunks = page.locator('[data-event-type="agent.message_chunk"]')
  await expect(chunks).toHaveCount(3)
  await expect(chunks.first().locator('.sc-text')).toHaveJSProperty('textContent', firstChunk)
  await expect(chunks.last().locator('.sc-text')).toHaveJSProperty('textContent', secondChunk)
  await chunks.first().getByText('原始字段', { exact: false }).click()
  await expect(chunks.first().locator('.sc-event-json pre')).toContainText('"itemId": "reply"')
  expect(await page.evaluate(() => 'injected' in window)).toBe(false)
  expect(imageRequests).toEqual([])
})

test('Session usage keeps context, turn, and totals independent', async ({ page }) => {
  const events = [
    usage('usage', 1, {
      context: {
        state: 'available', observedAt: '2026-12-07T12:00:00Z',
        usedTokens: 120, windowTokens: 1000, usedPercent: 12, model: 'synthetic-model',
      },
      turn: { turnId: 'turn-1', totalTokens: 40, coverage: 'main' },
      totals: {
        scope: 'session', coverage: 'main', totalTokens: 900,
        cost: { amount: 0.03, currency: 'USD' },
      },
    }),
    usage('usage', 2, { context: { state: 'unknown', observedAt: '2026-12-07T12:01:00Z' } }),
    usage('usage', 3, { turn: { turnId: 'turn-2', totalTokens: 77, coverage: 'tree' } }),
    usage('usage', 4, { totals: { scope: 'attachment', coverage: 'native', cost: { amount: 0.25, currency: 'USD' } } }),
    usage('usage', 5, { totals: { scope: 'session', coverage: 'native', totalTokens: 0 } }),
  ]
  await page.route('**/apis/core/v1/issues/usage', route => route.fulfill({
    json: { title: 'Usage', sessionBindingId: 'usage' },
  }))
  await page.route('**/apis/core/v1/session-bindings/usage', route => route.fulfill({
    json: {
      id: 'usage', name: 'usage', namespace: 'fixture', role: 'issue', ownerId: 'usage',
      sessionId: 'usage', sessionUid: 'usage-uid', state: 'ready',
    },
  }))
  await page.route('**/session-bindings/usage/chat/live', route => route.fulfill({
    contentType: 'text/plain',
    body: JSON.stringify({ kind: 'connected', state: 'idle' }) + '\n',
  }))
  await page.route('**/session-bindings/usage/chat/history', route => route.fulfill({ json: { events } }))

  await page.goto('/console/?chat=issue&id=usage')
  await page.getByRole('button', { name: '查看事件流' }).click()
  const cards = page.locator('[data-event-type="session.usage_update"]')
  await expect(cards).toHaveCount(events.length)

  const mixed = cards.nth(0)
  await expect(mixed.locator('[data-usage-block="context"]')).toContainText('120 tokens')
  await expect(mixed.locator('[data-usage-block="context"]')).toContainText('/ 1,000 tokens')
  await expect(mixed.locator('[data-usage-block="context"]')).toContainText('12%')
  await expect(mixed.locator('[data-usage-block="turn"]')).toContainText('本轮')
  await expect(mixed.locator('[data-usage-block="turn"]')).toContainText('40 tokens')
  await expect(mixed.locator('[data-usage-block="turn"]')).toContainText('主线程')
  await expect(mixed.locator('[data-usage-block="totals"]')).toContainText('Session 累计')
  await expect(mixed.locator('[data-usage-block="totals"]')).toContainText('900 tokens')
  await expect(mixed.locator('[data-usage-block="totals"]')).toContainText('0.03 USD')
  await expect(mixed.locator('progress')).toHaveCount(1)

  const unknown = cards.nth(1).locator('[data-usage-block="context"]')
  await expect(unknown).toContainText('上下文')
  await expect(unknown).toContainText('未知')
  await expect(unknown).not.toContainText('0%')
  await expect(cards.nth(1).locator('progress')).toHaveCount(0)

  await expect(cards.nth(2).locator('[data-usage-block="turn"]')).toContainText('含子 Agent')
  await expect(cards.nth(2).locator('progress')).toHaveCount(0)

  const costOnly = cards.nth(3).locator('[data-usage-block="totals"]')
  await expect(costOnly).toContainText('本次附着累计')
  await expect(costOnly).toContainText('原生口径')
  await expect(costOnly).toContainText('0.25 USD')
  await expect(costOnly).not.toContainText('tokens')
  await expect(cards.nth(3).locator('progress')).toHaveCount(0)

  await expect(cards.nth(4).locator('[data-usage-block="totals"]')).toContainText('0 tokens')
  await expect(page.locator('.sc-usage progress')).toHaveCount(1)
})
