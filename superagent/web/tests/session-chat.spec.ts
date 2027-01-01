import { expect, type Page } from '@playwright/test'
import { observerTest as test, fixtureEndpoint, nativeChatTest, routingTest } from './browser-fixtures'
import { audit, routing } from './endpoints.mjs'
import { expectMarkdown, markdownFixture, trackMarkdownImages } from './markdown-fixture'

const message = (sessionId: string, number: number) => ({
  sessionRef: { namespace: 'fixture', name: sessionId }, eventId: sessionId + '-' + number,
  time: '2026-12-01T12:00:00Z', type: 'user.message',
  itemId: `item-${number}`, payload: { messageId: `msg-${number}`, content: [{ type: 'text', text: sessionId + ' message ' + number }] },
})

const usage = (sessionId: string, number: number, payload: Record<string, unknown>) => ({
  sessionRef: { namespace: 'fixture', name: sessionId }, eventId: sessionId + '-usage-' + number,
  time: '2026-12-07T12:00:00Z', type: 'session.usage_update', payload,
})

async function mockSessionStream(page: Page, options: { manual?: boolean; lateHistory?: string; observeId?: string } = {}) {
  await page.addInitScript(({ manual, lateHistory, observeId }) => {
    const fetch = window.fetch.bind(window)
    const fixture = Object.assign(window, { fixtureStreams: 0 })
    window.fetch = (input, init) => {
      if (lateHistory && String(input).includes(lateHistory)) return fetch(input, { ...init, signal: undefined })
      if (observeId ? !String(input).includes(`/${observeId}/live?`) : !String(input).endsWith('/chat/live')) return fetch(input, init)
      let cleanup = () => {}
      const stream = new ReadableStream({
        start(controller) {
          const send = (frame: unknown) => controller.enqueue(new TextEncoder().encode(JSON.stringify(frame) + '\n'))
          if (!manual) send({ kind: 'connected', state: 'idle' })
          const onFrame = (event: Event) => send((event as CustomEvent).detail)
          const close = () => { cleanup(); controller.close() }
          cleanup = () => {
            window.removeEventListener('fixture-session-frame', onFrame)
            window.removeEventListener('fixture-disconnect', close)
            init?.signal?.removeEventListener('abort', close)
          }
          window.addEventListener('fixture-session-frame', onFrame)
          window.addEventListener('fixture-disconnect', close)
          init?.signal?.addEventListener('abort', close, { once: true })
          fixture.fixtureStreams++
        },
        cancel() { cleanup() },
      })
      return Promise.resolve(new Response(stream))
    }
  }, options)
  return (event: unknown) => sendFrame(page, { kind: 'event', event })
}

const sendFrame = (page: Page, frame: unknown) =>
  page.evaluate(detail => window.dispatchEvent(new CustomEvent('fixture-session-frame', { detail })), frame)
const streamCount = (page: Page) => page.evaluate(() => Reflect.get(window, 'fixtureStreams'))
const connectStream = (page: Page) => sendFrame(page, { kind: 'connected', state: 'idle' })
const disconnectStream = (page: Page) => page.evaluate(() => window.dispatchEvent(new Event('fixture-disconnect')))
const historyPath = (id: string) => `**/session-bindings/${id}/chat/history?*`
const historyParameters = (url: string) => {
  const query = new URL(url).searchParams
  return [query.get('order'), query.get('cursor')] as const
}
const messages = (id: string, first: number, last: number) =>
  Array.from({ length: last - first + 1 }, (_, index) => message(id, index + first))

test('Ticket Session keeps the Issue, Ticket and Session object path visible', async ({ page }) => {
  const ticketID = 'ticket-path'
  const issueID = 'issue-path'
  const bindingID = 'binding-path'
  await page.route(`**/apis/core/v1/tickets/${ticketID}`, route => route.fulfill({
    json: { title: 'Ticket path', issueId: issueID, issueTitle: 'Issue path', currentSessionBindingId: bindingID },
  }))
  await page.route(`**/apis/core/v1/issues/${issueID}`, route => route.fulfill({ json: { title: 'Issue path' } }))
  await page.route(`**/apis/core/v1/session-bindings/${bindingID}`, route => route.fulfill({ json: {
    id: bindingID, name: 'session-path', namespace: 'fixture', role: 'ticket', ownerId: ticketID,
    sessionId: 'session-path', generation: 1, state: 'ready',
  } }))
  await mockSessionStream(page)
  await mockSavedHistory(page, bindingID, [message('session-path', 1)])

  await page.goto(`/console/?chat=ticket&id=${ticketID}`)
  const path = page.getByRole('navigation', { name: '对象路径' })
  await expect(path).toBeVisible()
  await expect(path.getByRole('link', { name: /Issue path/ })).toHaveAttribute('href', /issue-path/)
  await expect(path.getByRole('link', { name: /Ticket path/ })).toHaveAttribute('href', /ticket-path/)
  await expect(path.getByText('session-path', { exact: true })).toBeVisible()
})

async function expectMessageIDs(page: Page, id: string, first: number, last: number) {
  await expect.poll(() => page.locator('.sc-prompt[data-event-id]').evaluateAll(rows =>
    rows.map(row => row.getAttribute('data-event-id')))).toEqual(messages(id, first, last).map(event => event.eventId))
}

async function mockIssueBinding(page: Page, id: string) {
  await page.route(`**/apis/core/v1/issues/${id}`, route => route.fulfill({
    json: { title: id, sessionBindingId: id },
  }))
  await page.route(`**/apis/core/v1/session-bindings/${id}`, route => route.fulfill({ json: {
    id, name: id, namespace: 'fixture', role: 'issue', ownerId: id,
    sessionId: id, generation: 1, state: 'ready',
  } }))
}

const fixtureTarget = (id: string) => ({ namespace: 'fixture', name: id, sessionId: id, bindingGeneration: 1 })
const accepted = { sent: 'yes', accepted: 'yes' }
const promptReceipt = (promptId: string) => ({ promptId, evidence: accepted })

async function mockSavedHistory(page: Page, id: string, saved: { eventId: string }[] = []) {
  await page.route(historyPath(id), route => {
    const [order, cursor] = historyParameters(route.request().url())
    const position = Number(cursor)
    return route.fulfill({ json: {
      events: order === 'desc' ? saved.slice().reverse() : saved.slice(position),
      resumeAfter: String(saved.length),
    } })
  })
}

for (const outcome of ['written', 'error', 'wrong-id', 'missing'] as const) {
  test(`Prompt distinguishes written evidence from ${outcome} transport outcome`, async ({ page }) => {
    const id = 'prompt-' + outcome
    const evidence = { sent: 'yes', accepted: 'unknown' }
    const commands: unknown[] = []
    await mockIssueBinding(page, id)
    await mockSavedHistory(page, id)
    await mockSessionStream(page)
    await page.route(`**/session-bindings/${id}/chat`, route => {
      const command = route.request().postDataJSON()
      commands.push(command)
      const receipt = { promptId: outcome === 'wrong-id' ? 'other-input' : command.promptId, evidence }
      if (outcome === 'error') return route.fulfill({ status: 503, json: {
        error: { code: 'outcome_unknown', message: '请求结果未知' }, receipt,
      } })
      return route.fulfill({ json: outcome === 'missing' ? {} : receipt })
    })
    await page.goto(`/console/?chat=issue&id=${id}`)
    const draft = page.getByRole('textbox', { name: '消息' })
    const submit = page.getByRole('button', { name: '发送' })
    await draft.fill('发送证据')
    await submit.click()
    const status = page.locator('.sc-dock').getByRole('status')
    if (outcome === 'written') {
      await expect(status).toHaveText('已写出，原生接纳未知')
      await expect(draft).toHaveValue('')
      await expect(submit).toBeDisabled()
    } else {
      await expect(status).toHaveText(outcome === 'error' ? '请求结果未知' : /无法确认.*写出/)
      await expect(draft).toHaveValue('发送证据')
    }
    expect(commands).toHaveLength(1)
    expect(commands[0]).toMatchObject({ action: 'prompt', target: fixtureTarget(id), text: '发送证据', promptId: expect.any(String) })
    const { promptId } = commands[0] as { promptId: string }
    await page.getByLabel('Session 详情', { exact: true }).click()
    await page.getByText('最近回执 · 发送', { exact: true }).click()
    const details = page.getByText('最近回执 · 发送', { exact: true }).locator('..')
    await expect(details).toContainText(promptId)
    if (outcome === 'written' || outcome === 'error') {
      await expect(details.locator('pre').last()).toContainText('"sent": "yes"')
      await expect(details.locator('pre').last()).toContainText('"accepted": "unknown"')
      await expect(details.locator('pre').last()).toContainText(promptId)
    } else {
      await expect(details.locator('pre')).toHaveCount(0)
    }
    if (outcome === 'written') await expect(details).not.toContainText('重试')
    else await expect(details).not.toContainText('已写出，原生接纳未知')
  })
}

test('History displays dialogue but cannot restore an approval or drive live controls', async ({ page }) => {
  const id = 'history-not-live'
  const approval = (number: number, name: string) => ({ ...message(id, number), type: 'session.interaction_requested', payload: {
    interaction: name, request: { kind: 'permission', title: name, options: [
      { optionId: 'once', name, kind: 'allow', scope: 'once' },
    ] },
  } })
  const state = { ...message(id, 3), type: 'session.state_update', payload: { state: 'running', previousState: 'idle' } }
  const usageUpdate = usage(id, 4, {})
  const historical = approval(2, 'Historical approval')
  const current = approval(5, 'Current approval')
  const saved = [{ ...message(id, 1), type: 'dialogue.user' }, historical, state, usageUpdate]
  await mockIssueBinding(page, id)
  await mockSavedHistory(page, id, saved)
  const emit = await mockSessionStream(page)
  let usageReads = 0
  await page.route(`**/session-bindings/${id}/usage?*`, route => {
    usageReads++
    return route.fulfill({ json: { ...fixtureTarget(id), contextUsage: { usedTokens: usageReads, windowTokens: 100 } } })
  })
  const commands: unknown[] = []
  await page.route(`**/session-bindings/${id}/chat`, route => {
    commands.push(route.request().postDataJSON())
    return route.fulfill({ json: { interaction: current.payload.interaction } })
  })
  await page.goto(`/console/?chat=issue&id=${id}`)
  await expect(page.getByText(id + ' message 1', { exact: true })).toBeVisible()
  await expect(page.getByRole('button', { name: 'Historical approval' })).toHaveCount(0)
  await expect(page.getByRole('button', { name: '取消工作' })).toHaveCount(0)
  await expect.poll(() => usageReads).toBe(1)
  expect(commands).toHaveLength(0)

  await emit({ ...state, eventId: 'live-running' })
  await emit({ ...usageUpdate, eventId: 'live-usage' })
  await emit(current)
  await expect(page.getByRole('button', { name: '取消工作' })).toBeEnabled()
  await expect.poll(() => usageReads).toBe(2)
  const liveApproval = page.getByRole('button', { name: 'Current approval' })
  await expect(liveApproval).toBeEnabled()
  await liveApproval.click()
  await expect.poll(() => commands).toEqual([{
    action: 'answer', target: fixtureTarget(id), interaction: current.payload.interaction,
    answer: { outcome: 'selected', optionId: 'once' },
  }])
  await emit({ ...message(id, 6), type: 'session.interaction_closed', payload: {
    interaction: current.payload.interaction, outcome: 'answered',
  } })
  await expect(page.locator('.sc-interaction')).toContainText('已回答')
  await expect(liveApproval).toBeDisabled()
  saved.push(current)
  await page.reload()
  await expect(page.getByText(id + ' message 1', { exact: true })).toBeVisible()
  await expect(page.getByRole('button', { name: /approval/ })).toHaveCount(0)
  expect(commands).toHaveLength(1)
})

test('Session chat matches history and live by name and shows only received failure evidence', async ({ page }) => {
  const id = 'permanent-name'
  const nativeID = 'changed-native-id'
  await mockIssueBinding(page, id)
  await page.route(`**/apis/core/v1/session-bindings/${id}`, route => route.fulfill({ json: {
    id, name: id, namespace: 'fixture', role: 'issue', ownerId: id, sessionId: nativeID, generation: 2, state: 'ready',
  } }))
  const old = { ...message(id, 1), type: 'agent.message', agent: { runtimeName: 'old-runtime', sessionId: 'previous-native' } }
  const current = { ...message(id, 2), type: 'agent.message', itemId: old.itemId, agent: { runtimeName: 'next-runtime', sessionId: nativeID } }
  const unattributed = { ...message(id, 3), type: 'agent.message', itemId: old.itemId }
  const saved: (typeof old | typeof unattributed)[] = [old]
  await mockSavedHistory(page, id, saved)
  const emit = await mockSessionStream(page)
  const commands: unknown[] = []
  await page.route(`**/session-bindings/${id}/chat`, route => {
    const command = route.request().postDataJSON()
    commands.push(command)
    const failure = { code: 'outcome_unknown', message: '无法确认原生接纳' }
    return route.fulfill({ status: 503, json: commands.length === 1 ? {
      error: failure,
      receipt: { promptId: command.promptId, evidence: { sent: 'yes', accepted: 'unknown' } },
    } : { error: { ...failure, message: '没有可用回执' } } })
  })
  await page.goto(`/console/?chat=issue&id=${id}`)
  await expect(page.getByText(id + ' message 1', { exact: true })).toBeVisible()
  await expect.poll(() => streamCount(page)).toBeGreaterThan(0)
  await emit(old)
  saved.push(current, unattributed)
  await emit(current)
  await emit(unattributed)
  await expect(page.locator('.sc-response')).toHaveText([/message 1/, /message 2/, /message 3/])

  const draft = page.getByRole('textbox', { name: '消息' })
  const submit = page.getByRole('button', { name: '发送' })
  await draft.fill('等待确认')
  await submit.click()
  await expect(page.getByRole('status').filter({ hasText: '无法确认原生接纳' })).toBeVisible()
  await expect(draft).toHaveValue('等待确认')
  await page.getByLabel('Session 详情', { exact: true }).click()
  const details = page.locator('details').filter({ has: page.getByText('最近回执 · 发送', { exact: true }) }).last()
  await details.getByText('最近回执 · 发送').click()
  await expect(details.locator('pre')).toContainText('"sent": "yes"')
  await expect(details.locator('pre')).toContainText('"accepted": "unknown"')
  await expect(details).not.toContainText('已提交')
  await page.getByLabel('Session 详情', { exact: true }).click()
  await submit.click()
  await expect(page.getByRole('status').filter({ hasText: '没有可用回执' })).toBeVisible()
  await expect(details.locator('pre')).toHaveCount(0)
  await expect(draft).toHaveValue('等待确认')
  expect(commands).toHaveLength(2)
  expect(commands[0]).toMatchObject({ target: { namespace: 'fixture', name: id, sessionId: nativeID, bindingGeneration: 2 } })
  expect(commands[1]).toEqual(commands[0])

  await emit({ ...message(id, 4), sessionRef: { namespace: 'other', name: id } })
  await expect(page.getByText(/收到其他 Session 的事件/)).toBeVisible()
  await expect(page.getByText(id + ' message 4', { exact: true })).toHaveCount(0)
})

test('SDK dialogue preserves separate observations and shows a coverage gap once', async ({ page }) => {
  const id = 'sdk-dialogue'
  const native = { ...message(id, 1), type: 'dialogue.user', payload: {
    source: 'native', kind: 'unverified', author: 'unknown', content: [{ type: 'text', text: '同文' }],
  } }
  const local = { ...message(id, 2), type: 'dialogue.user', payload: {
    source: 'local', kind: 'human', evidence: 'written', content: [{ type: 'text', text: '同文' }],
  } }
  const gap = { ...message(id, 3), type: 'session.history_coverage', payload: {
    status: 'gap', reason: 'anchor_lost',
  } }
  await mockIssueBinding(page, id)
  const emit = await mockSessionStream(page)
  await mockSavedHistory(page, id, [native, local, gap])
  await page.goto(`/console/?chat=issue&id=${id}`)
  await expect(page.locator('.sc-prompt').getByText('同文', { exact: true })).toHaveCount(2)
  await emit(native)
  await emit(local)
  await emit(gap)
  await expect(page.locator('.sc-prompt').getByText('同文', { exact: true })).toHaveCount(2)
  await expect(page.getByText(/原生输入 · 归属待核/)).toHaveCount(1)
  await expect(page.getByText(/用户 · 已写出/)).toHaveCount(1)
  await expect(page.getByText(/原生历史有缺口 · anchor_lost/)).toHaveCount(1)
})

routingTest('Control chat recovers original pending approval and question across reloads', async ({ page, request }) => {
  const state = await request.get(`${audit}/state`)
  expect(state.ok()).toBeTruthy()
  const { issueId } = await state.json()
  const approval = page.getByRole('button', { name: 'Approve fixture once' })
  const form = page.getByRole('textbox', { name: '表单 JSON' })
  const ask = async (kind: string) => {
    const response = await request.post(`${audit}/chat-interaction/${kind}`)
    expect(response.status()).toBe(204)
  }
  await ask('permission')
  await page.goto(`${routing}/console/?chat=issue&id=${issueId}`)
  await expect(approval).toHaveCount(1)
  await expect(approval).toBeEnabled()
  await ask('form')
  await expect(form).toHaveCount(1)
  await expect(form).toBeEnabled()

  await page.reload()
  await expect(approval).toHaveCount(1)
  await expect(approval).toBeEnabled()
  await expect(form).toHaveCount(1)
  await expect(form).toBeEnabled()
  const submit = async (button: ReturnType<Page['getByRole']>, interaction: string, answer: unknown) => {
    const replied = page.waitForResponse(response => response.url().endsWith('/chat') && response.request().method() === 'POST')
    await button.click()
    const response = await replied
    expect(response.ok()).toBeTruthy()
    expect(response.request().postDataJSON()).toMatchObject({ action: 'answer', interaction, answer, target: { bindingGeneration: expect.any(Number) } })
    await expect(button).toBeDisabled()
  }
  await submit(approval, 'fixture-permission', { outcome: 'selected', optionId: 'allow' })
  await form.fill('{"answer":"yes"}')
  await submit(page.getByRole('button', { name: '提交', exact: true }), 'fixture-form', { action: 'accept', content: { answer: 'yes' } })
  await expect(page.locator('.sc-interaction').getByText('已回答', { exact: true })).toHaveCount(2)

  await page.reload()
  await page.getByRole('textbox', { name: '消息' }).fill('connection probe')
  await expect(page.getByRole('button', { name: '发送' })).toBeEnabled()
  expect((await request.post(`${audit}/emit-live`)).status()).toBe(204)
  await expect(page.getByText(/Live before disconnect/).first()).toBeVisible()
  await expect(approval).toHaveCount(0)
  await expect(form).toHaveCount(0)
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
      generation: 1,
    } })
  })
  await mockSessionStream(page)
  await mockSavedHistory(page, 'pending-binding')

  await page.goto('/console/?chat=ticket&id=pending-ticket')
  await expect(page.getByText('正在等待 Session 就绪…', { exact: true })).toBeVisible()
  await expect(page.locator('.sc-chat')).toBeVisible({ timeout: 5000 })
  expect(bindingReads).toBeGreaterThanOrEqual(2)
})

test('Session chat explains a pending Issue and opens the original chat after recovery', async ({ page }) => {
  let ready = false
  let classification = 'attempting'
  const privateValue = 'synthetic-private-binding-value'
  await page.route('**/apis/core/v1/issues/blocked-issue', route => route.fulfill({
    json: { title: 'Blocked Issue', sessionBindingId: 'original-binding' },
  }))
  await page.route('**/apis/core/v1/session-bindings/original-binding', route => route.fulfill({
    json: {
      id: 'original-binding', name: 'original-session', namespace: 'fixture',
      role: 'issue', ownerId: 'blocked-issue', state: ready ? 'ready' : 'pending',
      recovery: { status: ready ? 'completed' : 'observing', resume: { classification } },
      sessionId: 'original-session', generation: 1, token: privateValue,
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
  await mockSavedHistory(page, 'original-binding', [message('original-session', 1)])

  await page.goto('/console/?chat=issue&id=blocked-issue')
  const status = page.getByRole('status')
  await expect(status).toContainText('正在恢复原 Session')
  await expect(status).toContainText('original-binding')
  await expect(page.getByText(privateValue)).toHaveCount(0)
  await expect(page.getByRole('textbox', { name: '消息' })).toHaveCount(0)
  await expect(page.getByRole('button', { name: /发送|取消工作|回答/ })).toHaveCount(0)

  classification = 'waiting_online'
  await expect(status).toContainText('正在等待连接上线')
  await expect(page.getByRole('textbox', { name: '消息' })).toHaveCount(0)

  ready = true
  await expect(page.getByText('original-session message 1')).toBeVisible({ timeout: 7000 })
  await page.getByRole('textbox', { name: '消息' }).fill('继续原会话')
  const sent = page.waitForRequest(request => request.url().endsWith('/original-binding/chat') && request.method() === 'POST')
  let requests = 0
  await page.route('**/session-bindings/original-binding/chat', route => {
    const { promptId } = route.request().postDataJSON()
    return ++requests === 1
      ? route.fulfill({ status: 503, json: { error: { code: 'outcome_unknown', message: '发送结果待核' } } })
      : route.fulfill({ json: { promptId, evidence: { sent: 'yes', accepted: 'yes' } } })
  })
  await page.getByRole('button', { name: '发送' }).click()
  const original = (await sent).postDataJSON()
  expect(original).toEqual({
    action: 'prompt', text: '继续原会话', promptId: expect.stringMatching(/^[a-f0-9]{32}$/),
    target: { namespace: 'fixture', name: 'original-session', sessionId: 'original-session', bindingGeneration: 1 },
  })
  await expect(page.getByRole('status').filter({ hasText: '发送结果待核' })).toBeVisible()
  const retried = page.waitForRequest(request => request.url().endsWith('/original-binding/chat') && request.method() === 'POST')
  await page.getByRole('button', { name: '发送' }).click()
  expect((await retried).postDataJSON()).toEqual(original)
  await expect(page.getByRole('textbox', { name: '消息' })).toHaveValue('')
})

test('Session chat shows only the public Issue resume classification', async ({ page }) => {
  let resumeClassification = ''
  const privateReason = '/private/provider/material.json'
  await page.route('**/apis/core/v1/issues/blocked-issue', route => route.fulfill({
    json: { title: 'Blocked Issue', sessionBindingId: 'original-binding' },
  }))
  await page.route('**/apis/core/v1/session-bindings/original-binding', route => route.fulfill({
    json: {
      id: 'original-binding', name: 'original-session', namespace: 'fixture',
      role: 'issue', ownerId: 'blocked-issue', state: 'pending',
      recovery: { status: 'observing', resume: { classification: resumeClassification } }, errorReason: privateReason,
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
    resumeClassification = classification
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
      role: 'issue', ownerId: 'rebuilt-issue', state: 'pending',
      recovery: { status: 'observing', closeExpectedVersion: 'version' },
      sessionId: 'original-session', generation: 1,
    },
  }))
  await page.route('**/apis/core/v1/session-bindings/rebuilt-binding', route => route.fulfill({
    json: {
      id: 'rebuilt-binding', name: 'rebuilt-session', namespace: 'fixture',
      role: 'issue', ownerId: 'rebuilt-issue', state: 'ready',
      sessionId: 'rebuilt-session', generation: 1,
      previousSessionBindingId: 'original-binding',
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
  await mockSavedHistory(page, 'rebuilt-binding', [message('rebuilt-session', 1)])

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

for (const touch of [false, true]) {
  test.describe(touch ? 'Touch' : 'Mouse', () => {
    test.use({ hasTouch: touch })
    test('A second press on Send cannot cancel running work', async ({ page }) => {
      const id = 'repeat-send'
      await page.clock.install()
      await mockIssueBinding(page, id)
      await mockSavedHistory(page, id)
      const emit = await mockSessionStream(page)
      const commands: string[] = []
      await page.route('**/session-bindings/repeat-send/chat', route => {
        const { action, promptId } = route.request().postDataJSON()
        commands.push(action)
        return route.fulfill({ json: action === 'cancel' ? { result: 'controlAcknowledged', evidence: accepted } : promptReceipt(promptId) })
      })
      await page.goto('/console/?chat=issue&id=' + id)
      await expect.poll(() => streamCount(page)).toBe(1)
      await emit({ ...message(id, 1), type: 'session.state_update', payload: { state: 'running' } })
      const stop = page.getByRole('button', { name: '取消工作' })
      await expect(stop).toBeEnabled()
      await page.getByRole('textbox', { name: '消息' }).fill('继续')
      const send = page.getByRole('button', { name: '发送' })
      const box = (await send.boundingBox())!
      const press = () => touch ? page.touchscreen.tap(box.x + 18, box.y + 18) : page.mouse.click(box.x + 18, box.y + 18)
      await page.clock.pauseAt(await page.evaluate(() => new Date(Date.now() + 1000).toISOString()))
      await press()
      await expect(stop).toBeEnabled()
      await page.clock.fastForward(touch ? 100 : 80)
      await press()
      await expect(stop).toBeEnabled()
      expect(commands).toEqual(['prompt'])
      await page.clock.fastForward(350)
      await press()
      await expect(stop).toBeDisabled()
      await expect.poll(() => commands.slice()).toEqual(['prompt', 'cancel'])
    })
  })
}

test('Growing drafts keep processing visible without moving readers through history', async ({ page }) => {
  const id = 'processing-scroll'
  await page.setViewportSize({ width: 375, height: 760 })
  await mockIssueBinding(page, id)
  await mockSavedHistory(page, id, messages(id, 1, 40))
  const emit = await mockSessionStream(page)
  await page.goto('/console/?chat=issue&id=' + id)
  await expect(page.getByText(id + ' message 40')).toBeVisible()
  await emit({ ...message(id, 41), type: 'session.state_update', payload: { state: 'running' } })
  const status = page.getByText('正在处理', { exact: true })
  const composer = page.getByRole('textbox', { name: '消息' })
  const viewport = page.locator('.sc-viewport')
  await expect(status).toBeInViewport({ ratio: 1 })
  const draft = '长消息\n'.repeat(30)
  await composer.fill(draft)
  await expect(status).toBeInViewport({ ratio: 1 })
  await composer.clear()
  await viewport.evaluate(node => { node.scrollTop = 120 })
  await expect(status).not.toBeInViewport()
  await composer.fill(draft)
  await expect.poll(() => viewport.evaluate(node => node.scrollTop)).toBe(120)
  await expect(status).not.toBeInViewport()
})

test('Processing follows the latest reply and stays out of raw events', async ({ page }, info) => {
  const id = 'processing'
  await mockIssueBinding(page, id)
  const prompt = message(id, 1)
  prompt.payload.content[0].text = '帮我检查一下会话断线后，消息会不会重复。'
  const saved = [prompt]
  await mockSavedHistory(page, id, saved)
  const emit = await mockSessionStream(page)
  await page.goto('/console/?chat=issue&id=' + id)
  await expect(page.getByText(prompt.payload.content[0].text)).toBeVisible()
  await emit({ ...message(id, 2), type: 'session.state_update', payload: { state: 'running' } })
  const status = page.getByText('正在处理', { exact: true })
  await expect(status).toBeVisible()
  const reply = { ...message(id, 3), type: 'agent.message' }
  reply.payload.content[0].text = '我检查了历史消息和实时消息的合并逻辑。接下来会模拟断线重连，核对每条消息是否只出现一次。'
  saved.push(reply)
  await emit(reply)
  const response = page.getByText(reply.payload.content[0].text)
  await expect(response).toBeVisible()
  const box = (await response.boundingBox())!
  expect((await status.boundingBox())!.y).toBeGreaterThan(box.y + box.height)
  await page.screenshot({ path: info.outputPath('processing.png') })
  await page.getByRole('button', { name: '查看事件流' }).click()
  await expect(status).toHaveCount(0)
  await page.getByLabel('Session 详情', { exact: true }).click()
  await expect(page.locator('.sc-popover').getByText('运行中', { exact: true })).toBeVisible()
})

test('The composer switches one button between Stop and Send without moving usage', async ({ page }, info) => {
  const id = 'running-controls'
  await mockIssueBinding(page, id)
  await mockSavedHistory(page, id)
  const emit = await mockSessionStream(page)
  const receipt = Promise.withResolvers<void>()
  const commands: string[] = []
  await page.route('**/session-bindings/running-controls/chat', async route => {
    const { action, promptId } = route.request().postDataJSON()
    commands.push(action)
    if (action === 'cancel') await receipt.promise
    await route.fulfill({ json: action === 'cancel' ? { result: 'controlAcknowledged', evidence: accepted } : promptReceipt(promptId) })
  })
  await page.route('**/session-bindings/running-controls/usage?*', route => route.fulfill({ json: {
    ...fixtureTarget(id), contextUsage: { usedTokens: 108528, windowTokens: 258400 },
  } }))
  await page.setViewportSize({ width: 375, height: 760 })
  await page.goto('/console/?chat=issue&id=' + id)
  const composer = page.getByRole('textbox', { name: '消息' })
  const stop = page.getByRole('button', { name: '取消工作' })
  const ring = page.getByRole('button', { name: /Session 用量/ })
  const send = page.getByRole('button', { name: '发送' })
  await expect(ring).toHaveAccessibleName(/42%/)
  await expect(stop).toHaveCount(0)
  await expect(send).toBeDisabled()
  await expect(composer).toHaveCSS('resize', 'none')
  const status = page.getByText('正在处理', { exact: true })
  await expect(status).toHaveCount(0)
  const primary = page.getByRole('button', { name: /^(发送|取消工作)$/ })
  const positions = async () => Promise.all([ring.boundingBox(), primary.boundingBox()])
  const idle = await positions()
  await page.screenshot({ path: info.outputPath('idle.png') })
  await composer.fill('开始')
  await send.click()
  await expect(composer).toHaveValue('')
  await expect(stop).toHaveCount(0)
  await emit({ ...message(id, 1), type: 'session.state_update', payload: { state: 'running' } })
  await expect(stop).toBeEnabled()
  await expect(send).toHaveCount(0)
  await expect(status).toBeVisible()
  await expect(page.getByText('开始对话')).toHaveCount(0)
  await expect(stop).toHaveCSS('background-color', 'rgb(255, 255, 255)')
  expect(await positions()).toEqual(idle)
  await page.screenshot({ path: info.outputPath('running.png') })
  await composer.press('Enter')
  await composer.fill('  ')
  await composer.press('Enter')
  await expect(stop).toBeEnabled()
  await composer.fill('继续')
  await expect(status).toBeVisible()
  await composer.dispatchEvent('keydown', { key: 'Enter', isComposing: true })
  await expect(send).toBeEnabled()
  await expect(stop).toHaveCount(0)
  await expect(send).toHaveCSS('background-color', 'rgb(44, 104, 196)')
  expect(await positions()).toEqual(idle)
  await page.screenshot({ path: info.outputPath('draft.png') })
  await composer.press('Shift+Enter')
  await expect(composer).toHaveValue('继续\n')
  await composer.fill('长消息\n'.repeat(30))
  const size = await composer.evaluate(node => ({
    height: node.clientHeight, content: node.scrollHeight, limit: Math.ceil(innerHeight * .22),
  }))
  expect(size.height).toBeGreaterThan(45)
  expect(size.height).toBeLessThanOrEqual(size.limit)
  expect(size.content).toBeGreaterThan(size.height)
  await expect(send).toBeInViewport()
  await composer.clear()
  await expect(stop).toBeEnabled()
  expect(commands).toEqual(['prompt'])
  await composer.fill('继续')
  await send.click()
  await expect(composer).toHaveValue('')
  await expect(stop).toBeEnabled()
  await stop.press('Enter')
  await expect(stop).toBeDisabled()
  await expect.poll(() => commands.slice()).toEqual(['prompt', 'prompt', 'cancel'])
  receipt.resolve()
  await expect(page.getByRole('status').filter({ hasText: '已确认取消请求，等待状态更新' })).toBeVisible()
  await expect(stop).toBeDisabled()
  await emit({ ...message(id, 2), type: 'session.state_update', payload: { state: 'idle', previousState: 'running' } })
  await expect(stop).toHaveCount(0)
  await expect(send).toBeDisabled()
  await expect(status).toHaveCount(0)
  expect(await positions()).toEqual(idle)
})

test('History merges the opening snapshot with overlapping notifications and polls silent commits', async ({ page }) => {
  const id = 'opening'
  const committed = messages(id, 1, 16)
  const calls: ReturnType<typeof historyParameters>[] = []
  const releaseFirst = Promise.withResolvers<void>()
  await page.clock.install({ time: new Date('2026-12-01T12:00:00Z') })
  await mockIssueBinding(page, id)
  const send = await mockSessionStream(page, { manual: true })
  await page.route(historyPath(id), async route => {
    const [order, cursor] = historyParameters(route.request().url())
    calls.push([order, cursor])
    if (order === 'desc') {
      const snapshot = { events: committed.slice(4).reverse(), next: 'older-5', resumeAfter: 'checkpoint-16' }
      await releaseFirst.promise
      return route.fulfill({ json: snapshot })
    }
    const position = Number(cursor?.split('-').at(-1))
    return route.fulfill({ json: { events: committed.slice(position), resumeAfter: `checkpoint-${committed.length}` } })
  })

  await page.goto(`/console/?chat=issue&id=${id}`)
  await expect.poll(() => streamCount(page)).toBe(1)
  await page.clock.pauseAt(await page.evaluate(() => new Date(Date.now() + 1000).toISOString()))
  expect(calls).toEqual([])
  await connectStream(page)
  await expect.poll(() => calls.slice()).toEqual([['desc', null]])
  committed.push(message(id, 17))
  await send(message(id, 16))
  await send(message(id, 17))
  await send({ ...message(id, 101), type: 'session.state_update', payload: { state: 'running' } })
  await expect(page.getByRole('button', { name: '取消工作' })).toBeEnabled()
  await expect(page.locator('.sc-prompt')).toHaveCount(0)
  expect(calls).toEqual([['desc', null]])
  releaseFirst.resolve()
  await expectMessageIDs(page, id, 5, 17)
  await expect.poll(() => calls.slice()).toEqual([['desc', null], ['asc', 'checkpoint-16']])
  const viewport = page.locator('.sc-viewport')
  expect(await viewport.evaluate(node => node.scrollHeight - node.clientHeight - node.scrollTop)).toBeLessThan(2)

  committed.push(message(id, 18))
  await page.clock.fastForward(5000)
  await send({ ...message(id, 102), type: 'session.state_update', payload: { state: 'idle' } })
  await expect(page.getByRole('button', { name: '取消工作' })).toHaveCount(0)
  expect(calls).toHaveLength(2)
  await page.clock.fastForward(5000)
  await expectMessageIDs(page, id, 5, 18)
  expect(calls).toEqual([['desc', null], ['asc', 'checkpoint-16'], ['asc', 'checkpoint-17']])
})

test('Live and snapshot revisions converge in either order and reconnect releases pending older records', async ({ page }) => {
  const id = 'revision-order'
  const reply = (number: number, version: string) => ({
    ...message(id, number), eventId: `${number}-${version}`, type: 'agent.message',
    payload: { messageId: String(number), content: [{ type: 'text', text: `${number} ${version}` }] },
  })
  const release = Promise.withResolvers<void>()
  let requested = false
  await mockIssueBinding(page, id)
  const send = await mockSessionStream(page)
  await page.route(historyPath(id), async route => {
    const [order, cursor] = historyParameters(route.request().url())
    if (order === 'asc') return route.fulfill({ json: { events: [], resumeAfter: 'end' } })
    if (cursor) return route.fulfill({ json: { events: [reply(1, 'new')] } })
    if (!requested) {
      requested = true
      await release.promise
      return route.fulfill({ json: {
        events: [reply(3, 'old'), reply(2, 'new')], next: 'older', resumeAfter: 'end',
      } })
    }
    return route.fulfill({ json: {
      events: [reply(3, 'new'), reply(2, 'new')], next: 'older', resumeAfter: 'end',
    } })
  })
  await page.goto(`/console/?chat=issue&id=${id}`)
  await expect.poll(() => requested).toBe(true)
  await send(reply(1, 'old'))
  await send(reply(2, 'old'))
  await send(reply(3, 'new'))
  release.resolve()
  const replies = page.locator('.sc-response')
  await expect(replies.last()).toContainText('3 new')
  await send(reply(2, 'new'))
  await expect(replies).toHaveText([/2 new/, /3 new/])
  await disconnectStream(page)
  await page.getByRole('button', { name: '重新连接' }).click()
  await expect.poll(() => streamCount(page)).toBe(2)
  await page.getByRole('button', { name: '加载更早记录' }).click()
  await expect(replies).toHaveText([/1 new/, /2 new/, /3 new/])
})

test('Reconnect drains more than two pages in order while an older page preserves the scroll anchor', async ({ page }) => {
  const id = 'reconnect'
  const committed = messages(id, 1, 24)
  const calls: ReturnType<typeof historyParameters>[] = []
  const releaseCatchUp = Promise.withResolvers<void>()
  const releaseOlder = Promise.withResolvers<void>()
  await mockIssueBinding(page, id)
  const send = await mockSessionStream(page)
  await page.route(historyPath(id), async route => {
    const [order, cursor] = historyParameters(route.request().url())
    calls.push([order, cursor])
    if (order === 'desc') {
      if (cursor) {
        if (cursor === 'older-13') {
          await releaseOlder.promise
          return route.fulfill({ json: { events: committed.slice(0, 12).reverse() } })
        }
        const before = Number(cursor.split('-').at(-1)) - 1
        const start = Math.max(0, before - 12)
        return route.fulfill({ json: {
          events: committed.slice(start, before).reverse(),
          next: start > 0 ? `older-${start + 1}` : undefined,
        } })
      }
      const start = Math.max(0, committed.length - 12)
      return route.fulfill({ json: {
        events: committed.slice(start).reverse(),
        next: start > 0 ? `older-${start + 1}` : undefined,
        resumeAfter: `checkpoint-${committed.length}`,
      } })
    }
    const position = Number(cursor?.split('-').at(-1))
    const end = Math.min(position + 12, committed.length)
    const next = end < committed.length ? `checkpoint-${end}` : undefined
    const snapshot = { events: committed.slice(position, end), next, resumeAfter: `checkpoint-${end}` }
    if (position === 24 && next) await releaseCatchUp.promise
    return route.fulfill({ json: snapshot })
  })

  await page.goto(`/console/?chat=issue&id=${id}`)
  await expectMessageIDs(page, id, 13, 24)
  await expect.poll(() => calls.slice()).toEqual([['desc', null], ['asc', 'checkpoint-24']])
  const cancel = page.getByRole('button', { name: '取消工作' })
  await send({ ...message(id, 100), type: 'session.state_update', payload: { state: 'running' } })
  await expect(cancel).toBeEnabled()
  await disconnectStream(page)
  committed.push(...messages(id, 25, 49))
  await page.getByRole('button', { name: '重新连接' }).click()
  await expect(cancel).toHaveCount(0)
  await expect.poll(() => calls.length).toBe(3)
  expect(calls[2]).toEqual(['asc', 'checkpoint-24'])
  const more = page.getByRole('button', { name: '加载更早记录' })
  await more.click()
  await expect.poll(() => calls[3]).toEqual(['desc', 'older-13'])
  await expect(more).toBeDisabled()
  const viewport = page.locator('.sc-viewport')
  const anchor = page.locator(`[data-event-id="${id}-15"]`)
  await anchor.evaluate(row => {
    const view = row.closest('.sc-viewport')!
    view.scrollTop += row.getBoundingClientRect().top - view.getBoundingClientRect().top + 10
    view.dispatchEvent(new Event('scroll'))
  })
  const anchorOffset = () => anchor.evaluate(row => row.getBoundingClientRect().top - row.closest('.sc-viewport')!.getBoundingClientRect().top)
  const before = await anchorOffset()
  expect(Math.abs(before + 10)).toBeLessThan(2)
  await send(message(id, 26))
  await send(message(id, 35))
  await send({ ...message(id, 101), type: 'session.state_update', payload: { state: 'running' } })
  await expect(cancel).toBeEnabled()
  await expectMessageIDs(page, id, 13, 24)
  releaseCatchUp.resolve()
  await expectMessageIDs(page, id, 13, 49)
  await expect.poll(() => calls.slice()).toEqual([
    ['desc', null], ['asc', 'checkpoint-24'], ['asc', 'checkpoint-24'], ['desc', 'older-13'],
    ['asc', 'checkpoint-36'], ['asc', 'checkpoint-48'],
    ['desc', null], ['desc', 'older-38'], ['desc', 'older-26'], ['desc', 'older-14'],
    ['asc', 'checkpoint-49'],
  ])
  expect(Math.abs(await anchorOffset() - before)).toBeLessThan(2)
  releaseOlder.resolve()
  await expectMessageIDs(page, id, 1, 49)
  expect(Math.abs(await anchorOffset() - before)).toBeLessThan(2)
  await expect(more).toHaveCount(0)

  await viewport.evaluate(node => {
    node.scrollTop = node.scrollHeight
    node.dispatchEvent(new Event('scroll'))
  })
  committed.push(message(id, 50))
  await send(message(id, 50))
  await expectMessageIDs(page, id, 1, 50)
  expect(calls.at(-1)).toEqual(['asc', 'checkpoint-49'])
  expect(calls.filter(([order, cursor]) => order === 'desc' && cursor === null)).toHaveLength(2)
  expect(await viewport.evaluate(node => node.scrollHeight - node.clientHeight - node.scrollTop)).toBeLessThan(2)
})

test('Workspace retains its history checkpoint while the binding refresh is temporarily unavailable', async ({ page }) => {
  const id = 'workspace-revalidation'
  const committed = messages(id, 1, 12)
  const calls: ReturnType<typeof historyParameters>[] = []
  const commands: string[] = []
  let bindingStatus = 200
  await page.clock.install({ time: new Date('2026-12-01T12:00:00Z') })
  await page.clock.pauseAt(new Date('2026-12-01T12:00:01Z'))
  const sendEvent = await mockSessionStream(page)
  page.on('request', call => {
    if (call.method() === 'POST' && new URL(call.url()).pathname.endsWith(`/session-bindings/${id}/chat`)) commands.push(call.url())
  })
  await page.route(`**/apis/core/v1/session-bindings/${id}?view=workspace`, route => route.fulfill({
    status: bindingStatus,
    json: {
      id, name: id, namespace: 'fixture', role: 'issue', ownerId: id, ownerTitle: id,
      sessionId: id, generation: 1, state: 'ready', current: true,
    },
  }))
  await page.route(historyPath(id), route => {
    const [order, cursor] = historyParameters(route.request().url())
    calls.push([order, cursor])
    if (order === 'desc') {
      return route.fulfill({ json: { events: committed.slice(-12).reverse(), resumeAfter: String(committed.length) } })
    }
    const start = Number(cursor)
    const end = Math.min(start + 12, committed.length)
    return route.fulfill({ json: { events: committed.slice(start, end), resumeAfter: String(end),
      next: end < committed.length ? String(end) : undefined } })
  })

  await page.goto(`/console/sessions?id=${id}`)
  await page.getByRole('button', { name: '暂停自动刷新' }).click()
  await expectMessageIDs(page, id, 1, 12)
  await expect.poll(() => calls.slice()).toEqual([['desc', null], ['asc', '12']])
  const refresh = page.getByRole('button', { name: '刷新', exact: true })
  const detail = page.getByRole('region', { name: '所选 Session' })
  const composer = detail.getByRole('textbox', { name: '消息' })
  const send = detail.getByRole('button', { name: '发送' })
  const cancel = detail.getByRole('button', { name: '取消工作' })
  await composer.fill('Unsaved draft during revalidation')
  await expect(send).toBeEnabled()
  await sendEvent({ ...message(id, 100), type: 'session.state_update', payload: { state: 'running' } })
  await expect(detail.getByText('正在处理', { exact: true })).toBeVisible()
  await expect(cancel).toHaveCount(0)
  await expect(send).toBeEnabled()

  bindingStatus = 503
  await refresh.click()
  await expect(detail.getByRole('status').filter({ hasText: /无法确认 Session 绑定|正在重新确认 Session 绑定/ })).toBeVisible()
  await expectMessageIDs(page, id, 1, 12)
  await expect(send).toBeDisabled()
  await expect(cancel).toHaveCount(0)
  await composer.press('Enter')
  committed.push(...messages(id, 13, 37))
  expect(calls).toEqual([['desc', null], ['asc', '12']])

  bindingStatus = 200
  await page.getByRole('button', { name: '恢复自动刷新' }).click()
  await page.clock.fastForward(5000)
  await expectMessageIDs(page, id, 1, 37)
  await expect(composer).toHaveValue('Unsaved draft during revalidation')
  await expect(send).toBeEnabled()
  expect(calls).toEqual([['desc', null], ['asc', '12'], ['asc', '12'], ['asc', '24'], ['asc', '36']])

  await page.getByRole('button', { name: '暂停自动刷新' }).click()
  bindingStatus = 404
  await refresh.click()
  await expect(detail.getByText('不可查看 · 无法确认 Session 绑定')).toBeVisible()
  await expect(composer).toHaveCount(0)
  await expect(detail.locator('[data-event-id]')).toHaveCount(0)

  bindingStatus = 503
  const failure = page.waitForResponse(response => response.status() === 503
    && new URL(response.url()).pathname.endsWith(`/session-bindings/${id}`))
  await refresh.click()
  await failure
  await expect(detail.getByText('不可查看 · 无法确认 Session 绑定')).toBeVisible()
  expect(await streamCount(page)).toBe(1)
  expect(commands).toEqual([])
})

for (const scenario of ['pending interaction', 'in-flight prompt'] as const) {
  test(`A temporary binding failure preserves the Session's ${scenario}`, async ({ page }) => {
    const id = 'binding-control-recovery'
    const releaseReceipt = Promise.withResolvers<void>()
    let bindingStatus = 200
    const sendEvent = await mockSessionStream(page)
    await mockSavedHistory(page, id, [message(id, 1)])
    await page.route(`**/apis/core/v1/session-bindings/${id}?view=workspace`, route => route.fulfill({
      status: bindingStatus,
      json: {
        id, name: id, namespace: 'fixture', role: 'issue', ownerId: id, ownerTitle: id,
        sessionId: id, generation: 1, state: 'ready', current: true,
      },
    }))
    const commands: unknown[] = []
    await page.route(`**/apis/core/v1/session-bindings/${id}/chat`, async route => {
      const command = route.request().postDataJSON()
      commands.push(command)
      if (command.action === 'prompt') await releaseReceipt.promise
      await route.fulfill({ json: command.action === 'prompt' ? promptReceipt(command.promptId) : { interaction: command.interaction, evidence: accepted } })
    })
    await page.goto(`/console/sessions?id=${id}`)
    await page.getByRole('button', { name: '暂停自动刷新' }).click()
    await expectMessageIDs(page, id, 1, 1)
    const refresh = page.getByRole('button', { name: '刷新', exact: true })
    const confirming = page.getByText(/正在重新确认 Session 绑定/)
    const send = page.getByRole('button', { name: '发送' })
    const composer = page.getByRole('textbox', { name: '消息' })
    const approve = page.getByRole('button', { name: 'Approve once' })
    const draft = 'Original prompt'
    if (scenario === 'pending interaction') {
      await sendEvent({
        ...message(id, 2), type: 'session.interaction_requested',
        payload: { interaction: 'approval', blocking: true, request: {
          kind: 'permission', title: 'Pending approval', options: [{ optionId: 'allow', name: 'Approve once' }],
        } },
      })
      await expect(approve).toBeEnabled()
    } else {
      await composer.fill(draft)
      await send.click()
      await expect.poll(() => commands.slice()).toEqual([{ action: 'prompt', text: draft, promptId: expect.any(String), target: fixtureTarget(id) }])
    }
    try {
      bindingStatus = 503
      await refresh.click()
      await expect(confirming).toBeVisible()
      await expect(scenario === 'pending interaction' ? approve : send).toBeDisabled()
      bindingStatus = 200
      await refresh.click()
      await expect(confirming).toHaveCount(0)
      if (scenario === 'pending interaction') {
        await expect(approve).toBeEnabled()
        await approve.click()
        await expect.poll(() => commands.slice()).toEqual([
          { action: 'answer', interaction: 'approval', answer: { outcome: 'selected', optionId: 'allow' }, target: fixtureTarget(id) },
        ])
      } else {
        await expect(send).toBeDisabled()
        await expect(composer).toHaveValue(draft)
        await composer.press('Enter')
        releaseReceipt.resolve()
        await expect(composer).toHaveValue('')
        await page.getByLabel('Session 详情', { exact: true }).click()
        await page.getByText('最近回执 · 发送', { exact: true }).click()
        await expect(page.getByText('已提交', { exact: true })).toBeVisible()
        expect(commands).toEqual([{ action: 'prompt', text: draft, promptId: expect.any(String), target: fixtureTarget(id) }])
      }
      expect(await streamCount(page)).toBe(1)
    } finally {
      releaseReceipt.resolve()
    }
  })
}

for (const visible of ['step heading', 'tool result'] as const) {
  test(`An older page keeps the expanded ${visible} anchored when it restores the turn prompt`, async ({ page }) => {
    const id = 'split-turn'
    const release = Promise.withResolvers<void>()
    const toolCall = (number: number, toolID: string, title: string) => ({
      ...message(id, number), type: 'agent.tool_call', payload: {
        toolCallId: toolID, title, ...(toolID === 'visible-tool' && { rawInput: { query: 'input restored above the result' } }),
      },
    })
    const output = ['Visible tool result', ...Array(90).fill('A line within the result')].join('\n')
    const result = {
      ...message(id, 4), type: 'agent.tool_result',
      payload: { toolCallId: 'visible-tool', title: 'Visible tool', content: [{ type: 'text', text: output }] },
    }
    await mockIssueBinding(page, id)
    await mockSessionStream(page)
    await page.route(historyPath(id), async route => {
      const [order, cursor] = historyParameters(route.request().url())
      if (order === 'asc') return route.fulfill({ json: { events: [], resumeAfter: 'checkpoint-20' } })
      if (!cursor) return route.fulfill({ json: {
        events: [result, ...messages(id, 5, 20)].reverse(), next: 'older-page', resumeAfter: 'checkpoint-20',
      } })
      expect(cursor).toBe('older-page')
      await release.promise
      return route.fulfill({ json: {
        events: [toolCall(3, 'visible-tool', 'Visible tool'), toolCall(2, 'earlier-tool', 'Earlier tool'), message(id, 1)],
      } })
    })

    await page.goto(`/console/?chat=issue&id=${id}`)
    const more = page.getByRole('button', { name: '加载更早记录' })
    const activity = page.locator('.sc-activity')
    await activity.locator(':scope > summary').click()
    const step = activity.locator('.sc-step').filter({ hasText: 'Visible tool result' })
    const heading = step.locator(':scope > summary')
    const outputText = step.getByText(/^Visible tool result/)
    const anchor = visible === 'step heading' ? heading : outputText
    const inset = visible === 'step heading' ? 8 : 70
    await heading.click()
    await expect(outputText).toBeVisible()
    await more.click()
    await expect(more).toBeDisabled()
    await anchor.evaluate((row, inset) => {
      const view = row.closest('.sc-viewport')!
      view.scrollTop += row.getBoundingClientRect().top - view.getBoundingClientRect().top + inset
      view.dispatchEvent(new Event('scroll'))
    }, inset)
    const anchorOffset = () => anchor.evaluate(row => row.getBoundingClientRect().top - row.closest('.sc-viewport')!.getBoundingClientRect().top)
    const before = await anchorOffset()
    expect(Math.abs(before + inset)).toBeLessThan(2)

    release.resolve()
    await expect(page.getByText(`${id} message 1`, { exact: true })).toBeVisible()
    await expect(activity.locator(':scope > summary')).toContainText('2 次工具调用')
    await expect(activity).toHaveJSProperty('open', true)
    await expect(step).toHaveJSProperty('open', true)
    await expect(outputText).toBeVisible()
    expect(Math.abs(await anchorOffset() - before)).toBeLessThan(2)
  })
}

test('The event stream keeps live expansion order across history refreshes and Session switches', async ({ page }) => {
  await page.addInitScript(() => { Reflect.deleteProperty(JSON, 'rawJSON') })
  const id = 'native-order'
  const other = 'native-other'
  const saved = [message(id, 1)]
  const otherSaved = [message(other, 1)]
  const expanded = {
    ...message(id, 2), type: 'session.native_event', payload: { reason: 'expanded' },
    native: { agentType: 'codex', raw: { method: 'fixture-expanded', extra: [null, '原文', 1e20] } },
  }
  const thinking = {
    ...message(id, 3), type: 'agent.thinking',
    payload: { messageId: 'thinking', content: [{ type: 'text', text: 'Thinking through the expansion' }] },
  }
  const reply = {
    ...message(id, 4), type: 'agent.message',
    payload: { messageId: 'answer', content: [{ type: 'text', text: 'Expanded reply' }] },
  }
  await page.clock.install()
  await mockIssueBinding(page, id)
  await mockIssueBinding(page, other)
  await mockSavedHistory(page, id, saved)
  await mockSavedHistory(page, other, otherSaved)
  const send = await mockSessionStream(page)
  await page.goto(`/console/?chat=issue&id=${id}`)
  await expectMessageIDs(page, id, 1, 1)
  await page.getByRole('button', { name: '查看事件流' }).click()

  const rows = page.locator('.sc-events > [data-event-id]')
  const expectOrder = (expected: { eventId: string }[]) => expect.poll(() =>
    rows.evaluateAll(nodes => nodes.map(row => row.getAttribute('data-event-id')))).toEqual(expected.map(event => event.eventId))
  await send(expanded)
  await send(thinking)
  await send(reply)
  saved.push(thinking, reply)
  const expected = [saved[0], expanded, thinking, reply]
  for (let i = 0; i < 2; i++) {
    const refresh = page.waitForResponse(response => response.url().includes(`/${id}/chat/history?order=asc`))
    await page.clock.fastForward(10_000)
    expect(await (await refresh).finished()).toBeNull()
    await expectOrder(expected)
  }
  const native = page.locator('[data-native-event]')
  await expect(native).toHaveCount(1)
  await native.locator('summary').click()
  await expect(native.locator('pre')).toContainText('"method": "fixture-expanded"')
  await expect(native.locator('pre')).toContainText('null')
  await expect(native.locator('pre')).toContainText('原文')
  await expect(native.locator('pre')).toContainText('100000000000000000000')
  await page.getByRole('button', { name: '返回对话' }).click()
  await expect(page.locator('.sc-response')).toHaveText([/Expanded reply/])
  await expect(native).toHaveCount(0)

  await page.evaluate(id => {
    history.pushState(null, '', `?chat=issue&id=${id}`)
    window.dispatchEvent(new PopStateEvent('popstate'))
  }, other)
  await expectMessageIDs(page, other, 1, 1)
  await page.getByRole('button', { name: '查看事件流' }).click()
  await expectOrder(otherSaved)
  await expect(native).toHaveCount(0)
})

test('A late history response for the previous binding cannot write into the selected Session', async ({ page }) => {
  const release = Promise.withResolvers<void>()
  await mockIssueBinding(page, 'previous')
  await mockIssueBinding(page, 'selected')
  const selected = [message('selected', 1)]
  await mockSavedHistory(page, 'selected', selected)
  const send = await mockSessionStream(page, { lateHistory: '/previous/chat/history?' })
  await page.route(historyPath('previous'), async route => {
    await release.promise
    await route.fulfill({ json: { events: [message('previous', 1)], resumeAfter: 'old-checkpoint' } })
  })
  const previousRequest = page.waitForRequest(request => request.url().includes('/previous/chat/history?'))
  await page.goto('/console/?chat=issue&id=previous')
  await previousRequest

  await page.evaluate(() => {
    history.pushState(null, '', '?chat=issue&id=selected')
    window.dispatchEvent(new PopStateEvent('popstate'))
  })
  await expectMessageIDs(page, 'selected', 1, 1)
  const previousResponse = page.waitForResponse(response => response.url().includes('/previous/chat/history?'))
  release.resolve()
  expect(await (await previousResponse).finished()).toBeNull()
  selected.push(message('selected', 2))
  await send(message('selected', 2))
  await expectMessageIDs(page, 'selected', 1, 2)
  await expect(page.locator('[data-event-id="previous-1"]')).toHaveCount(0)
})

test('History retries failed pages from the last accepted checkpoint and stops on identity loss', async ({ page }) => {
  const id = 'history-errors'
  const calls: ReturnType<typeof historyParameters>[] = []
  await mockIssueBinding(page, id)
  const send = await mockSessionStream(page)
  await page.route(historyPath(id), route => {
    calls.push(historyParameters(route.request().url()))
    const index = calls.length
    if (index === 1 || index === 4) {
      return route.fulfill({ status: 503, json: { error: { message: `fixture failure ${index}` } } })
    }
    if (index === 2) return route.fulfill({ json: { events: [message(id, 1)], resumeAfter: 'checkpoint-1' } })
    if (index === 3) return route.fulfill({ json: { events: [message(id, 2)], next: 'checkpoint-2', resumeAfter: 'checkpoint-2' } })
    if (index === 5) return route.fulfill({ json: { events: [message(id, 3)] } })
    if (index === 6) return route.fulfill({ json: { events: [message(id, 3)], resumeAfter: 'checkpoint-3' } })
    return route.fulfill({ status: 409, json: { error: { message: 'fixture identity changed' } } })
  })
  const error = page.getByRole('alert')
  await page.goto(`/console/?chat=issue&id=${id}`)
  await expect(error).toContainText('fixture failure 1')
  await expect(page.locator('.sc-prompt')).toHaveCount(0)
  await send(message(id, 1))
  await expect(error).toContainText('fixture failure 4')
  await expectMessageIDs(page, id, 1, 2)
  await send(message(id, 3))
  await expect(error).toContainText('补读没有有效的游标')
  await expectMessageIDs(page, id, 1, 2)
  await send(message(id, 3))
  await expectMessageIDs(page, id, 1, 3)
  await send(message(id, 4))
  await expect(error).toContainText('fixture identity changed')
  await expect(page.locator('.sc-prompt')).toHaveCount(0)
  expect(calls).toEqual([
    ['desc', null], ['desc', null], ['asc', 'checkpoint-1'], ['asc', 'checkpoint-2'],
    ['asc', 'checkpoint-2'], ['asc', 'checkpoint-2'], ['asc', 'checkpoint-3'],
  ])
})

test('Session chat preserves Chinese emphasis at the streaming tail and settles interrupted chunks', async ({ page }) => {
  const id = 'markdown-tail'
  const saved = [message(id, 1)]
  await mockIssueBinding(page, id)
  await mockSavedHistory(page, id, saved)
  const send = await mockSessionStream(page)
  await page.goto('/console/?chat=issue&id=' + id)
  await expect(page.locator('.sc-prompt')).toBeVisible()
  const chunk = (number: number, messageId: string, text: string) => ({
    ...message(id, number), type: 'agent.message_chunk', payload: { messageId, content: [{ type: 'text', text }] },
  })
  const replies = page.locator('.sc-response')
  const first = replies.first().locator('.markdown-text')
  await send(chunk(2, 'first', '已完成**“核'))
  await send(chunk(3, 'first', '对”**工作。'))
  await expect(first.locator('strong')).toHaveText('“核对”')
  await expect(first).toHaveText('已完成“核对”工作。')
  const final = { ...chunk(4, 'first', '已完成**“核对”**工作。'), type: 'agent.message' }
  saved.push(final)
  await send(final)
  await expect(replies.first()).toHaveAttribute('data-event-ids', /markdown-tail-4/)
  await expect(first).toHaveText('已完成“核对”工作。')

  const text = '请**“核对”**以下~~旧项~~。'
  await send(chunk(5, 'second', text))
  const second = replies.nth(1)
  await expect(second.locator('del')).toHaveText('旧项')
  await expect(second.locator('.markdown-text')).toHaveText('请“核对”以下旧项。')
  await send(chunk(6, 'third', '**待'))
  await send(chunk(7, 'third', '确认'))
  const third = replies.nth(2)
  await expect(third.locator('strong')).toHaveText('待确认')
  await send({ ...message(id, 8), type: 'session.state_update',
    payload: { previousState: 'running', state: 'idle', stopReason: 'interrupted' } })
  await expect(page.getByText('已中断', { exact: true })).toBeVisible()
  await second.getByText('查看原文').click()
  await expect(second.locator('pre')).toHaveJSProperty('textContent', text)
  await second.getByText('查看原文').click()
  await expect(second.locator('.markdown-text')).toHaveText('请“核对”以下旧项。')
  await expect(third.locator('.markdown-text')).toHaveText('**待确认')
  await send({ ...message(id, 9), type: 'session.state_update', payload: { state: 'running' } })
  await send(chunk(10, 'next', '**新回复'))
  await expect(replies.last().locator('strong')).toHaveText('新回复')
  await expect(third.locator('.markdown-text')).toHaveText('**待确认')
  await send(chunk(11, 'next', '**\n\n请*「检查」*以下***“结果”***并~~“删除”~~旧项。\n'))
  await expect(replies.last().locator('.markdown-text p')).toHaveText(['新回复', '请「检查」以下“结果”并“删除”旧项。'])
  await expect(replies.last().locator('em')).toHaveText(['「检查」', '“结果”'])
  await expect(replies.last().locator('del')).toHaveText('“删除”')
  await send(chunk(12, 'mixed', '请**“核对”**结果。 *待确认'))
  await expect(replies.last().locator('em')).toHaveText('待确认')
  await expect(replies.last().locator('.markdown-text')).toHaveText('请“核对”结果。 待确认')
  await send({ ...message(id, 13), type: 'session.state_update', _meta: { codex: { sourceThreadId: 'child' } },
    payload: { state: 'idle', stopReason: 'interrupted' } })
  await expect(page.getByText('已中断', { exact: true })).toHaveCount(2)
  await expect(replies.last().locator('em')).toHaveText('待确认')
  await send({ ...message(id, 14), type: 'session.state_update', payload: { state: 'idle', stopReason: 'cancelled' } })
  await expect(replies.last().locator('.markdown-text')).toHaveText('请“核对”结果。 *待确认')
})

for (const role of ['issue', 'router']) {
  test(`Session ${role} streams CJK emphasis across a soft break within one paragraph`, async ({ page }) => {
    const id = 'soft-break-' + role
    const router = role === 'router'
    await page.route(`**/apis/core/v1/session-bindings/${id}?view=workspace`, route => route.fulfill({ json: {
      id, name: id, namespace: 'fixture', role, ownerId: id, ownerTitle: id,
      sessionId: id, generation: 1, state: 'ready', current: true,
    } }))
    if (router) {
      await page.route(`**/session-bindings/${id}/history?*`, route => route.fulfill({ json: { events: [], resumeAfter: '0' } }))
    } else await mockSavedHistory(page, id)
    const send = await mockSessionStream(page, { observeId: router ? id : undefined })
    await page.goto('/console/sessions?id=' + id)
    await expect.poll(() => streamCount(page)).toBeGreaterThan(0)
    const chunk = (number: number, text: string) => {
      const event = message(id, number)
      const type = 'agent.message_chunk'
      const messageId = 'reply'
      if (router) return sendFrame(page, { kind: 'preview', event: { id: event.eventId, sessionRef: event.sessionRef, at: event.time, type, messageId, text } })
      return send({ ...event, type, payload: { messageId, content: [{ type: 'text', text }] } })
    }
    const reply = page.locator('.sc-response .markdown-text')
    await chunk(1, '已完成**“核\n')
    await chunk(2, '对”**工作。')
    await expect(reply.locator('strong')).toHaveText('“核 对”')
    await expect(reply).toHaveText('已完成“核 对”工作。')
    await chunk(3, '\n \t\n进度：**待确认')
    await expect(reply.locator('p')).toHaveText(['已完成“核 对”工作。', '进度：待确认'])
    await expect(reply.locator('strong')).toHaveText(['“核 对”', '待确认'])
  })
}

test('Session Markdown links navigate in the current console tab and protect external links', async ({ page, context }) => {
  const id = 'markdown-links'
  const text = '[看板](/console/board) [外部](https://example.invalid/guide)'
  const saved = ['user.message', 'agent.message'].map((type, index) => ({
    ...message(id, index), type, payload: { messageId: String(index), content: [{ type: 'text', text }] },
  }))
  await page.route(`**/apis/core/v1/session-bindings/${id}?view=workspace`, route => route.fulfill({ json: {
    id, name: id, namespace: 'fixture', role: 'issue', ownerId: id, ownerTitle: id,
    sessionId: id, generation: 1, state: 'ready', current: true,
  } }))
  await mockSavedHistory(page, id, saved)
  await mockSessionStream(page)
  await page.goto('/console/sessions?id=' + id)
  for (const row of [page.locator('.sc-prompt'), page.locator('.sc-response')]) {
    const external = row.getByRole('link', { name: '外部' })
    await expect(external).toHaveAttribute('target', '_blank')
    await expect(external).toHaveAttribute('rel', /noopener/)
    await expect(external).toHaveAttribute('rel', /noreferrer/)
    await row.getByRole('link', { name: '看板' }).click()
    await expect(page).toHaveURL('/console/board')
    expect(context.pages()).toHaveLength(1)
    await page.goBack()
    await expect(page).toHaveURL('/console/sessions?id=' + id)
  }
})

test('Session chat renders Chinese GFM for both roles and settles incomplete streaming markup', async ({ page }) => {
  await page.setViewportSize({ width: 720, height: 480 })
  const id = 'chinese-markdown'
  const intro = '# 复测\n\n请**“核对”**以下~~旧项~~。\n\n- 列表\n- 历史\n\n```json\n{"ok":true}\n```\n\n'
  const table = '| 原阻塞项 | 复测结论 |\n|---|---|\n| `列表` | 复测中 |'
  const links = [
    '[说明](https://example.invalid/guide) [相对链接](/console/)',
    '[脚本](javascript:alert) [数据](data:text/html,unsafe) [本地](file:///tmp/example)',
    '![外部图片](https://markdown-image.invalid/test.png) <b>标签</b>',
  ].join('\n')
  const body = intro + table + '\n\n' + links + '\n\n**待确认'
  const event = (number: number, type: string, text: string) => ({
    ...message(id, number), type,
    payload: { messageId: type === 'user.message' ? 'question' : 'answer', content: [{ type: 'text', text }] },
  })
  const saved: ReturnType<typeof event>[] = []
  await mockIssueBinding(page, id)
  await mockSavedHistory(page, id, saved)
  const send = await mockSessionStream(page)
  const images = await trackMarkdownImages(page)
  await page.route(`**/session-bindings/${id}/chat`, route => {
    const { text, promptId } = route.request().postDataJSON()
    saved.push(event(1, 'user.message', text))
    return route.fulfill({ json: promptReceipt(promptId) })
  })
  await page.goto('/console/?chat=issue&id=' + id)
  const editor = page.getByRole('textbox', { name: '消息' })
  await editor.fill(body)
  const editorWidth = await editor.evaluate(node => node.clientWidth)
  await page.getByRole('button', { name: '发送' }).click()
  await expect(editor).toHaveValue('')
  await send(saved[0])
  const prompt = page.locator('.sc-prompt')
  const reply = page.locator('.sc-response')
  await expect(prompt.locator('strong')).toHaveText(['“核对”'])
  await expect(prompt.getByRole('columnheader')).toHaveText(['原阻塞项', '复测结论'])

  const header = body.indexOf('复测结论')
  const separator = body.indexOf('|---|') + 3
  await send(event(2, 'agent.message_chunk', body.slice(0, header)))
  await expect(reply.locator('strong')).toHaveText('“核对”')
  await send(event(3, 'agent.message_chunk', body.slice(header, separator)))
  await expect(reply).toContainText('复测结论')
  await expect(reply.getByRole('table')).toHaveCount(0)
  const rest = event(4, 'agent.message_chunk', body.slice(separator))
  await send(rest)
  await send(rest)
  await expect(reply.locator('strong')).toHaveText(['“核对”', '待确认'])
  for (const row of [prompt, reply]) {
    await expect(row.getByRole('heading', { name: '复测', level: 1 })).toBeVisible()
    await expect(row.getByRole('listitem')).toHaveText(['列表', '历史'])
    await expect(row.locator('pre code.language-json')).toHaveText('{"ok":true}')
    await expect(row.locator('del')).toHaveText('旧项')
    await expect(row.locator('td code')).toHaveText('列表')
    await expect(row.getByRole('cell')).toHaveText(['列表', '复测中'])
    await expect(row.locator('b, img, script')).toHaveCount(0)
    await expect(row.getByRole('link')).toHaveText(['说明', '相对链接'])
    await expect(row.getByRole('link', { name: '相对链接' })).toHaveAttribute('href', '/console/')
  }
  const viewport = page.locator('.sc-viewport')
  expect(await viewport.evaluate(node => node.scrollTop)).toBeGreaterThan(0)
  expect(await viewport.evaluate(node => node.scrollHeight - node.clientHeight - node.scrollTop)).toBeLessThan(2)
  await viewport.evaluate(node => {
    node.scrollTop = 0
    node.dispatchEvent(new Event('scroll'))
  })
  await prompt.locator('strong').evaluate(node => window.getSelection()!.selectAllChildren(node))
  const final = event(5, 'agent.message', body.replace('复测中', '通过'))
  saved.push(final)
  await send(final)
  await expect(reply.getByRole('cell')).toHaveText(['列表', '通过'])
  await expect(reply.locator('strong')).toHaveText(['“核对”'])
  await expect(reply).toContainText('**待确认')
  await expect(reply).toHaveCount(1)
  await expect(reply.getByRole('link')).toHaveCount(2)
  expect(await viewport.evaluate(node => node.scrollTop)).toBe(0)
  expect(await page.evaluate(() => window.getSelection()?.toString())).toBe('“核对”')
  expect(await editor.evaluate(node => node.clientWidth)).toBe(editorWidth)
  await page.reload()
  await expect(prompt.getByRole('cell')).toHaveText(['列表', '复测中'])
  await expect(reply.getByRole('cell')).toHaveText(['列表', '通过'])
  expect(images).toEqual([])
})

test('Session chat renders message bodies, assembles a split fence, and keeps originals and diagnostics', async ({ page }) => {
  const sessionId = 'markdown'
  const textBlock = (text: string) => ({ type: 'text', text })
  const sessionEvent = (number: number, type: string, itemId: string, payload: unknown) => ({
    ...message(sessionId, number), type, itemId, payload,
  })
  const prompt = sessionEvent(1, 'user.message', 'prompt', { messageId: 'prompt', content: [textBlock(markdownFixture)] })
  await page.route('**/apis/core/v1/issues/markdown', route => route.fulfill({
    json: { title: 'Markdown session', sessionBindingId: sessionId },
  }))
  await page.route('**/apis/core/v1/session-bindings/markdown', route => route.fulfill({
    json: { id: sessionId, name: sessionId, namespace: 'fixture', role: 'issue', ownerId: sessionId,
      sessionId, generation: 1, state: 'ready' },
  }))
  const committed = [prompt]
  await mockSavedHistory(page, sessionId, committed)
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
  await send(sessionEvent(2, 'agent.message_chunk', 'chunk-1', { messageId: 'reply', content: [textBlock(firstChunk)] }))
  const reply = page.locator('.sc-response').first()
  const rendered = reply.locator('.markdown-text').first()
  await expect(rendered.getByRole('heading', { name: 'Markdown fixture' })).toBeVisible()
  await expect(rendered.locator('pre code')).toHaveCount(0)
  await send(sessionEvent(3, 'agent.message_chunk', 'chunk-2', { messageId: 'different-reply', content: [textBlock('A separate message.')] }))
  const second = sessionEvent(4, 'agent.message_chunk', 'chunk-3', { messageId: 'reply', content: [textBlock(secondChunk)] })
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
  const completed = sessionEvent(5, 'agent.message', 'reply-item', { messageId: 'reply', content: [
    textBlock(final), image,
    { type: 'resource', resource: { uri: 'file:///fixture.txt', text: resourceText } },
  ] })
  committed.push(completed)
  await send(completed)
  await expect(source).toHaveJSProperty('textContent', final)
  await reply.getByText('查看原文', { exact: true }).click()
  await expectMarkdown(rendered, 'const value = 2\n')
  await expect(page.locator('.sc-response')).toHaveCount(2)
  await expect(reply.getByRole('img', { name: '消息图片' })).toHaveAttribute('src', /^data:image\/gif;base64,/)
  await reply.getByText('file:///fixture.txt', { exact: true }).click()
  await expect(reply.locator('details').filter({ hasText: 'file:///fixture.txt' }).locator('pre')).toHaveText(resourceText)

  const rawInput = { argument: '**literal tool input**' }
  const tool = sessionEvent(6, 'agent.tool_call', 'tool', { toolCallId: 'native-tool', title: 'Fixture tool', rawInput })
  committed.push(tool)
  await send(tool)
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
  await expect(chunks.first().locator('.sc-event-json pre')).toContainText('"itemId": "chunk-1"')
  expect(await page.evaluate(() => 'injected' in window)).toBe(false)
  expect(imageRequests).toEqual([])
})

for (const provider of ['codex', 'claude']) {
  test(`Transcript keeps ${provider} parent, child and unattributed replies separate`, async ({ page }) => {
    const id = `sources-${provider}`
    const source = (name: string) => provider === 'codex'
      ? { codex: { sourceThreadId: name } }
      : { claude: { agentId: name } }
    const root = source('root')
    const child = provider === 'codex'
      ? { codex: { sourceThreadId: 'child', parentThreadId: 'root' } }
      : source('child')
    await mockIssueBinding(page, id)
    await mockSavedHistory(page, id, [
      { ...message(id, 1), _meta: root },
      { ...message(id, 2), _meta: source('child') },
      { ...message(id, 3), type: 'agent.message', _meta: root },
      { ...message(id, 4), type: 'agent.message', _meta: provider === 'codex' ? { codex: { parentThreadId: 'root' } } : undefined },
      { ...message(id, 5), type: 'agent.message', _meta: child },
    ])
    await mockSessionStream(page)
    await page.goto(`/console/?chat=issue&id=${id}`)
    const turns = page.locator('.sc-turn')
    await expect(turns).toHaveCount(3)
    await expect(turns.nth(0).locator('.sc-prompt')).toContainText('message 1')
    await expect(turns.nth(0).locator('.sc-response')).toHaveText([/message 3/])
    await expect(turns.nth(1).locator('.sc-prompt')).toContainText('message 2')
    await expect(turns.nth(1).locator('.sc-response')).toHaveText([/message 5/])
    await expect(turns.nth(2).locator('.sc-prompt')).toHaveCount(0)
    await expect(turns.nth(2).locator('.sc-response')).toHaveText([/message 4/])
    await expect(turns.nth(0).locator('.sc-thread')).toHaveCount(0)
    await expect(turns.nth(2).locator('.sc-thread')).toHaveCount(0)
    if (provider === 'codex') {
      await expect(turns.nth(1).locator('.sc-thread')).toHaveText('子线程 root → child')
    }
  })
}

test('Canonical prompts keep interleaved root, child and unattributed replies in their own turns', async ({ page }) => {
  const id = 'dialogue-sources'
  const root = { codex: { sourceThreadId: 'root' } }
  const child = { codex: { sourceThreadId: 'child', parentThreadId: 'root' } }
  const prompt = (number: number, _meta?: typeof root) => {
    const event = message(id, number)
    return { ...event, type: 'dialogue.user', _meta, payload: {
      key: event.itemId, root: 'native', kind: 'unverified', source: 'external', content: event.payload.content,
    } }
  }
  const reply = (number: number, _meta?: typeof root) => ({ ...message(id, number), type: 'agent.message', _meta })
  await mockIssueBinding(page, id)
  await mockSavedHistory(page, id, [
    prompt(1, root), reply(2, root), prompt(3, root), prompt(4), prompt(5, child),
    reply(6, root), reply(7), reply(8, child),
  ])
  await mockSessionStream(page)
  await page.goto(`/console/?chat=issue&id=${id}`)
  const turns = page.locator('.sc-turn')
  await expect(turns).toHaveCount(4)
  for (const [index, [question, answer]] of [[1, 2], [3, 6], [4, 7], [5, 8]].entries()) {
    await expect(turns.nth(index).locator('.sc-prompt')).toContainText(`message ${question}`)
    await expect(turns.nth(index).locator('.sc-response')).toHaveText([new RegExp(`message ${answer}`)])
  }
  await expect(turns.nth(3).locator('.sc-thread')).toHaveText('子线程 root → child')
})

test('Repeated native IDs preserve each turn, child reply and tool result', async ({ page }) => {
  const id = 'repeated-ids'
  const reply = (number: number) => ({
    ...message(id, number), type: 'agent.message',
    payload: { ...message(id, number).payload, messageId: '42' },
  })
  const tool = (number: number) => {
    const call = { ...message(id, number), type: 'agent.tool_call', payload: { toolCallId: '42', title: `Read ${number}` } }
    return [call, { ...call, type: 'agent.tool_result', eventId: `result-${number}`,
      payload: { toolCallId: '42', content: [{ type: 'text', text: `Output ${number}` }] } }]
  }
  await mockIssueBinding(page, id)
  await mockSavedHistory(page, id, [
    message(id, 1), ...tool(2), reply(3), message(id, 4), ...tool(5), ...tool(6), reply(7), reply(8),
  ])
  await mockSessionStream(page)
  await page.goto(`/console/?chat=issue&id=${id}`)
  const turns = page.locator('.sc-turn')
  await expect(turns.first().locator('.sc-response')).toHaveText([/message 3/])
  await expect(turns.last().locator('.sc-response')).toHaveText([/message 7/, /message 8/])
  for (const [index, numbers] of [[2], [5, 6]].entries()) {
    const activity = turns.nth(index).locator('.sc-activity')
    await activity.locator(':scope > summary').click()
    await expect(activity.locator('.sc-step')).toHaveCount(numbers.length)
    for (const number of numbers) {
      const step = activity.locator('.sc-step').filter({ hasText: `Read ${number}` })
      await step.locator('summary').click()
      await expect(step.getByText(`Output ${number}`)).toBeVisible()
      await expect(step.getByText('42', { exact: true })).toBeVisible()
    }
  }
})

routingTest('A late observe notification replaces only the matching preview after history is visible', async ({ page, request }) => {
  const bindings = await request.get(`${routing}/apis/core/v1/session-bindings?view=workspace`)
  const { id, namespace, name } = (await bindings.json()).items.find((item: { role: string }) => item.role === 'router')
  await mockSessionStream(page, { observeId: id })
  const sessionRef = { namespace, name }
  const answer = { sessionRef, id: 'answer', itemId: 'item', messageId: '42', _meta: { codex: { sourceThreadId: 'T1' } }, type: 'agent.message', at: '2026-12-13T10:00:00.000Z' }
  const prompt = { sessionRef, id: 'prompt', itemId: 'input', _meta: { codex: { sourceThreadId: 'T2' } }, type: 'user.message', at: answer.at }
  const chunk = { ...answer, id: 'delta', itemId: 'chunk', type: 'agent.message_chunk', at: '2026-12-13T10:00:00.001Z', text: 'He' }
  let projected = false
  await page.route(`**/session-bindings/${id}/history?*`, route => route.fulfill({ json: {
    events: projected && !route.request().url().includes('cursor=1') ? [{ ...prompt, text: 'next' }, { ...answer, text: 'Hello' }] : [],
    resumeAfter: projected ? '1' : '0',
  } }))
  await page.goto(`${routing}/console/sessions?id=${encodeURIComponent(id)}`)
  await expect.poll(() => streamCount(page)).toBeGreaterThan(0)
  await sendFrame(page, { kind: 'preview', event: chunk })
  await sendFrame(page, { kind: 'preview', event: { ...chunk, id: 'other', itemId: 'other', _meta: { codex: { sourceThreadId: 'T2' } }, text: 'Other' } })
  const replies = page.locator('.sc-response')
  await expect(replies).toHaveText([/He/, /Other/])
  projected = true
  await sendFrame(page, { kind: 'history_changed', event: prompt })
  await expect(page.locator('.sc-prompt')).toContainText('next')
  const turns = page.locator('.sc-turn')
  const prompted = turns.filter({ has: page.locator('.sc-prompt') }).locator('.sc-response')
  const standalone = turns.filter({ hasNot: page.locator('.sc-prompt') }).locator('.sc-response')
  await expect(standalone).toHaveText([/Hello/, /He$/], { timeout: 15000 })
  await expect(prompted).toHaveText([/Other/])
  await sendFrame(page, { kind: 'history_changed', event: answer })
  await expect(standalone).toHaveText([/Hello/])
  await expect(prompted).toHaveText([/Other/])
})

test('A child reply completes across a parent input in interactive chat', async ({ page }) => {
  const id = 'interleaved-work'
  const saved = [message(id, 1)]
  await mockIssueBinding(page, id)
  await mockSavedHistory(page, id, saved)
  const send = await mockSessionStream(page)
  await page.goto(`/console/?chat=issue&id=${id}`)
  await expectMessageIDs(page, id, 1, 1)
  const answer = { ...message(id, 4), type: 'agent.message', _meta: { codex: { sourceThreadId: 'T2', parentThreadId: 'T1' } } }
  const prompt = { ...message(id, 3), _meta: { codex: { sourceThreadId: 'T1' } } }
  await send({ ...message(id, 2), type: 'agent.message_chunk', _meta: answer._meta,
    payload: { ...message(id, 2).payload, messageId: answer.payload.messageId } })
  const replies = page.locator('.sc-response')
  await expect(replies).toHaveText([/message 2/])
  await expect(page.locator('.sc-thread')).toHaveText('子线程 T1 → T2')
  saved.push(prompt, answer)
  await send(prompt)
  await expect(replies).toHaveText([/message 4/, /message 2/])
  await send(answer)
  await expect(replies).toHaveText([/message 4/])
  await expect(page.locator('.sc-thread')).toHaveText('子线程 T1 → T2')
})

for (const child of [true, false]) {
  const source = child ? { codex: { sourceThreadId: 'child', parentThreadId: 'root' } } : undefined
  const caseName = child ? 'child prompt' : 'new unattributed prompt'

  test(`Control chat correlates an unattributed reply across a ${caseName}`, async ({ page }) => {
    const id = 'unattributed-control'
    const saved = [message(id, 1)]
    await mockIssueBinding(page, id)
    await mockSavedHistory(page, id, saved)
    const send = await mockSessionStream(page)
    await page.goto(`/console/?chat=issue&id=${id}`)
    await expectMessageIDs(page, id, 1, 1)
    const reply = { ...message(id, 4), type: 'agent.message' }
    const question = message(id, 3)
    const prompt = { ...question, type: 'dialogue.user', _meta: source, payload: {
      key: question.itemId, root: 'native', kind: 'unverified', source: 'external', content: question.payload.content,
    } }
    const preview = { ...message(id, 2), type: 'agent.message_chunk',
      payload: { ...message(id, 2).payload, messageId: reply.payload.messageId } }
    const replies = page.locator('.sc-response')
    await send(preview)
    await expect(replies).toHaveText([/message 2/])
    saved.push(prompt, reply)
    await send(prompt)
    await send(reply)
    if (child) {
      await expect(replies).toHaveText([/message 4/])
      await expect(page.locator('.sc-turn').first().locator('.sc-response')).toContainText('message 4')
      await expect(page.locator('.sc-thread')).toHaveText('子线程 root → child')
    } else {
      await expect(replies).toHaveCount(2)
      await expect(replies.filter({ hasText: 'message 2' })).toHaveCount(1)
      await expect(replies.filter({ hasText: 'message 4' })).toHaveCount(1)
    }
  })

  routingTest(`Observer correlates an unattributed reply across a ${caseName}`, async ({ page, request }) => {
    const bindings = await request.get(`${routing}/apis/core/v1/session-bindings?view=workspace`)
    const { id, namespace, name } = (await bindings.json()).items.find((item: { role: string }) => item.role === 'router')
    await mockSessionStream(page, { observeId: id })
    const at = '2026-12-13T10:00:00.000Z'
    const sessionRef = { namespace, name }
    const first = { sessionRef, id: 'first', itemId: 'first', type: 'user.message', text: 'first prompt', at }
    const reply = { sessionRef, id: 'answer', itemId: 'answer', messageId: 'reply', type: 'agent.message', text: 'final answer', at }
    const prompt = { sessionRef, id: 'next', itemId: 'next', type: 'dialogue.user', text: 'next prompt', _meta: source, at }
    const preview = { ...reply, id: 'delta', itemId: 'delta', type: 'agent.message_chunk', text: 'partial answer' }
    const saved = [first]
    await page.route(`**/session-bindings/${id}/history?*`, route => route.fulfill({ json: {
      events: saved,
      resumeAfter: String(saved.length),
    } }))
    await page.goto(`${routing}/console/sessions?id=${encodeURIComponent(id)}`)
    await expect(page.locator('.sc-prompt')).toHaveText([/first prompt/])
    await expect.poll(() => streamCount(page)).toBeGreaterThan(0)
    await sendFrame(page, { kind: 'preview', event: preview })
    const replies = page.locator('.sc-response')
    await expect(replies).toHaveText([/partial answer/])
    saved.push(prompt)
    await sendFrame(page, { kind: 'history_changed', event: prompt })
    await expect(page.locator('.sc-prompt')).toHaveText([/first prompt/, /next prompt/])
    saved.push(reply)
    await sendFrame(page, { kind: 'history_changed', event: reply })
    if (child) {
      await expect(replies).toHaveText([/final answer/])
      await expect(page.locator('.sc-turn').first().locator('.sc-response')).toContainText('final answer')
      await expect(page.locator('.sc-thread')).toHaveText('子线程 root → child')
    } else {
      await expect(replies).toHaveCount(2)
      await expect(replies.filter({ hasText: 'partial answer' })).toHaveCount(1)
      await expect(replies.filter({ hasText: 'final answer' })).toHaveCount(1)
    }
  })
}

test('Control chat extends interleaved replies without changing the loaded turns', async ({ page }) => {
  const id = 'stream-tail'
  const root = { codex: { sourceThreadId: 'root' } }
  const child = { codex: { sourceThreadId: 'child', parentThreadId: 'root' } }
  const saved = [
    { ...message(id, 1), _meta: root },
    { ...message(id, 2), type: 'agent.message', _meta: root },
    { ...message(id, 3), _meta: root },
    { ...message(id, 4), _meta: child },
  ]
  const reply = (number: number, _meta: typeof root, text: string, type = 'agent.message_chunk') => ({
    ...message(id, number), _meta, type,
    payload: { messageId: 'shared-message', content: [{ type: 'text', text }] },
  })
  await mockIssueBinding(page, id)
  await mockSavedHistory(page, id, saved)
  const send = await mockSessionStream(page)
  await page.goto(`/console/?chat=issue&id=${id}`)
  const turns = page.locator('.sc-turn')
  await expect(turns).toHaveCount(3)
  const oldReply = turns.first().locator('.sc-response')
  await oldReply.getByRole('button', { name: '查看原文' }).click()
  const rootBody = turns.nth(1).locator('.sc-response .markdown-text')
  const childBody = turns.nth(2).locator('.sc-response .markdown-text')
  const first = reply(5, root, 'A')
  const second = reply(6, child, 'X')
  const third = reply(7, root, 'B')
  await send(first)
  await send(second)
  await send(third)
  await send(first)
  await expect(rootBody).toHaveText('AB')
  await expect(childBody).toHaveText('X')
  await expect(oldReply.locator('.markdown-source')).toHaveText(id + ' message 2')

  await page.getByRole('button', { name: '查看事件流' }).click()
  const rawChunks = page.locator('[data-event-type="agent.message_chunk"] .sc-text')
  await expect(rawChunks).toHaveText(['A', 'X', 'B'])
  await send(reply(8, child, 'Y'))
  await expect(rawChunks).toHaveText(['A', 'X', 'B', 'Y'])
  await page.getByRole('button', { name: '返回对话' }).click()
  await expect(childBody).toHaveText('XY')
  await send({ ...message(id, 9), type: 'session.state_update', payload: { state: 'running' } })
  await expect(page.getByRole('button', { name: '取消工作' })).toBeEnabled()
  await send(reply(10, root, 'C'))
  await expect(rootBody).toHaveText('ABC')
  await expect(childBody).toHaveText('XY')
  await send(reply(13, root, 'D'))
  await expect(rootBody).toHaveText('ABCD')
  await send(reply(14, child, 'Z'))
  await expect(childBody).toHaveText('XYZ')

  const finals = [reply(11, child, 'Final child', 'agent.message'), reply(12, root, 'Final root', 'agent.message')]
  saved.push(...finals)
  for (const final of finals) await send(final)
  await expect(rootBody).toHaveText('Final root')
  await expect(childBody).toHaveText('Final child')
  await expect(turns).toHaveCount(3)
  await expect(turns.locator('.sc-prompt')).toHaveText([/message 1/, /message 3/, /message 4/])
})

test('An older approval stays usable while a later reply grows', async ({ page }) => {
  const id = 'approval-during-reply'
  const root = { codex: { sourceThreadId: 'root' } }
  const child = { codex: { sourceThreadId: 'child', parentThreadId: 'root' } }
  const saved = [{ ...message(id, 1), _meta: root }]
  await mockIssueBinding(page, id)
  await mockSavedHistory(page, id, saved)
  const send = await mockSessionStream(page)
  const answers: unknown[] = []
  await page.route(`**/session-bindings/${id}/chat`, route => {
    answers.push(route.request().postDataJSON())
    return route.fulfill({ json: { interaction: 'older-approval' } })
  })
  await page.goto(`/console/?chat=issue&id=${id}`)
  await expectMessageIDs(page, id, 1, 1)
  await send({ ...message(id, 2), _meta: root, type: 'session.interaction_requested', payload: {
    interaction: 'older-approval', request: { kind: 'permission', title: 'Allow?', options: [
      { optionId: 'once', name: 'Allow once', kind: 'allow', scope: 'once' },
    ] },
  } })
  const approve = page.getByRole('button', { name: 'Allow once' })
  await expect(approve).toBeEnabled()
  const nextPrompt = { ...message(id, 3), _meta: child }
  saved.push(nextPrompt)
  await send(nextPrompt)
  const turns = page.locator('.sc-turn')
  await expect(turns).toHaveCount(2)
  const card = turns.first().locator('.sc-interaction')
  await expect(card).toContainText('Allow?')
  const originalButton = await approve.elementHandle()
  const body = turns.last().locator('.sc-response .markdown-text')
  for (const [offset, character] of [...'ABC'].entries()) {
    await send({ ...message(id, 4 + offset), _meta: child, type: 'agent.message_chunk', payload: {
      messageId: 'live-reply', content: [{ type: 'text', text: character }],
    } })
    await expect(body).toHaveText('ABC'.slice(0, offset + 1))
  }
  expect(await originalButton?.evaluate(button => button.isConnected)).toBe(true)
  await expect(card).toContainText('Allow?')
  await approve.click()
  await expect.poll(() => answers).toEqual([{
    action: 'answer', interaction: 'older-approval', answer: { outcome: 'selected', optionId: 'once' }, target: fixtureTarget(id),
  }])
  await expect(approve).toBeDisabled()
  await send({ ...message(id, 8), type: 'session.interaction_closed', payload: { interaction: 'older-approval', outcome: 'answered' } })
  await expect(card).toContainText('已回答')
  await expect(body).toHaveText('ABC')
})

test('Reused message ID shows progress before projection and follows the revised answer', async ({ page }) => {
  const id = 'pending-prompt'
  const reply = (number: number, text: string) => ({
    ...message(id, number), type: 'agent.message',
    payload: { messageId: '42', content: [{ type: 'text', text }] },
  })
  const saved = [message(id, 1), reply(2, 'Previous answer')]
  await mockIssueBinding(page, id)
  await mockSavedHistory(page, id, saved)
  const send = await mockSessionStream(page)
  await page.goto(`/console/?chat=issue&id=${id}`)
  const replies = page.locator('.sc-response')
  await expect(replies).toHaveText([/Previous answer/])
  const prompt = message(id, 3)
  await send(prompt)
  await send({ ...reply(4, 'New progress'), type: 'agent.message_chunk' })
  await expect(replies).toHaveText([/Previous answer/, /New progress/])
  const answer = reply(5, 'Next answer')
  saved.push(prompt, answer)
  await send(answer)
  await expect(replies).toHaveText([/Previous answer/, /Next answer/])
  await send({ ...reply(5, 'Revised answer'), eventId: 'revision' })
  await send(answer)
  await expect(replies).toHaveText([/Previous answer/, /Revised answer/])
  await expect(page.locator('.sc-turn').last().locator('.sc-response')).toHaveText(/Revised answer/)
})

test('Live tool revisions keep the original step open and approval answers use the interaction', async ({ page }) => {
  const id = 'tool-revisions'
  const toolCallId = 'native-read'
  const call = {
    ...message(id, 2), type: 'agent.tool_call',
    payload: { toolCallId, title: 'Read draft', rawInput: { path: 'obsolete' } },
  }
  const updated = { ...call, eventId: 'updated', payload: { toolCallId, title: 'Read file' } }
  const result = {
    ...call, eventId: 'result', type: 'agent.tool_result',
    payload: { toolCallId, status: 'completed', content: [{ type: 'text', text: 'Original result' }] },
  }
  await mockIssueBinding(page, id)
  await mockSavedHistory(page, id, [message(id, 1), call, result, message(id, 3)])
  const send = await mockSessionStream(page)
  const answers: unknown[] = []
  await page.route(`**/session-bindings/${id}/chat`, route => {
    answers.push(route.request().postDataJSON())
    return route.fulfill({ json: { interaction: 'approval-ref', evidence: { sent: true } } })
  })
  await page.goto(`/console/?chat=issue&id=${id}`)
  await page.locator('.sc-activity > summary').click()
  await page.getByText('Read draft', { exact: true }).click()
  const step = page.locator('.sc-step')
  await expect(step).toContainText('obsolete')
  await send(updated)
  await send(call)
  await send({ ...call, eventId: 'delta', type: 'agent.tool_call_chunk', itemId: 'chunk',
    payload: { toolCallId, content: [{ type: 'text', text: 'Read progress' }] } })
  await send({ ...result, eventId: 'updated-result', payload: { ...result.payload, content: [{ type: 'text', text: 'Final result' }] } })
  await send({ ...message(id, 4), type: 'session.interaction_requested', itemId: undefined, payload: {
    interaction: 'approval-ref', request: { kind: 'permission', title: 'Allow read?', toolCallId,
      options: [{ optionId: 'once', name: 'Allow once', kind: 'allow', scope: 'once' }] },
  } })
  await expect(step).toHaveCount(1)
  await expect(page.locator('.sc-turn').first().locator('.sc-step')).toContainText('Read file')
  await expect(step.getByText(toolCallId)).toBeVisible()
  await expect(step.getByText('Read progress')).toBeVisible()
  await expect(step.getByText('Final result')).toBeVisible()
  await expect(step).not.toContainText(/obsolete|Original result/)
  await expect(page.locator('.sc-interaction').getByText(toolCallId)).toBeVisible()
  await page.getByRole('button', { name: 'Allow once' }).click()
  await expect.poll(() => answers).toEqual([{
    action: 'answer', interaction: 'approval-ref', answer: { outcome: 'selected', optionId: 'once' }, target: fixtureTarget(id),
  }])
  await page.getByRole('button', { name: '查看事件流' }).click()
  const cards = page.locator('.sc-event-card')
  await expect(cards).toHaveCount(6)
  const borders = await cards.evaluateAll(rows => rows.map(row => {
    const style = getComputedStyle(row)
    return [style.borderTop, style.borderRight, style.borderBottom, style.borderLeft]
  }))
  for (const sides of borders) expect(new Set(sides).size, sides.join(', ')).toBe(1)
  await expect(page.locator('[data-event-type="agent.tool_call"]')).toHaveAttribute('data-event-id', 'updated')
})

test.describe('Session usage on touch screens', () => {
  test.use({ hasTouch: true, viewport: { width: 375, height: 760 } })
  test('high usage and the expanded panel leave Send available', async ({ page }, info) => {
    const id = 'mobile-meter'
    await mockIssueBinding(page, id)
    await mockSavedHistory(page, id, messages(id, 1, 15))
    const send = await mockSessionStream(page)
    let usedTokens = 108528
    await page.route('**/session-bindings/mobile-meter/usage?*', route => route.fulfill({ json: {
      ...fixtureTarget(id), contextUsage: { usedTokens, windowTokens: 258400 },
      tokenUsage: { totalTokens: 1086420, cacheReadTokens: 834560, cacheWriteTokens: 38720 },
    } }))
    await page.route('**/session-bindings/mobile-meter/chat', route => route.fulfill({ json: promptReceipt(route.request().postDataJSON().promptId) }))
    await page.goto('/console/?chat=issue&id=' + id)
    const control = page.getByRole('button', { name: /Session 用量/ })
    const panel = page.getByRole('group', { name: 'Session 用量' })
    await expect(control).toHaveAccessibleName(/42%/)
    await expect(control).toHaveText('')
    await expect(control).toHaveCSS('width', '44px')
    await expect(control).toHaveCSS('height', '44px')
    const ring = control.locator('svg')
    await expect(ring).toHaveCount(1)
    const color = await ring.evaluate(node => getComputedStyle(node).color)
    await page.screenshot({ path: info.outputPath('mobile-closed.png') })
    await control.tap()
    await expect(panel).toBeInViewport({ ratio: 1 })
    await expect(panel).toContainText('42%')
    await expect(panel.locator('.lucide-coins')).toHaveCount(0)
    await expect(panel).toContainText('1,086,420')
    await page.screenshot({ path: info.outputPath('mobile.png') })
    await page.getByRole('textbox', { name: '消息' }).tap()
    await expect(panel).toBeHidden()
    usedTokens = 239020
    await send(usage(id, 1, {}))
    await expect(control).toHaveAccessibleName(/92\.5%/)
    await expect(control).toHaveText('')
    await expect(ring).not.toHaveCSS('color', color)
    await page.getByRole('textbox', { name: '消息' }).fill('继续')
    await control.tap()
    await expect(panel).toBeInViewport({ ratio: 1 })
    await page.screenshot({ path: info.outputPath('mobile-high.png') })
    usedTokens = 284240
    await send(usage(id, 2, {}))
    await expect(panel).toContainText('110%')
    await expect.poll(() => panel.locator('.sc-usage-track').evaluate(node => node.scrollWidth <= node.clientWidth)).toBeTruthy()
    const submit = page.getByRole('button', { name: '发送' })
    await expect(submit).toBeInViewport({ ratio: 1 })
    await expect(submit).toHaveCSS('width', '44px')
    await expect(submit).toHaveCSS('height', '44px')
    const sent = page.waitForRequest(request => request.url().endsWith('/mobile-meter/chat') && request.method() === 'POST')
    await submit.tap()
    await sent
    await expect(panel).toBeHidden()
  })
})

test('Session usage control follows verified snapshots across refreshes and reconnects', async ({ page }, info) => {
  const id = 'meter'
  await page.clock.install()
  await mockIssueBinding(page, id)
  await mockSavedHistory(page, id, messages(id, 1, 30))
  const send = await mockSessionStream(page)
  let reads = 0
  let values: Record<string, unknown> = {
    contextUsage: { usedTokens: 32768, windowTokens: 131072 },
    tokenUsage: { totalTokens: 40681, cacheReadTokens: 8704 },
  }
  await page.route('**/session-bindings/meter/usage?*', route => {
    reads++
    return route.fulfill({ json: { ...fixtureTarget(id), ...values } })
  })
  await page.goto('/console/?chat=issue&id=meter')
  const control = page.getByRole('button', { name: /Session 用量/ })
  const bar = page.getByRole('group', { name: 'Session 用量' })
  await expect(control).toHaveAccessibleName(/25%/)
  await expect(control).toHaveText('')
  await expect(control.locator('svg')).toHaveCount(1)
  await expect(control).toHaveAccessibleDescription(/32,768.*131,072.*40,681.*8,704.*缓存写.*估算/)
  await expect(bar).toBeHidden()
  await expect(page.getByText('32,768', { exact: false })).toBeHidden()
  await page.screenshot({ path: info.outputPath('desktop.png') })
  await control.locator('svg').hover()
  await expect(bar).toContainText('32,768 / 131,072')
  await expect(bar).toContainText('25%')
  await expect(bar).toContainText('40,681')
  await expect(bar).toContainText('8,704')
  await expect(bar).toContainText('—')
  const input = page.getByRole('textbox', { name: '消息' })
  const box = (await control.boundingBox())!
  const field = (await input.boundingBox())!
  await page.clock.pauseAt(await page.evaluate(() => new Date(Date.now() + 1000).toISOString()))
  await page.mouse.move(box.x + 15, field.y + field.height / 2)
  await page.clock.fastForward(500)
  await expect(bar).toBeVisible()
  await bar.hover()
  await page.clock.fastForward(500)
  await expect(bar).toBeVisible()
  await page.clock.resume()
  await page.screenshot({ path: info.outputPath('desktop-focus.png') })
  await page.mouse.move(10, 10)
  await expect(bar).toBeHidden()
  await control.hover({ position: { x: 3, y: 3 } })
  await expect(bar).toBeVisible()
  await page.mouse.click(box.x + 15, field.y + field.height / 2)
  await expect(input).toBeFocused()
  await expect(bar).toBeHidden()
  await control.hover()
  await page.keyboard.press('Escape')
  await expect(bar).toBeHidden()
  await page.mouse.move(10, 10)
  await page.getByRole('textbox', { name: '消息' }).focus()
  await page.keyboard.press('Tab')
  await expect(control).toBeFocused()
  await expect(bar).toBeVisible()
  await control.press('Escape')
  await expect(bar).toBeHidden()
  await page.setViewportSize({ width: 375, height: 760 })
  await expect(page.getByRole('textbox', { name: '消息' })).toBeInViewport()
  await expect.poll(() => page.locator('.sc-viewport').evaluate(node => node.scrollHeight > node.clientHeight)).toBeTruthy()
  await page.getByRole('button', { name: '查看事件流' }).click()
  await expect(control).toBeInViewport()
  expect(reads).toBe(1)
  await send(usage(id, 1, { turn: { totalTokens: 99 } }))
  await expect.poll(() => reads).toBe(2)
  values = { contextUsage: { usedTokens: 0 }, tokenUsage: { totalTokens: 4587, cacheReadTokens: 1536, cacheWriteTokens: 0 } }
  await page.clock.fastForward(10_000)
  await control.hover()
  await expect(bar).toContainText('0 tokens')
  await expect(bar).not.toContainText('%')
  await expect(bar).toContainText('4,587')
  await expect(bar).toContainText('1,536')
  await expect(bar).toContainText(/缓存写\s*0/)
  await disconnectStream(page)
  await expect(bar).toContainText('上次记录')
  await page.keyboard.press('Escape')
  await expect(bar).toBeHidden()
  values = { contextUsage: null, tokenUsage: { totalTokens: 0 } }
  await page.getByRole('button', { name: '重新连接' }).click()
  await control.hover()
  await expect(bar).toContainText(/上下文\s*未知/)
  await expect(bar).toContainText(/累计 tokens\s*0/)
  await expect(bar).not.toContainText('上次记录')
  await page.reload()
  await control.hover()
  await expect(bar).toContainText(/上下文\s*未知/)
  await expect(bar).toContainText(/累计 tokens\s*0/)
  await expect.poll(() => streamCount(page)).toBe(1)
  values = { bindingGeneration: 2 }
  await send(usage(id, 2, {}))
  await expect(bar).toContainText('用量读取失败')
  await expect(bar).not.toContainText('累计')
  values = { contextUsage: null }
  await page.reload()
  await control.hover()
  await expect(bar).toContainText(/上下文\s*未知/)
  await expect(bar).toContainText(/累计 tokens\s*未上报/)
  values = {}
  await page.clock.fastForward(10_000)
  await expect(bar).toContainText(/上下文\s*未上报/)
  await page.reload()
  await control.hover()
  await expect(bar).toContainText(/上下文\s*未上报/)
})

for (const retryable of [true, false]) {
  test(`Session usage handles Core 503 with retryable=${retryable}`, async ({ page }) => {
    const id = 'meter-error'
    await mockIssueBinding(page, id)
    await mockSavedHistory(page, id)
    const send = await mockSessionStream(page)
    let failed = false
    await page.route('**/session-bindings/meter-error/usage?*', route => failed
      ? route.fulfill({ status: 503, json: { error: {
        code: 'unavailable', retryable, message: retryable ? 'massd observation unavailable' : 'Session identity mismatch',
      } } })
      : route.fulfill({ json: {
        ...fixtureTarget(id), contextUsage: { usedTokens: 553 }, tokenUsage: { totalTokens: 1054 },
      } }))
    await page.goto('/console/?chat=issue&id=' + id)
    await page.getByRole('button', { name: /Session 用量/ }).hover()
    const bar = page.getByRole('group', { name: 'Session 用量' })
    await expect(bar).toContainText('1,054')
    await expect.poll(() => streamCount(page)).toBe(1)
    failed = true
    await send(usage(id, 1, {}))
    if (retryable) {
      await expect(bar).toContainText('上次记录 · 同步失败')
      await expect(bar).toContainText('553 tokens')
      await expect(bar).toContainText('1,054')
    } else {
      await expect(bar).toContainText('用量读取失败')
      await expect(bar).not.toContainText('553')
      await expect(bar).not.toContainText('1,054')
    }
    failed = false
    await bar.getByRole('button', { name: '重试' }).click()
    await expect(bar).not.toContainText('失败')
    await expect(bar).toContainText('1,054')
  })
}

test('Router usage labels saved values until work and a fresh read are confirmed', async ({ page }) => {
  const id = 'router-usage'
  await page.route(`**/apis/core/v1/session-bindings/${id}?view=workspace`, route => route.fulfill({ json: {
    id, name: id, namespace: 'fixture', role: 'router', ownerId: id, ownerTitle: id,
    sessionId: id, generation: 1, state: 'ready', current: true,
  } }))
  let historyReads = 0
  await page.route(`**/session-bindings/${id}/history?*`, route => {
    historyReads++
    return route.fulfill({ json: { events: [], resumeAfter: '0' } })
  })
  let reads = 0
  let releaseRead = () => {}
  const blockedRead = new Promise<void>(resolve => { releaseRead = resolve })
  await page.route(`**/session-bindings/${id}/usage?*`, async route => {
    const first = ++reads === 1
    if (!first) await blockedRead
    await route.fulfill({ json: { ...fixtureTarget(id), tokenUsage: { totalTokens: first ? 4321 : 5678 } } })
  })
  await mockSessionStream(page, { observeId: id, manual: true })
  await page.goto(`/console/sessions?id=${id}`)
  await expect.poll(() => streamCount(page)).toBe(1)
  await sendFrame(page, { kind: 'connected' })
  await expect.poll(() => historyReads).toBeGreaterThan(0)
  const control = page.getByRole('button', { name: /Session 用量/ })
  const panel = page.getByRole('group', { name: 'Session 用量' })
  await control.hover()
  await expect(panel).toContainText('4,321')
  await expect(panel).toContainText('上次记录')
  let seq = 0
  const state = (text: string) => sendFrame(page, { kind: 'preview', event: {
    sessionRef: { namespace: 'fixture', name: id },
    id: `state-${++seq}`, at: new Date(Date.now() + seq).toISOString(), type: 'session.state_update', text,
  } })
  await state('idle')
  await expect(panel).toContainText('最近记录')
  for (const unavailable of ['', 'offline', 'closing']) {
    await state(unavailable)
    await expect(panel).toContainText('上次记录')
    await state('requires_action')
    await expect(panel).not.toContainText('上次记录')
  }
  await disconnectStream(page)
  await expect(panel).toContainText('上次记录')
  await page.getByRole('button', { name: '重新连接' }).click()
  await expect.poll(() => streamCount(page)).toBe(2)
  await sendFrame(page, { kind: 'connected' })
  await state('running')
  await sendFrame(page, { kind: 'preview', event: {
    sessionRef: { namespace: 'fixture', name: id },
    id: 'reconnected-preview', at: new Date().toISOString(), type: 'agent.message_chunk',
    messageId: 'reconnected', text: 'Reconnected Router response',
  } })
  await expect(page.getByText('Reconnected Router response')).toBeVisible()
  await expect.poll(() => reads).toBeGreaterThan(1)
  await control.hover()
  await expect(panel).toContainText('4,321')
  await expect(panel).toContainText('上次记录')
  releaseRead()
  await expect(panel).toContainText('5,678')
  await expect(panel).toContainText('最近记录')
})

test('Session usage merges pending notifications and ignores older transcript pages', async ({ page }) => {
  const id = 'pending-meter'
  await mockIssueBinding(page, id)
  const send = await mockSessionStream(page)
  await page.route(historyPath(id), route => {
    const [order, cursor] = historyParameters(route.request().url())
    return route.fulfill({ json: order === 'asc' ? { events: [] } : cursor
      ? { events: [message(id, 1)] } : { events: [message(id, 2)], next: 'older', resumeAfter: '2' } })
  })
  let reads = 0
  let release!: () => void
  const slow = new Promise<void>(resolve => { release = resolve })
  await page.route('**/session-bindings/*/usage?*', async route => {
    const count = ++reads
    if (count === 1) await slow
    await route.fulfill({ json: { ...fixtureTarget(id), tokenUsage: { totalTokens: count } } })
  })
  await page.goto('/console/?chat=issue&id=' + id)
  await expect.poll(() => reads).toBe(1)
  await page.getByRole('button', { name: '查看事件流' }).click()
  for (const number of [1, 2, 3]) await send(usage(id, number, { turn: { totalTokens: 42 } }))
  await expect(page.locator('[data-event-type="session.usage_update"]')).toHaveCount(3)
  expect(reads).toBe(1)
  release()
  const control = page.getByRole('button', { name: /Session 用量/ })
  await control.hover()
  const bar = page.getByRole('group', { name: 'Session 用量' })
  await expect(bar).toContainText(/累计 tokens\s*2/)
  await page.getByRole('button', { name: '加载更早记录' }).click()
  await expect(page.getByRole('button', { name: '加载更早记录' })).toHaveCount(0)
  expect(reads).toBe(2)
  await control.hover()
  await page.context().setOffline(true)
  await expect(bar).toContainText('上次记录')
  await page.context().setOffline(false)
  await expect(bar).toContainText(/累计 tokens\s*3/)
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
      sessionId: 'usage', generation: 1, state: 'ready',
    },
  }))
  const send = await mockSessionStream(page)
  await mockSavedHistory(page, 'usage')

  await page.goto('/console/?chat=issue&id=usage')
  await expect.poll(() => streamCount(page)).toBe(1)
  for (const event of events) await send(event)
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

test('Observe refreshes in-place revisions in the earliest loaded page across three pages and continues asc catch-up', async ({ page }) => {
  const id = 'observe-revisions'
  const pageSize = 10
  const item = (n: number, version = 'v1') => ({
    sessionRef: { namespace: 'fixture', name: id },
    id: `${id}-${n}-${version}`,
    at: '2026-12-13T10:00:00.000Z',
    type: 'user.message',
    itemId: `item-${n}`,
    messageId: `msg-${n}`,
    text: `${id} message ${n} ${version}`,
  })
  const committed = Array.from({ length: 40 }, (_, i) => item(i + 1))
  const calls: ReturnType<typeof historyParameters>[] = []

  await page.route('**/apis/core/v1/session-bindings?view=workspace*', route => route.fulfill({
    json: { items: [{
      id, name: id, namespace: 'fixture', role: 'router', ownerId: id, ownerTitle: 'Observe Router',
      sessionId: id, generation: 1, state: 'ready', current: true, activityAt: '2026-12-13T10:00:00Z',
    }] },
  }))
  await page.route('**/apis/core/v1/session-avatar-statuses?*', route => route.fulfill({ json: [] }))
  await page.route(`**/apis/core/v1/session-bindings/${id}?view=workspace*`, route => route.fulfill({
    json: {
      id, name: id, namespace: 'fixture', role: 'router', ownerId: id, ownerTitle: 'Observe Router',
      sessionId: id, generation: 1, state: 'ready', current: true, activityAt: '2026-12-13T10:00:00Z',
    },
  }))
  await page.route(`**/apis/core/v1/session-bindings/${id}/history?*`, route => {
    const [order, cursor] = historyParameters(route.request().url())
    calls.push([order, cursor])
    if (order === 'desc') {
      const end = cursor ? Number(cursor.split('-').at(-1)) - 1 : committed.length
      const start = Math.max(0, end - pageSize)
      return route.fulfill({ json: {
        events: committed.slice(start, end).reverse(),
        nextCursor: start > 0 ? `older-${start + 1}` : '',
        syncedEventId: committed.at(-1)?.id ?? null,
        observedAt: '2026-12-13T10:00:00Z',
        ...(cursor ? {} : { resumeAfter: `checkpoint-${committed.length}` }),
      } })
    }
    const position = Number(cursor?.split('-').at(-1))
    const end = Math.min(position + pageSize, committed.length)
    return route.fulfill({ json: {
      events: committed.slice(position, end),
      nextCursor: end < committed.length ? `checkpoint-${end}` : '',
      syncedEventId: committed.at(-1)?.id ?? null,
      observedAt: '2026-12-13T10:00:00Z',
      resumeAfter: `checkpoint-${end}`,
    } })
  })

  await mockSessionStream(page, { observeId: id })
  await page.goto(`/console/sessions?id=${encodeURIComponent(id)}`)
  await expect.poll(() => streamCount(page)).toBe(1)
  const promptIds = () => page.locator('.sc-prompt[data-event-id]').evaluateAll(rows =>
    rows.map(row => ({ id: row.getAttribute('data-event-id'), text: row.textContent })))
  await expect.poll(async () => (await promptIds()).length).toBe(10)

  const more = page.getByRole('button', { name: '加载更早记录' })
  await more.click()
  await expect.poll(async () => (await promptIds()).length).toBe(20)
  await more.click()
  await expect.poll(async () => (await promptIds()).length).toBe(30)
  // Now 3 pages (11..40) are loaded, and page 1 (1..10) remains unloaded.
  expect((await promptIds())[0].id).toBe(`${id}-11-v1`)
  expect((await promptIds())[29].id).toBe(`${id}-40-v1`)

  // Revise item 12 (in the earliest loaded page 11..20) and append item 41
  committed[11] = item(12, 'v2')
  const appended = item(41, 'v1')
  committed.push(appended)
  await sendFrame(page, {
    kind: 'history_changed',
    event: { ...committed[11], text: undefined },
  })
  await sendFrame(page, {
    kind: 'history_changed',
    event: { ...appended, text: undefined },
  })

  await expect.poll(async () => (await promptIds())[1]?.id).toBe(`${id}-12-v2`)
  await expect.poll(async () => (await promptIds()).length).toBe(31)
  const afterObserve = await promptIds()
  expect(afterObserve.map(row => row.id)).toEqual([
    ...Array.from({ length: 30 }, (_, i) => `${id}-${i + 11}-${i + 11 === 12 ? 'v2' : 'v1'}`),
    `${id}-41-v1`,
  ])
  expect(afterObserve[1].text).toContain(`${id} message 12 v2`)
  expect(calls.some(([order, cursor]) => order === 'asc' && cursor === 'checkpoint-40')).toBe(true)

  // Loading the remaining older page (1..10) still works continuously without gaps
  await more.click()
  await expect.poll(async () => (await promptIds()).length).toBe(41)
  await expect(more).toHaveCount(0)
  const allRows = await promptIds()
  expect(allRows.map(row => row.id)).toEqual(
    Array.from({ length: 41 }, (_, i) => `${id}-${i + 1}-${i + 1 === 12 ? 'v2' : 'v1'}`),
  )
})

test('Reconnect refreshes earliest loaded page revisions across three pages, drains multiple new asc pages, and retries failed refresh', async ({ page }) => {
  const id = 'reconnect-revisions'
  const pageSize = 10
  const versioned = (n: number, version = 'v1') => ({
    ...message(id, n),
    eventId: `${id}-${n}-${version}`,
    payload: { messageId: `msg-${n}`, content: [{ type: 'text', text: `${id} message ${n} ${version}` }] },
  })
  const committed = Array.from({ length: 40 }, (_, i) => versioned(i + 1))
  const calls: ReturnType<typeof historyParameters>[] = []
  let failDescOnce = true

  await page.clock.install({ time: new Date('2026-12-13T10:00:00Z') })
  await mockIssueBinding(page, id)
  await mockSessionStream(page)
  await page.route(historyPath(id), route => {
    const [order, cursor] = historyParameters(route.request().url())
    calls.push([order, cursor])
    if (order === 'desc') {
      if (cursor === 'older-46' && failDescOnce) {
        failDescOnce = false
        return route.fulfill({ status: 503, json: { error: { message: 'temporary refresh failure' } } })
      }
      const end = cursor ? Number(cursor.split('-').at(-1)) - 1 : committed.length
      const start = Math.max(0, end - pageSize)
      return route.fulfill({ json: {
        events: committed.slice(start, end).reverse(),
        next: start > 0 ? `older-${start + 1}` : undefined,
        ...(cursor ? {} : { resumeAfter: `checkpoint-${committed.length}` }),
      } })
    }
    const position = Number(cursor?.split('-').at(-1))
    const end = Math.min(position + pageSize, committed.length)
    return route.fulfill({ json: {
      events: committed.slice(position, end),
      next: end < committed.length ? `checkpoint-${end}` : undefined,
      resumeAfter: `checkpoint-${end}`,
    } })
  })

  await page.goto(`/console/?chat=issue&id=${id}`)
  const promptIds = () => page.locator('.sc-prompt[data-event-id]').evaluateAll(rows =>
    rows.map(row => ({ id: row.getAttribute('data-event-id'), text: row.textContent })))
  await expect.poll(async () => (await promptIds()).length).toBe(10)

  const more = page.getByRole('button', { name: '加载更早记录' })
  await more.click()
  await expect.poll(async () => (await promptIds()).length).toBe(20)
  await more.click()
  await expect.poll(async () => (await promptIds()).length).toBe(30)
  // 3 pages loaded (11..40), page 1 (1..10) unloaded

  await disconnectStream(page)
  committed[11] = versioned(12, 'v2')
  for (let n = 41; n <= 55; n++) committed.push(versioned(n))

  await page.getByRole('button', { name: '重新连接' }).click()
  await expect.poll(() => streamCount(page)).toBe(2)
  // asc catch-up drains >1 page (41..50, 51..55), then desc refresh hits temporary 503 on older-46
  await expect.poll(async () => (await promptIds()).length).toBe(45)
  await expect(page.getByRole('alert')).toContainText('temporary refresh failure')
  // Item 12 is still v1 before retry
  expect((await promptIds())[1].id).toBe(`${id}-12-v1`)

  // Poll retry recovers desc refresh from checkpoint-55 and updates item 12 in place
  await page.clock.fastForward(10_000)
  await expect.poll(async () => (await promptIds())[1]?.id).toBe(`${id}-12-v2`)
  await expect(page.getByRole('alert')).toHaveCount(0)

  const afterReconnect = await promptIds()
  expect(afterReconnect.map(row => row.id)).toEqual(
    Array.from({ length: 45 }, (_, i) => `${id}-${i + 11}-${i + 11 === 12 ? 'v2' : 'v1'}`),
  )
  expect(afterReconnect[1].text).toContain(`${id} message 12 v2`)
  // Verify old checkpoint was kept to drain >1 new page in asc order
  expect(calls).toContainEqual(['asc', 'checkpoint-40'])
  expect(calls).toContainEqual(['asc', 'checkpoint-50'])

  // Loading older page 1 (1..10) remains continuous with no gaps or duplicates
  await more.click()
  await expect.poll(async () => (await promptIds()).length).toBe(55)
  await expect(more).toHaveCount(0)
  const finalRows = await promptIds()
  expect(finalRows.map(row => row.id)).toEqual(
    Array.from({ length: 55 }, (_, i) => `${id}-${i + 1}-${i + 1 === 12 ? 'v2' : 'v1'}`),
  )
})

for (const mode of ['enabled', 'disabled'] as const) {
  nativeChatTest(`Native chat is lossless and live-only when ${mode}`, async ({ page, request, fixtureEndpoints }) => {
    const audit = fixtureEndpoint(fixtureEndpoints, 'native-chat')
    const { endpoint, issueId, issueBindingId, ticketId, ticketBindingId } =
      await (await request.get(`${audit}/native-chat`)).json()
    const enabled = mode === 'enabled'
    const binding = enabled ? issueBindingId : ticketBindingId
    const path = `${endpoint}/apis/core/v1/session-bindings/${binding}/chat`
    await page.clock.install()
    await page.goto(`${endpoint}/console/?chat=${enabled ? 'issue' : 'ticket'}&id=${enabled ? issueId : ticketId}`)
    await page.getByRole('textbox', { name: '消息' }).fill('Check live connection')
    await expect(page.getByRole('button', { name: '发送' })).toBeEnabled()

    const response = await fetch(`${path}/live`, { signal: AbortSignal.timeout(15_000) })
    expect(response.ok).toBeTruthy()
    const reader = response.body!.pipeThrough(new TextDecoderStream()).getReader()
    let wire = ''
    try {
      expect((await request.post(`${audit}/native-chat/${mode}`)).status()).toBe(204)
      while (!wire.includes('"type":"session.state_update"')) {
        const next = await reader.read()
        expect(next.done).toBe(false)
        wire += next.value
      }
    } finally {
      await reader.cancel()
    }
    const frames = wire.trim().split('\n').map(line => JSON.parse(line))
    const events = frames.filter(frame => frame.kind === 'event').map(frame => frame.event)
    expect(events.map(event => event.type)).toEqual(enabled
      ? ['session.native_event', 'agent.message', 'session.interaction_requested', 'session.state_update']
      : ['agent.message', 'session.interaction_requested', 'session.state_update'])
    if (enabled) {
      expect(events[0].payload).toEqual({ reason: 'unsupported' })
      expect(events[0].native.agentType).toBe('codex')
      expect(wire).toContain('"counter":900719925474099312345')
      expect(events[0].native.raw.future).toEqual([null, { trigger: '[redacted]', role: '[redacted]' }, '原文😀'])
      expect(wire).toContain('"sequence":9223372036854775807')
    } else {
      expect(events.every(event => !Object.hasOwn(event, 'native'))).toBe(true)
    }

    const { native: _liveOnly, ...business } = events.find(event => event.type === 'agent.message')
    await expect.poll(async () => {
      const history = await (await request.get(`${path}/history?order=desc`)).json()
      expect(history.events.every((event: { type: string }) =>
        event.type !== 'session.native_event' && !Object.hasOwn(event, 'native'))).toBe(true)
      return history.events.filter((event: { eventId: string }) => event.eventId === business.eventId)
    }).toEqual([business])
    // A live delivery can precede its durable projection. Advance the normal
    // history poll once the API confirms the append is readable.
    await page.clock.fastForward(10_000)

    const reply = page.locator('.sc-response').getByText('Native fixture reply', { exact: true })
    await expect(reply).toHaveCount(1)
    await expect(page.getByRole('button', { name: 'Approve native fixture' })).toBeEnabled()
    await expect(page.getByLabel('对话记录').getByText('等待交互', { exact: true })).toBeVisible()
    await expect(page.getByText('fixture-native-extension', { exact: false })).toHaveCount(0)
    await page.getByRole('button', { name: '查看事件流' }).click()
    const native = page.locator('[data-native-event]')
    await expect(native).toHaveCount(enabled ? 2 : 0)
    if (enabled) {
      await expect(native.first().locator('summary')).toContainText('codex · fixture-native-extension · unsupported')
      await expect(native.last().locator('summary')).toContainText('codex · text / completed')
      await native.first().locator('summary').click()
      await expect(native.first().locator('pre')).toContainText('"counter": 900719925474099312345')
      await expect(native.first().locator('pre')).toContainText('null')
      expect(JSON.parse(await native.first().locator('pre').innerText()).future).toEqual(events[0].native.raw.future)
      await native.last().locator('summary').click()
      await expect(native.last().locator('pre')).toContainText('"sequence": 9223372036854775807')
    }
    await expect(page.locator('[data-event-type="session.state_update"]')).toBeVisible()

    await page.reload()
    await expect(reply).toHaveCount(1)
    await page.getByRole('button', { name: '查看事件流' }).click()
    await expect(native).toHaveCount(0)
  })
}
