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

test('Live revisions survive an overlapping snapshot, a retry and a delayed older page', () => {
  const history = new SessionHistory()
  assert.equal(history.receive(revision), undefined)
  assert.deepEqual(history.page([original, following]), [revision, following])
  assert.equal(history.receive(original), undefined)
  const latest = { ...revision, eventId: 'a3' }
  assert.deepEqual(history.receive(latest), [latest, following])
  assert.deepEqual(history.page([revision]), [latest, following])
  const earlier = { ...original, itemId: 'before', eventId: 'before' }
  assert.deepEqual(history.page([earlier, original], true), [earlier, latest, following])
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
