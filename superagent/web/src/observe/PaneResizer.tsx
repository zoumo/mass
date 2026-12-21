import { useEffectEvent, useLayoutEffect, useRef, useState, type KeyboardEvent } from 'react'

type Props = {
  pane: string
  label: string
  side: 'left' | 'right'
  min: number
  initial: number
  max: number
}

// The handle sits between a sized pane and the flexible reading area in the same grid.
export default function PaneResizer({ pane, label, side, min, initial, max }: Props) {
  const handle = useRef<HTMLDivElement>(null)
  const key = 'superagent-' + pane + '-width'
  const direction = side === 'left' ? 1 : -1
  const [preferred, setPreferred] = useState(() => {
    const stored = Number(localStorage.getItem(key))
    return stored >= min && stored <= max ? stored : initial
  })
  const [limit, setLimit] = useState(max)
  const width = Math.min(preferred, limit)
  const [drag, setDrag] = useState<{ pointerId: number; x: number; width: number }>()
  const latestPreferred = useRef(preferred)

  function updatePreferred(next: number) {
    // Pointerup can arrive before React commits the last pointermove.
    latestPreferred.current = next
    setPreferred(next)
  }

  // Grid can shrink the saved column when the window or the other pane changes.
  useLayoutEffect(() => {
    const grid = handle.current!.parentElement!
    const property = '--' + pane + '-width'
    grid.style.setProperty(property, `minmax(${min}px, ${preferred}px)`)
    return () => { grid.style.removeProperty(property) }
  }, [pane, min, preferred])

  useLayoutEffect(() => {
    const node = handle.current!
    const grid = node.parentElement!
    function measure() {
      if (!node.offsetWidth) {
        setDrag(undefined)
        return
      }
      const minMain = parseFloat(getComputedStyle(grid).getPropertyValue('--min-main'))
      const left = node.previousElementSibling!.getBoundingClientRect().width
      const right = node.nextElementSibling!.getBoundingClientRect().width
      const available = left + right - minMain
      setLimit(Math.max(min, Math.min(max, Math.round(available))))
    }
    measure()
    const observer = new ResizeObserver(measure)
    observer.observe(grid)
    observer.observe(node)
    observer.observe(node.previousElementSibling!)
    observer.observe(node.nextElementSibling!)
    return () => observer.disconnect()
  }, [min, max])

  const move = useEffectEvent((event: PointerEvent) => {
    if (!drag || event.pointerId !== drag.pointerId) return
    const next = drag.width + direction * (event.clientX - drag.x)
    updatePreferred(Math.max(min, Math.min(limit, Math.round(next))))
  })
  const finish = useEffectEvent((event: PointerEvent) => {
    if (!drag || event.pointerId !== drag.pointerId) return
    if (event.type === 'pointerup') localStorage.setItem(key, String(latestPreferred.current))
    setDrag(undefined)
  })

  useLayoutEffect(() => {
    if (!drag) return
    const { style } = document.body
    const { userSelect, cursor } = style
    style.userSelect = 'none'
    style.cursor = 'col-resize'
    const controller = new AbortController()
    const { signal } = controller
    window.addEventListener('pointermove', move, { signal })
    window.addEventListener('pointerup', finish, { signal })
    window.addEventListener('pointercancel', finish, { signal })
    window.addEventListener('blur', () => setDrag(undefined), { signal })
    return () => {
      controller.abort()
      style.userSelect = userSelect
      style.cursor = cursor
    }
  }, [drag])

  function resizeWithKeyboard(event: KeyboardEvent) {
    const step = direction * (event.shiftKey ? 40 : 16)
    let next = width
    if (event.key === 'ArrowLeft') next -= step
    else if (event.key === 'ArrowRight') next += step
    else if (event.key === 'Home') next = min
    else if (event.key === 'End') next = limit
    else return
    event.preventDefault()
    next = Math.max(min, Math.min(limit, next))
    updatePreferred(next)
    localStorage.setItem(key, String(next))
  }

  return <div ref={handle} role="separator" tabIndex={0} className="pane-resizer"
    aria-label={label} aria-orientation="vertical" aria-valuemin={min} aria-valuemax={limit} aria-valuenow={width}
    onKeyDown={resizeWithKeyboard} onPointerDown={event => {
      if (event.button !== 0 || drag || (event.pointerType === 'touch' && !event.isPrimary)) return
      event.preventDefault()
      setDrag({ pointerId: event.pointerId, x: event.clientX, width })
    }}/>
}
