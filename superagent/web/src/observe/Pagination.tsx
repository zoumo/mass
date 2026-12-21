import { useEffect, useRef, useState } from 'react'
import { useBatch, useRefresh } from './observer'

type Size = { size: number; initial: number; change: (size: number) => void }

export function PageSize({ name, page, prefix }: { name: string; page: Size; prefix?: boolean }) {
  const defaults = page.initial === 3 ? [3, 10] : page.initial < 20 ? [page.initial] : []
  const options = [...defaults, 20, 50, 100]
  return <label className="page-size">{prefix && name}每页<select aria-label={name + '每页条数'} value={page.size}
    onChange={event => page.change(Number(event.target.value))}>
    {options.map(n => <option value={n} key={n}>{n} 条</option>)}
  </select></label>
}

export type Continuation = { path?: string; next?: string; loading: boolean; error?: string; more: () => void }

// A source page may yield many lanes, or none. Drain local rows first and
// follow cursors only for an explicit request that still needs more rows.
export function useDisplayPage(key: string, initial: number, count: number, source?: Continuation) {
  const batch = useBatch(key, initial)
  const { online } = useRefresh()
  const [pending, setPending] = useState(batch.shown > initial)
  const path = source?.path
  const progress = useRef({ count: -1, stalled: 0 })
  // Restore an explicit expansion when the flow snapshot changes. A default
  // preview never initiates extra reads, even if it contains very few lanes.
  useEffect(() => {
    progress.current = { count: -1, stalled: 0 }
    setPending(batch.shown > initial)
  }, [key, path])
  const filling = pending && count < batch.shown && !!source
  useEffect(() => {
    if (!pending || source?.loading) return
    if (!filling || !online || source.error || !source.next) {
      setPending(false)
      return
    }
    // A new cursor need not yield a new lane (e.g. non-reply events).
    // Yield to a manual continuation after consecutive unproductive pages.
    const stalled = progress.current.count === count ? progress.current.stalled + 1 : 0
    progress.current = { count, stalled }
    if (stalled >= 2) setPending(false)
    else source.more()
  }, [pending, filling, online, source, count])
  function show(size: number, shown: number) {
    progress.current = { count: -1, stalled: 0 }
    batch.save(size, shown)
    setPending(true)
  }
  return {
    pagination: { initial, size: batch.size, change: (size: number) => show(size, size) },
    shown: batch.shown,
    hasMore: count > batch.shown || !!source?.next,
    busy: filling || (count <= batch.shown && (!online || source?.loading)),
    more() {
      const target = source?.error && count < batch.shown ? batch.shown : Math.min(count, batch.shown) + batch.size
      show(batch.size, target)
      if (count < target && source?.error) source.more()
    },
  }
}
