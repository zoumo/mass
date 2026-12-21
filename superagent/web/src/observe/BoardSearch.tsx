import { useId, useRef, useState } from 'react'
import { Search, X } from 'lucide-react'
import { workItemKindLabel, type WorkItemKind } from '../workbench'

type Kind = 'all' | WorkItemKind
type Props = {
  search: string
  kind: Kind
  count?: number
  total: number
  onChange: (search: string, kind: Kind) => void
}

export default function BoardSearch({ search, kind, count, total, onChange }: Props) {
  const input = useRef<HTMLInputElement>(null)
  const group = useId()
  const [composition, setComposition] = useState<string | null>(null)

  function clearSearch() {
    setComposition(null)
    onChange('', search ? kind : 'all')
    input.current?.focus()
  }

  return <div className="board-filter" role="search" aria-label="看板筛选"
    onKeyDown={event => {
      if (event.key !== 'Escape' || event.nativeEvent.isComposing || composition !== null || (!search && kind === 'all')) return
      event.preventDefault()
      clearSearch()
    }}
  >
    <div className="board-filter-field">
      <Search size={16} aria-hidden="true" />
      <input
        ref={input}
        type="search"
        aria-label="搜索看板中的 ID、标题或父项"
        placeholder="搜索 ID、标题或父项"
        value={composition ?? search}
        onCompositionStart={event => setComposition(event.currentTarget.value)}
        onCompositionEnd={event => {
          setComposition(null)
          onChange(event.currentTarget.value, kind)
        }}
        onChange={event => {
          if (composition !== null) setComposition(event.target.value)
          else onChange(event.target.value, kind)
        }}
      />
      {search && <button type="button" aria-label="清除搜索" onClick={clearSearch}>
        <X size={15} aria-hidden="true" />
      </button>}
    </div>
    <div className="board-filter-kinds" role="radiogroup" aria-label="工作项类型">
      {(['all', 'issue', 'ticket'] as const).map(value => (
        <label key={value} data-kind={value}>
          <input type="radio" name={group} value={value} checked={kind === value}
            onChange={() => onChange(search, value)} />
          {value === 'all' ? '全部' : workItemKindLabel(value)}
        </label>
      ))}
    </div>
    <output className="board-filter-count" aria-live="polite">
      {count !== undefined && <>{count}<span> / {total} 项</span></>}
    </output>
  </div>
}
