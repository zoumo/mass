import { useRef, useState, type ReactNode } from 'react'
import { ChevronUp, Search, SearchX, X } from 'lucide-react'
import './list-search.css'

const labels = {
  sessions: { title: '所有会话', input: '搜索 Session 名称或 ID', placeholder: '搜索名称或 ID', submit: '搜索' },
  message: { title: '最近消息', input: '按线程 ID 筛选', placeholder: '输入完整线程 ID', submit: '筛选' },
}

type Props = {
  page: keyof typeof labels
  title?: string
  value: string
  commit: (value: string) => void
}

export default function ListSearch({ page, title, value, commit }: Props) {
  const [draft, setDraft] = useState<string | null>(null)
  const expanded = draft !== null
  const input = useRef<HTMLInputElement>(null)
  const composing = useRef(false)
  const label = labels[page]
  const toggleId = page + '-search-toggle'

  function collapse() {
    composing.current = false
    setDraft(null)
    // A changed query remounts the search, including the toggle.
    requestAnimationFrame(() => {
      if (document.activeElement === document.body) document.getElementById(toggleId)?.focus()
    })
  }

  function apply(next: string) {
    collapse()
    commit(next)
  }

  function clearSearch() {
    if (value) return apply('')
    setDraft('')
    input.current?.focus()
  }

  const clear = <button type="button" aria-label="清除搜索" title="清除搜索" onClick={clearSearch}>
    <X size={15} aria-hidden="true"/>
  </button>
  return <div className="list-search" data-active={Boolean(value)} onKeyDown={event => {
    if (!expanded || event.key !== 'Escape') return
    // Escape also clears a native search input, even while the IME owns the draft.
    event.preventDefault()
    if (!composing.current && !event.nativeEvent.isComposing && event.nativeEvent.keyCode !== 229) collapse()
  }}>
    <div className="list-search-heading">
      <h2>{title ?? label.title}</h2>
      <button type="button" className="list-search-toggle" id={toggleId}
        aria-expanded={expanded} aria-label={expanded ? '收起搜索' : label.input}
        title={expanded ? '收起搜索 (Esc)' : value || label.input}
        onClick={() => expanded ? collapse() : setDraft(value)}>
        {expanded ? <ChevronUp size={16} aria-hidden="true"/> : <>
          <Search size={16} aria-hidden="true"/>
          {value && <span>{value}</span>}
        </>}
      </button>
      {!expanded && value && clear}
    </div>
    {expanded && <form role="search" aria-label={label.input} onSubmit={event => {
      event.preventDefault()
      if (!composing.current) apply(draft.trim())
    }}>
      <button type="submit" aria-label={label.submit} title={label.submit}>
        <Search size={16} aria-hidden="true"/>
      </button>
      <input ref={input} type="search" autoFocus value={draft} aria-label={label.input}
        placeholder={label.placeholder} enterKeyHint="search" autoComplete="off" autoCapitalize="none" spellCheck={false}
        onCompositionStart={() => { composing.current = true }}
        onCompositionEnd={() => { composing.current = false }}
        onChange={event => setDraft(event.target.value)}/>
      {(draft || value) && clear}
    </form>}
  </div>
}

export function ListSearchEmpty({ children }: { children: ReactNode }) {
  return <p className="list-search-empty" role="status"><SearchX size={20} aria-hidden="true"/>{children}</p>
}
