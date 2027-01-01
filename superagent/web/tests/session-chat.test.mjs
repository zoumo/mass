import assert from 'node:assert/strict'
import { registerHooks } from 'node:module'
import test from 'node:test'
import { queryObjects } from 'node:v8'
import { conversationRows, liveSession, mergeEvents, recordKey, SessionHistory } from '../src/observe/session-chat/protocol.ts'

const transcriptURL = new URL('../src/observe/session-chat/transcript.ts', import.meta.url)
const transcriptImports = registerHooks({
  resolve(specifier, context, nextResolve) {
    return nextResolve(context.parentURL === transcriptURL.href && specifier === './protocol' ? './protocol.ts' : specifier, context)
  },
})
const { transcript, appendReplyChunks, renderReplyChunks } = await import(transcriptURL.href)
transcriptImports.deregister()

const sessionRef = { namespace: 'demo', name: 'permanent-chat' }
const previousAgent = { runtimeName: 'codex-runtime', sessionId: 'previous-native-thread' }
const currentAgent = { runtimeName: 'codex-runtime', sessionId: 'current-native-thread' }
const observation = { sessionRef, time: '2026-12-13T09:00:00Z' }
const message = {
  ...observation, eventId: 'a1', itemId: 'item', type: 'agent.message',
  payload: { messageId: 'reply', content: [{ type: 'text', text: 'original' }] },
}
const original = { ...message, agent: previousAgent }
const revision = { ...original, eventId: 'a2', payload: { messageId: 'reply', content: [] } }
const following = { ...original, eventId: 'b', itemId: 'other', payload: { messageId: 'other' } }

for (const boundary of ['pure', 'running', 'stopped']) {
  test(`Only the receiving turn gets a new element as its reply grows (${boundary})`, () => {
    const history = Array.from({ length: 1000 }, (_, index) => ({
      ...original, eventId: `history-${index}`, itemId: `item-${index}`,
      type: index % 2 ? 'agent.message' : 'user.message',
      payload: { messageId: `msg-${index}` },
    }))
    history.splice(2, 0, { ...following, type: 'session.interaction_requested', payload: { interaction: 'older-approval' } })
    const chunk = number => ({
      ...original, type: 'agent.message_chunk', eventId: `chunk-${number}`, itemId: `chunk-${number}`,
      payload: { messageId: 'live-reply', content: [{ type: 'text', text: 'x' }] },
    })
    const base = boundary === 'pure' ? history : [...history, chunk(0), {
      ...following, type: 'session.state_update', payload: { state: boundary === 'running' ? 'running' : 'idle' },
    }]
    const prefix = transcript(base)
    const stable = prefix.turns.map(turn => ({ turn }))
    const chunks = boundary === 'pure' ? [chunk(0)] : []
    for (let batch = 0; batch < 3; batch++) {
      for (let index = 0; index < 8; index++) chunks.push(chunk(batch * 8 + index + 1))
      const patch = appendReplyChunks(prefix, chunks)
      assert.deepEqual([...patch.updated.keys()], [499])
      assert.deepEqual(patch.added, [])
      const calls = []
      const rendered = [...renderReplyChunks(stable, patch, turn => {
        calls.push(turn)
        return { turn }
      })]
      assert.equal(calls.length, 1)
      rendered.slice(0, -1).forEach((element, index) => assert.equal(element, stable[index]))
      assert.deepEqual(rendered.map(element => element.turn), transcript([...base, ...chunks]).turns)
      assert.equal(rendered.at(-1).turn.parts.at(-1).group.length, 1 + (batch + 1) * 8)
      assert.equal(rendered.at(-1).turn.parts.at(-1).streaming, boundary !== 'stopped')
    }
  })
}

test('A sourced continuation still updates the original turn after a newer prompt', () => {
  const source = { codex: { sourceThreadId: 'worker' } }
  const first = { ...original, type: 'user.message', _meta: source }
  const chunk = { ...following, type: 'agent.message_chunk', _meta: source }
  const nextPrompt = { ...first, eventId: 'next-prompt', itemId: 'next-item' }
  const tool = { ...first, type: 'agent.tool_call', eventId: 'tool', payload: { toolCallId: 'tool' } }
  const result = { ...tool, type: 'agent.tool_result', eventId: 'result' }
  const events = [first, chunk, nextPrompt, tool, result]
  const tail = [
    { ...chunk, eventId: 'continue', _meta: { codex: { sourceThreadId: 'worker', parentThreadId: 'root' } } },
    { ...chunk, eventId: 'other-source', _meta: { codex: { sourceThreadId: 'other' } } },
  ]
  const prefix = transcript(events)
  const patch = appendReplyChunks(prefix, tail)
  assert.deepEqual([...patch.updated.keys()], [0])
  assert.deepEqual([...renderReplyChunks(prefix.turns, patch, turn => turn)], transcript([...events, ...tail]).turns)
  assert.equal(prefix.turns[0].threadPath, undefined)
  assert.equal(patch.updated.get(0).threadPath, 'root → worker')
})

for (const mode of ['usual', 'page-first', 'clock-skew']) {
  test(`Observe converges when the answer and notification race (${mode})`, () => {
    for (const _meta of [undefined, { codex: { sourceThreadId: 'T1' } }]) {
      const history = new SessionHistory()
      const answer = { ...original, _meta, time: '2026-12-13T10:00:00.000Z' }
      const delta = { ...answer, type: 'agent.message_chunk', itemId: 'chunk', eventId: 'delta',
        time: mode === 'clock-skew' ? '2026-12-13T10:00:00.001Z' : answer.time }
      const visible = history.preview(delta)
      if (mode === 'page-first') history.page([answer])
      history.historyChanged()
      const rows = history.page(mode === 'page-first' ? [] : [answer])
      assert.deepEqual(conversationRows(mergeEvents(rows, visible), history.targets), [[answer, delta]])
    }
  })
}

test('Observe links repeated message IDs to the announced items and isolates other sources', () => {
  for (const _meta of [undefined, { codex: { sourceThreadId: 'T1' } }]) {
    const history = new SessionHistory()
    const answer = { ...original, _meta }
    const next = { ...answer, itemId: 'next', eventId: 'next' }
    const first = { ...answer, type: 'agent.message_chunk', eventId: 'first', itemId: 'first' }
    const second = { ...first, eventId: 'second', itemId: 'second' }
    const other = { ...first, eventId: 'other', itemId: 'other', _meta: { codex: { sourceThreadId: 'T2' } } }
    history.preview(first)
    history.preview(other)
    history.historyChanged(answer)
    const visible = history.preview(second)
    const rows = history.page([answer, next])
    assert.deepEqual(conversationRows(mergeEvents(rows, visible), history.targets), [[answer, first], [next], [other], [second]])
    history.historyChanged(next)
    assert.deepEqual(conversationRows(mergeEvents(rows, visible), history.targets), [[answer, first], [next, second], [other]])
  }
})

const root = { codex: { sourceThreadId: 'T1' } }
const child = { codex: { sourceThreadId: 'T2' } }
for (const [scenario, _meta, input] of [
  ['child input', root, child],
  ['parent input', child, root],
  ['steering', root, root],
  ['unidentified input', root, undefined],
  ['missing source', undefined, root],
  ['parent without source', { codex: { parentThreadId: 'parent' } }, child],
]) {
  const prompt = { ...following, type: 'user.message', _meta: input }
  for (const type of ['agent.message', 'agent.thinking', 'agent.tool_call']) {
    const payload = type === 'agent.tool_call' ? { toolCallId: '42' } : { messageId: '42' }
    const answer = { ...original, type, _meta, payload, time: '2026-12-13T10:00:00.000Z' }
    const delta = { ...answer, type: `${type}_chunk`, itemId: 'chunk', eventId: 'delta', time: '2026-12-13T10:00:00.001Z' }
    test(`${type} groups in stream order across ${scenario}`, () => {
      assert.deepEqual(conversationRows([delta, prompt, answer]),
        _meta?.codex?.sourceThreadId ? [[delta, answer], [prompt]] : [[delta], [prompt], [answer]])
    })
    for (const mode of ['observe', 'interactive']) {
      test(`${mode} matches ${type} across ${scenario} in either delivery order`, () => {
        for (const pageFirst of [false, true]) {
          const history = new SessionHistory()
          const notify = event => mode === 'observe' ? history.historyChanged(event) : history.receive(event)
          if (mode === 'observe') history.preview(delta)
          else history.chunk(delta)
          notify(prompt)
          if (pageFirst) history.page([prompt, answer])
          const update = notify(answer)
          const rows = pageFirst && mode === 'interactive' ? update : history.page(pageFirst ? [] : [prompt, answer])
          assert.deepEqual(conversationRows(mergeEvents(rows, [delta]), history.targets),
            _meta?.codex?.sourceThreadId ? [[prompt], [answer, delta]] : [[prompt], [answer], [delta]], `pageFirst=${pageFirst}`)
        }
      })
    }
  }
}

test('Parent and child with identical IDs finish independently in either order', () => {
  const parent = { ...original, _meta: root }
  const nested = { ...parent, _meta: child, eventId: 'nested', itemId: 'nested' }
  const first = { ...parent, type: 'agent.message_chunk', eventId: 'first' }
  const second = { ...nested, type: 'agent.message_chunk', eventId: 'second' }
  const prompt = { ...following, type: 'user.message', _meta: nested._meta }
  for (const order of [[parent, nested], [nested, parent]]) {
    for (const observe of [true, false]) {
      const history = new SessionHistory()
      const notify = event => observe ? history.historyChanged(event) : history.receive(event)
      const chunk = event => observe ? history.preview(event) : history.chunk(event)
      chunk(first)
      notify(prompt)
      chunk(second)
      order.forEach(notify)
      const events = history.page([prompt, parent, nested])
      assert.deepEqual(conversationRows([...events, first, second], history.targets), [[prompt], [parent, first], [nested, second]])
    }
  }
})

test('Overlapping calls retain their own chunks and reverse-order results across input', () => {
  const history = new SessionHistory()
  const call = { ...original, type: 'agent.tool_call', _meta: root, payload: { toolCallId: '42' } }
  const next = { ...call, itemId: 'next', eventId: 'next' }
  const prompt = { ...following, type: 'user.message', _meta: child }
  const delta = { ...call, type: 'agent.tool_call_chunk', itemId: 'chunk', eventId: 'delta' }
  const result = { ...call, type: 'agent.tool_result', eventId: 'result' }
  const last = { ...result, itemId: 'next', eventId: 'last' }
  history.receive(call)
  history.receive(prompt)
  history.chunk(delta)
  for (const event of [next, last, result]) history.receive(event)
  const rows = history.page([call, prompt, next, last, result])
  assert.deepEqual(conversationRows([...rows, delta], history.targets), [[call, result, delta], [prompt], [next, last]])
})

test('A prompt separates unfinished previews even without a source', () => {
  const history = new SessionHistory()
  const delta = { ...original, type: 'agent.message_chunk', eventId: 'old', itemId: 'old' }
  const prompt = { ...original, type: 'user.message', eventId: 'prompt', itemId: 'prompt' }
  history.preview(delta)
  history.historyChanged(prompt)
  const current = { ...delta, eventId: 'new', itemId: 'new' }
  const visible = history.preview(current)
  history.historyChanged(original)
  const rows = history.page([prompt, original])
  assert.deepEqual(conversationRows(mergeEvents(rows, visible), history.targets), [[prompt], [original, current], [delta]])
})

test('Observe only associates the last 50 previews with incoming history and keeps revisions in place', () => {
  const history = new SessionHistory()
  const time = '2026-12-01T12:00:00Z'
  class PreviewChunk {
    constructor(index) {
      Object.assign(this, original, { _meta: root, time, type: 'agent.message_chunk', eventId: `event-${index}`, itemId: `delta-${index}` })
    }
  }
  let visible
  for (let index = 0; index < 10000; index++) visible = history.preview(new PreviewChunk(index))
  assert.equal(visible.length, 50)
  assert.equal(visible[0].eventId, 'event-9950')
  assert.equal(queryObjects(PreviewChunk), 50)
  const complete = { ...original, _meta: root, time }
  history.historyChanged({ ...following, type: 'user.message', _meta: child })
  history.historyChanged()
  history.page([complete, following])
  const updated = history.page([{ ...revision, _meta: root, time }])
  assert.deepEqual(conversationRows(mergeEvents(updated, visible), history.targets), [[updated[0], ...visible], [following]])
  assert.equal(updated[0].eventId, revision.eventId)
  assert.equal(queryObjects(PreviewChunk), 50)
  history.reconnect()
  assert.deepEqual(history.preview(following), [following])
})

test('An in-flight observe page cannot swallow progress after its history notification', () => {
  const history = new SessionHistory()
  const time = '2026-12-01T12:00:00Z'
  const answer = { ...original, time }
  const progress = { ...answer, type: 'agent.message_chunk', eventId: 'delta', itemId: 'delta' }
  history.historyChanged()
  const visible = history.preview(progress)
  const first = history.page([answer])
  assert.deepEqual(conversationRows(mergeEvents(first, visible), history.targets), [[answer], [progress]])
  history.historyChanged()
  const next = { ...answer, eventId: 'next', itemId: 'next' }
  const updated = history.page([next])
  assert.deepEqual(conversationRows(mergeEvents(updated, visible), history.targets), [[answer], [next, progress]])
})

test('Separate sources are visible before prompt projection', () => {
  for (const type of ['agent.message', 'agent.thinking']) {
    const previous = { ...original, type }
    const delta = { ...previous, type: `${type}_chunk`, eventId: 'delta', itemId: 'delta' }
    assert.deepEqual(conversationRows([previous, delta]), [[previous], [delta]])
    const first = { ...delta, _meta: { codex: { sourceThreadId: 'T1' } } }
    const second = { ...delta, eventId: 'second', _meta: { codex: { sourceThreadId: 'T2' } } }
    const final = { ...previous, _meta: { codex: { sourceThreadId: 'T1' } } }
    const history = new SessionHistory()
    history.chunk(first)
    history.chunk(second)
    history.receive(final)
    assert.deepEqual(conversationRows([...history.page([final]), first, second], history.targets), [[final, first], [second]])
  }
})

test('A revision replaces the whole record at its first position, even after an old retry', () => {
  const otherSession = { ...original, eventId: 'c', sessionRef: { ...sessionRef, name: 'another-chat' } }
  const thinking = { ...original, eventId: 'd', type: 'agent.thinking' }
  const rows = mergeEvents([original, following], [revision, otherSession, thinking, original])
  assert.deepEqual(rows, [revision, following, otherSession, thinking])
  assert.equal(conversationRows(rows).length, 4)
})

test('History and live keep identical item IDs separate across native origins and stable refs', () => {
  const history = new SessionHistory()
  const current = { ...original, eventId: 'current', agent: currentAgent }
  const otherNamespace = { ...current, eventId: 'other-namespace', sessionRef: { ...sessionRef, namespace: 'other' } }
  const withoutOrigin = { ...message, eventId: 'without-origin' }
  const delta = { ...current, eventId: 'current-delta', itemId: 'current-delta', type: 'agent.message_chunk' }
  history.page([original, withoutOrigin])
  history.chunk(delta)
  history.receive(otherNamespace)
  history.receive(current)
  const events = history.page([original, revision, otherNamespace, current])
  assert.deepEqual(events, [revision, withoutOrigin, otherNamespace, current])
  assert.deepEqual(conversationRows(mergeEvents(events, [delta]), history.targets),
    [[revision], [withoutOrigin], [otherNamespace], [current, delta]])
})

for (const [field, wrongRef] of [
  ['namespace', { ...sessionRef, namespace: 'other' }],
  ['name', { ...sessionRef, name: currentAgent.sessionId }],
]) {
  test(`Chat accepts old native origin but rejects the wrong stable ${field} in history and live`, async t => {
    const binding = { ...sessionRef, id: 'chat-binding', role: 'ticket', ownerId: 'owner', generation: 2,
      sessionId: currentAgent.sessionId, state: 'ready' }
    const live = { ...original, eventId: 'live', agent: currentAgent }
    const wrong = { ...live, eventId: 'wrong', sessionRef: wrongRef }
    let historyEvents = [original]
    const frames = [
      { kind: 'connected', state: 'idle' },
      { kind: 'event', event: live },
      { kind: 'event', event: wrong },
      { kind: 'event', event: { ...live, eventId: 'after-wrong' } },
    ]
    const fetch = t.mock.method(globalThis, 'fetch', async url => {
      if (url.endsWith('/history?order=desc')) return Response.json({ events: historyEvents })
      assert.ok(url.endsWith('/chat/live'))
      return new Response(frames.map(frame => JSON.stringify(frame) + '\n').join(''))
    })
    const received = []
    const ended = Promise.withResolvers()
    const chat = liveSession(binding, event => received.push(event), ended.resolve)
    t.after(() => chat.close())
    assert.deepEqual((await chat.history('desc')).events, [original])
    historyEvents = [original, wrong]
    await assert.rejects(chat.history('desc'), /历史包含其他 Session 的事件/)
    assert.equal(await chat.connect(), 'idle')
    assert.match(await ended.promise, /收到其他 Session 的事件/)
    assert.deepEqual(received, [live])
    assert.equal(fetch.mock.callCount(), 3)
  })
}

for (const prepend of [false, true]) {
  test(`After reconnect the ${prepend ? 'older' : 'initial'} page supersedes pending live data and survives retries`, () => {
    const history = new SessionHistory()
    if (prepend) history.page([following])
    history.receive(original)
    history.reconnect()
    const expected = prepend ? [revision, following] : [revision]
    assert.deepEqual(history.page([revision], prepend), expected)
    history.receive(revision)
    history.receive(original)
    assert.deepEqual(history.page([]), expected)
  })
}

test('A newer snapshot delivery can still arrive live after a conflicting in-flight page', () => {
  const history = new SessionHistory()
  history.receive(original)
  history.page([revision])
  history.receive(revision)
  assert.deepEqual(history.page([]), [revision])
})

test('Live revisions survive an overlapping snapshot, a retry and a delayed older page', () => {
  const history = new SessionHistory()
  assert.equal(history.receive(revision), undefined)
  assert.deepEqual(history.page([original, following]), [revision, following])
  assert.equal(history.receive(revision), undefined)
  const latest = { ...revision, eventId: 'a3' }
  assert.deepEqual(history.receive(latest), [latest, following])
  assert.deepEqual(history.page([revision]), [latest, following])
  const earlier = { ...original, itemId: 'before', eventId: 'before' }
  assert.deepEqual(history.page([earlier, original], true), [earlier, latest, following])
})

test('An old live delivery cannot roll back a newer pending revision after paging', () => {
  const history = new SessionHistory()
  history.receive(original)
  history.receive(revision)
  assert.deepEqual(history.page([original]), [revision])
  assert.equal(history.receive(original), undefined)
  assert.deepEqual(history.page([]), [revision])
})

test('Live chunks stay with their own completed record after another prompt and reused tool ID', () => {
  const history = new SessionHistory()
  const call = { ...original, type: 'agent.tool_call', payload: { toolCallId: '42' } }
  const chunk = { ...call, eventId: 'progress', type: 'agent.tool_call_chunk', itemId: 'delta' }
  const prompt = { ...following, type: 'user.message' }
  const next = { ...call, itemId: 'next', eventId: 'next' }
  const delta = { ...chunk, eventId: 'other-progress', itemId: 'other-delta' }
  history.receive(call)
  history.chunk(chunk)
  history.receive(prompt)
  history.chunk(delta)
  history.receive(next)
  const events = mergeEvents(history.page([call, prompt, next]), [chunk, delta])
  assert.deepEqual(conversationRows(events, history.targets), [[call, chunk], [prompt], [next, delta]])
})

test('Repeated native IDs keep independent records and split chunks at prompts', () => {
  const prompt = { ...following, type: 'user.message' }
  const child = { ...original, eventId: 'child', itemId: 'child' }
  const chunk = { ...original, type: 'agent.message_chunk', eventId: 'delta' }
  assert.deepEqual(conversationRows([original, child, prompt, chunk]), [[original], [child], [prompt], [chunk]])
  const call = { ...original, type: 'agent.tool_call', payload: { toolCallId: 'native' } }
  const other = { ...call, eventId: 'other', itemId: 'other' }
  const result = { ...call, type: 'agent.tool_result', eventId: 'done' }
  const otherResult = { ...other, type: 'agent.tool_result', eventId: 'also-done' }
  assert.deepEqual(conversationRows([call, other, result, otherResult]), [[call, result], [other, otherResult]])
})

test('Thinking chunks group by message across distinct items and retain each delivery only once', () => {
  const first = { ...original, type: 'agent.thinking_chunk', eventId: 'first', itemId: 'one' }
  const second = { ...first, eventId: 'second', itemId: 'two' }
  const final = { ...original, type: 'agent.thinking' }
  assert.deepEqual(conversationRows(mergeEvents([], [first, second, first, final])), [[first, second, final]])
})

test('Tool call and result share an item but only toolCallId links their activity', () => {
  const call = { ...original, type: 'agent.tool_call', payload: { toolCallId: 'native' } }
  const chunk = { ...call, type: 'agent.tool_call_chunk', eventId: 'chunk', itemId: 'delta' }
  const result = { ...call, type: 'agent.tool_result', eventId: 'result' }
  const legacy = { ...chunk, eventId: 'legacy', payload: { id: 'native' } }
  const rows = mergeEvents([call, result], [chunk, legacy])
  assert.deepEqual(conversationRows(rows), [[call, result, chunk], [legacy]])
})

test('SessionHistory.refresh updates earliest loaded page in place across 3+ pages without breaking older prepends', () => {
  const make = (n, ver = 'v1') => ({
    ...observation,
    agent: previousAgent,
    eventId: `evt-${n}-${ver}`,
    itemId: `item-${n}`,
    type: n % 2 === 1 ? 'user.message' : 'agent.message',
    payload: { messageId: `msg-${n}`, content: [{ type: 'text', text: `msg ${n} ${ver}` }] },
  })
  const history = new SessionHistory()
  // Load 3 pages: [21..30], then older [11..20], then older [1..10], keeping [0] unloaded
  const page3 = Array.from({ length: 10 }, (_, i) => make(21 + i))
  const page2 = Array.from({ length: 10 }, (_, i) => make(11 + i))
  const page1 = Array.from({ length: 10 }, (_, i) => make(1 + i))
  history.page(page3)
  history.page(page2, true)
  history.page(page1, true)
  // Append >1 page via asc catch-up [31..45]
  history.page(Array.from({ length: 10 }, (_, i) => make(31 + i)))
  history.page(Array.from({ length: 5 }, (_, i) => make(41 + i)))

  assert.equal(history.size, 45)
  assert.equal(history.earliestKey(), recordKey(page1[0]))
  assert.equal(history.has(page1[1]), true)
  assert.equal(history.has(make(0)), false)

  // Revise item 2 (in earliest loaded page [1..10]) and verify unloaded item 0 is ignored during refresh
  const revised2 = make(2, 'v2')
  const unloaded0 = make(0)
  history.beginRefresh()
  assert.deepEqual(history.refresh([page3[0]]), { events: undefined, changedKeys: [] })
  const refreshed = history.refresh([revised2, unloaded0, page1[0]])
  assert.deepEqual(refreshed.changedKeys, [recordKey(revised2)])
  assert.equal(refreshed.events.length, 45)
  assert.equal(refreshed.events[1].eventId, revised2.eventId)
  assert.equal(refreshed.events[0].eventId, 'evt-1-v1')
  assert.equal(refreshed.events[44].eventId, 'evt-45-v1')
  assert.equal(history.hasDelivery(revised2.eventId), true)
  assert.equal(history.has(unloaded0), false)

  // Loading the older page afterwards prepends item 0 cleanly at index 0
  const withOlder = history.page([unloaded0], true)
  assert.equal(withOlder.length, 46)
  assert.equal(withOlder[0].eventId, 'evt-0-v1')
  assert.equal(withOlder[2].eventId, revised2.eventId)
})

test('SessionHistory.refresh does not roll back a live delivery received while refresh is in flight', () => {
  const history = new SessionHistory()
  history.page([original, following])
  history.beginRefresh()
  const latest = { ...original, eventId: 'a3' }
  assert.deepEqual(history.receive(latest), [latest, following])
  assert.deepEqual(history.refresh([revision]), { events: undefined, changedKeys: [] })
  assert.deepEqual(history.page([]), [latest, following])
})

test('Source isolates identical Item IDs and unscoped events during replay', () => {
  const events = [
    { ...original, _meta: root },
    { ...original, _meta: child },
    { ...original, agent: { runtimeName: 'claude-runtime', sessionId: 'claude-native-thread' },
      _meta: { claude: { agentId: 'T1', parentToolUseId: 'tool' } } },
    message,
  ].map((event, index) => ({ ...event, eventId: String(index) }))
  assert.deepEqual(mergeEvents(events, events), events)
  assert.deepEqual(conversationRows(events), events.map(event => [event]))
})
