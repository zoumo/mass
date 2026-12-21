import { useEffect, useState } from 'react'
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

export type Continuation = { next?: string; loading: boolean; error?: string; more: () => void }

// A source page may yield many lanes, or none. Drain local rows first and
// follow cursors only for an explicit request that still needs more rows.
export function useDisplayPage(key: string, initial: number, count: number, source?: Continuation) {
  const batch = useBatch(key, initial)
  const { online } = useRefresh()
  const [pending, setPending] = useState('')
  const filling = pending === key && count < batch.shown && !!source?.next
  useEffect(() => {
    if (!pending) return
    if (!filling || !online || (source.error && !source.loading)) setPending('')
    else if (!source.loading) source.more()
  }, [pending, filling, online, source])
  function show(size: number, shown: number) {
    batch.save(size, shown)
    setPending(key)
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
