import { useEffect, useState } from 'react'
import { Bot } from 'lucide-react'
import { readObserver, useRefresh } from './observer'
import './session-avatar.css'

const labels = {
  running: '工作中',
  idle: '空闲',
  requires_action: '等待操作',
  offline: '离线',
  unknown: '状态未知',
}
type SessionState = keyof typeof labels
type AvatarStatus = { ref: string; bindingId: string; state: SessionState }
type Snapshot = { scope: string; statuses: Map<string, AvatarStatus>; expires: number }
const freshnessMs = 10000

export const bindingAvatarRef = (id: string) => id ? 'binding/' + id : ''
export const sessionStateLabel = (state: SessionState = 'unknown') => labels[state]

export function useSessionAvatars(refs: string[]) {
  const scope = JSON.stringify([...new Set(refs.filter(Boolean))].sort())
  const { revision, online } = useRefresh()
  const [snapshot, setSnapshot] = useState<Snapshot>()
  const [fresh, setFresh] = useState(false)
  useEffect(() => {
    const visible: string[] = JSON.parse(scope)
    if (!visible.length || !online) {
      setFresh(false)
      return
    }
    const visibleSet = new Set(visible)
    const controller = new AbortController()
    const expires = performance.now() + freshnessMs
    const batches: Promise<AvatarStatus[]>[] = []
    for (let start = 0; start < visible.length; start += 100) {
      const query = new URLSearchParams(visible.slice(start, start + 100).map(ref => ['ref', ref]))
      batches.push(readObserver<AvatarStatus[]>('session-avatar-statuses?' + query, controller.signal))
    }
    void Promise.allSettled(batches).then(results => {
      if (controller.signal.aborted || performance.now() >= expires) return
      const statuses = new Map<string, AvatarStatus>()
      for (const result of results) {
        if (result.status === 'fulfilled') {
          for (const status of result.value) statuses.set(status.ref, status)
        }
      }
      setSnapshot(previous => ({
        scope, expires, statuses: new Map([
          ...[...(previous?.statuses || [])].filter(([ref]) => visibleSet.has(ref))
            .map(([ref, status]): [string, AvatarStatus] => [ref, { ...status, state: 'unknown' }]),
          ...statuses,
        ]),
      }))
      setFresh(true)
    })
    return () => controller.abort()
  }, [scope, revision, online])
  useEffect(() => {
    if (!snapshot) return
    const timer = window.setTimeout(() => setFresh(false), Math.max(snapshot.expires - performance.now(), 0))
    return () => window.clearTimeout(timer)
  }, [snapshot])
  const valid = online && fresh && snapshot?.scope === scope && performance.now() < snapshot.expires
  if (valid) return snapshot.statuses
  return new Map([...(snapshot?.statuses || [])].map(([ref, status]): [string, AvatarStatus] =>
    [ref, { ...status, state: 'unknown' }]))
}

export function ObjectAvatar({ kind, href, title }: { kind: 'issue' | 'ticket'; href: string; title: string }) {
  return <a className="object-avatar-link" data-actor={kind} href={href} title={title} aria-label={title}>
    <SessionAvatar className="object-avatar"/>
  </a>
}

export function SessionAvatar({ className, state = 'unknown' }: { className: string; state?: SessionState }) {
  return <span className={className + ' session-work-avatar'} data-work-state={state} title={sessionStateLabel(state)}>
    <Bot size={17} aria-hidden="true"/>
  </span>
}
