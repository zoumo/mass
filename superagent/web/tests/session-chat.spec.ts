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
