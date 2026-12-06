import { expect, test } from '@playwright/test'

const message = (sessionId: string, number: number) => ({
  namespace: 'fixture', sessionName: sessionId, sessionId, eventId: sessionId + '-' + number,
  time: '2026-12-01T12:00:00Z', type: 'user.message',
  payload: { content: [{ type: 'text', text: sessionId + ' message ' + number }] },
})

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
  await expect(page.getByText('当前没有可用的 Session', { exact: true })).toBeVisible()
  await expect(page.locator('.sc-chat')).toBeVisible({ timeout: 5000 })
  expect(bindingReads).toBeGreaterThanOrEqual(2)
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
  await page.addInitScript(() => {
    const fetch = window.fetch.bind(window)
    window.fetch = (input, init) => {
      if (!String(input).endsWith('/chat/live')) return fetch(input, init)
      const stream = new ReadableStream({
        start(controller) {
          const send = (frame: unknown) => controller.enqueue(new TextEncoder().encode(JSON.stringify(frame) + '\n'))
          send({ kind: 'connected', state: 'idle' })
          const onEvent = (e: Event) => send({ kind: 'event', event: (e as CustomEvent).detail })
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

  await page.goto('/console/?chat=issue&id=first')
  const more = page.getByRole('button', { name: '继续读取历史' })
  await more.click()
  const messages = page.locator('.sc-prompt .sc-text')
  await expect(messages).toHaveCount(101)
  const live = message('first', 102)
  stored.push(live)
  await page.evaluate(event => window.dispatchEvent(new CustomEvent('fixture-session-event', { detail: event })), live)
  await expect(messages.last()).toHaveText('first message 102')
  await page.evaluate(event => window.dispatchEvent(new CustomEvent('fixture-session-event', { detail: event })), {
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
