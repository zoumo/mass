import { correlationKey, eventSource, groupConversation, isUserEvent, recordKey, text, type SessionEvent } from './protocol'

type MessagePart = { kind: 'message'; key: string; group: SessionEvent[]; streaming: boolean }
type TranscriptPart =
  | { kind: 'activity'; key: string; groups: SessionEvent[][] }
  | MessagePart
  | { kind: 'interaction' | 'notice'; key: string; group: SessionEvent[] }
export type Turn = { key: string; prompt?: SessionEvent; promptPath?: string; parts: TranscriptPart[]; threadPath?: string }

function newTurn(first: SessionEvent, promptPath?: string): Turn {
  return {
    key: recordKey(first), parts: [], threadPath: promptPath,
    ...(isUserEvent(first) && { prompt: first, promptPath }),
  }
}

function threadPath(group: SessionEvent[]) {
  for (const event of group) {
    const codex = event._meta?.codex
    const parent = text(codex?.parentThreadId).trim()
    const child = text(codex?.sourceThreadId).trim()
    if (parent && child && parent !== child) return `${parent} → ${child}`
  }
}

function messagePart(group: SessionEvent[]): MessagePart {
  const first = group[0]
  return {
    kind: 'message', key: recordKey(group.find(event => event.type === 'agent.message_chunk') ?? first), group,
    streaming: group.every(event => event.type === 'agent.message_chunk'),
  }
}

export function transcript(events: SessionEvent[], targets?: WeakMap<SessionEvent, string>) {
  const { rows, sourced, unattributed } = groupConversation(events, targets)
  const turns: Turn[] = []
  const current = new Map<string, number>()
  const messages = new Map<SessionEvent[], { turn: number; part: number; message: MessagePart }>()
  const streaming = new Map<MessagePart, string>()
  function addTurn(first: SessionEvent, key: string, promptPath?: string) {
    const turn = newTurn(first, promptPath)
    current.set(key, turns.length)
    turns.push(turn)
    return turn
  }
  for (const group of rows) {
    const first = group[0]
    const { type, payload } = first
    const source = eventSource(first)
    const { namespace, name } = first.sessionRef
    const key = JSON.stringify([namespace, name, source])
    const notice = type === 'session.error' || (type === 'session.history_coverage' && payload.status === 'gap') || (type === 'session.state_update' &&
      (payload.error || ['cancelled', 'interrupted'].includes(text(payload.stopReason))))
    const stopped = type === 'session.state_update' && (payload.stopReason || payload.state === 'idle' || payload.state === 'offline')
    if (type === 'session.error' || stopped || (type === 'session.state_update' && notice)) {
      for (const [part, thread] of streaming) {
        const ref = part.group[0].sessionRef
        if (ref.namespace === namespace && ref.name === name && (!source || thread === key)) {
          part.streaming = false
          streaming.delete(part)
        }
      }
    }
    if (isUserEvent(first)) {
      addTurn(first, key, threadPath(group))
      continue
    }
    let part: TranscriptPart
    if (type.startsWith('agent.thinking') || type.startsWith('agent.tool_')) part = { kind: 'activity', key: recordKey(first), groups: [group] }
    else if (type.startsWith('agent.message')) {
      part = messagePart(group)
      if (part.streaming) streaming.set(part, key)
    } else if (type === 'session.interaction_requested') part = { kind: 'interaction', key: first.eventId, group }
    else if (notice) part = { kind: 'notice', key: first.eventId, group }
    else continue

    const position = current.get(key) ?? turns.length
    const turn = turns[position] ?? addTurn(first, key)
    turn.threadPath ??= threadPath(group)
    const previous = turn.parts.at(-1)
    if (part.kind === 'activity' && previous?.kind === 'activity') previous.groups.push(group)
    else {
      const correlation = part.kind === 'message' && (targets?.get(first) ?? correlationKey(first))
      const open = source ? sourced : unattributed
      if (part.kind === 'message' && correlation && open.get(correlation) === group) {
        messages.set(group, { turn: position, part: turn.parts.length, message: part })
      }
      turn.parts.push(part)
    }
  }
  return { turns, current, messages, sourced, unattributed }
}

export function appendReplyChunks(prefix: ReturnType<typeof transcript>, chunks: SessionEvent[]) {
  const updated = new Map<number, Turn>()
  const added: Turn[] = []
  const addedThreads = new Map<string, Turn>()
  function edit(position: number) {
    const previous = updated.get(position)
    if (previous) return previous
    const original = prefix.turns[position]
    const edited = { ...original, parts: original.parts.slice() }
    updated.set(position, edited)
    return edited
  }
  for (const group of groupConversation(chunks).rows) {
    const first = group[0]
    const source = eventSource(first)
    const correlation = correlationKey(first)
    const open = correlation && (source ? prefix.sourced : prefix.unattributed).get(correlation)
    const existing = open ? prefix.messages.get(open) : undefined
    if (existing) {
      edit(existing.turn).parts[existing.part] = { ...existing.message, group: [...existing.message.group, ...group] }
      continue
    }
    const { namespace, name } = first.sessionRef
    const key = JSON.stringify([namespace, name, source])
    const position = prefix.current.get(key)
    let turn = position === undefined ? addedThreads.get(key) : edit(position)
    if (!turn) {
      turn = newTurn(first)
      addedThreads.set(key, turn)
      added.push(turn)
    }
    turn.parts.push(messagePart(group))
  }
  for (const turn of [...updated.values(), ...added]) {
    turn.threadPath = turn.promptPath
    for (const part of turn.parts) {
      if (turn.threadPath) break
      if (part.kind === 'activity') {
        for (const group of part.groups) {
          turn.threadPath = threadPath(group)
          if (turn.threadPath) break
        }
      } else turn.threadPath = threadPath(part.group)
    }
  }
  return { updated, added }
}

export function renderReplyChunks<Element>(
  stable: Element[], patch: ReturnType<typeof appendReplyChunks>, render: (turn: Turn) => Element,
): Iterable<Element> {
  if (!patch.updated.size && !patch.added.length) return stable
  const updated = new Map(Array.from(patch.updated, ([position, turn]) => [position, render(turn)]))
  const added = patch.added.map(render)
  return {
    *[Symbol.iterator]() {
      for (const [position, element] of stable.entries()) yield updated.get(position) ?? element
      yield* added
    },
  }
}
