import assert from 'node:assert/strict'
import test from 'node:test'
import { conversationRows, mergeEvents, SessionHistory } from '../src/observe/session-chat/protocol.ts'

const original = {
  eventId: 'a1', sessionId: 'session', itemId: 'item', type: 'agent.message',
  payload: { messageId: 'reply', content: [{ type: 'text', text: 'original' }] },
}
const revision = { ...original, eventId: 'a2', payload: { messageId: 'reply', content: [] } }
const following = { ...original, eventId: 'b', itemId: 'other', payload: { messageId: 'other' } }

test('A revision replaces the whole record at its first position, even after an old retry', () => {
  const otherSession = { ...original, eventId: 'c', sessionId: 'another' }
  const thinking = { ...original, eventId: 'd', type: 'agent.thinking' }
  const rows = mergeEvents([original, following], [revision, otherSession, thinking, original])
  assert.deepEqual(rows, [revision, following, otherSession, thinking])
  assert.equal(conversationRows(rows).length, 4)
})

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
