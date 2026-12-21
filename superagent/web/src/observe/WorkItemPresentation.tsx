import { AlertTriangle, CheckCircle2, CircleDot, CircleHelp, Clock3, Moon, Pause, Ticket, type LucideIcon } from 'lucide-react'
import { useEffect, useState } from 'react'
import { statusToken, workItemKindLabel, type StatusTone, type WorkItemKind } from '../workbench'
import './workbench-tokens.css'

const toneIcons: Record<StatusTone, LucideIcon> = {
  neutral: CircleHelp,
  active: Clock3,
  success: CheckCircle2,
  warning: Pause,
  danger: AlertTriangle,
  muted: CircleDot,
}

export function StatusLabel({ status }: { status?: string }) {
  return <span className="workbench-status-label">{statusToken(status).label}</span>
}

export function StatusToken({ status, compact = false }: { status?: string; compact?: boolean }) {
  const token = statusToken(status)
  const Icon = toneIcons[token.tone]
  return <span className={'workbench-status workbench-status-' + token.tone} data-status={token.key}>
    <Icon size={compact ? 12 : 14} aria-hidden="true" />
    <StatusLabel status={status} />
  </span>
}

export function TypeLabel({ kind }: { kind: WorkItemKind }) {
  return <span className={'workbench-type workbench-type-' + kind} data-kind={kind}>{workItemKindLabel(kind)}</span>
}

export type ObjectPathNode = {
  kind: WorkItemKind | 'session' | 'message' | 'event' | 'trace' | 'metrics'
  label: string
  href?: string
  id?: string
}

export function ObjectPath({ items, label = '对象路径' }: { items: ObjectPathNode[]; label?: string }) {
  const visible = items.filter(item => item.label)
  if (!visible.length) return null
  return <nav className="object-path" aria-label={label}>
    <ol>
      {visible.map((item, index) => <li key={`${item.kind}-${item.id || item.label}-${index}`}>
        {item.href && index < visible.length - 1
          ? <a href={item.href} data-object-kind={item.kind}>{item.label}</a>
          : <span data-object-kind={item.kind} aria-current={index === visible.length - 1 ? 'page' : undefined}>{item.label}</span>}
      </li>)}
    </ol>
  </nav>
}

const themeStorageKey = 'superagent-web-theme'
type ThemeName = 'b' | 'c'

function readTheme(): ThemeName {
  if (typeof document === 'undefined') return 'c'
  const value = window.localStorage.getItem(themeStorageKey)
  return value === 'b' ? 'b' : 'c'
}

export function ThemeToggle() {
  const [theme, setTheme] = useState<ThemeName>(readTheme)
  useEffect(() => {
    document.documentElement.dataset.theme = theme
    window.localStorage.setItem(themeStorageKey, theme)
  }, [theme])
  const next = theme === 'c' ? 'b' : 'c'
  return <button
    type="button"
    className="theme-toggle"
    aria-label={`切换到主题 ${next.toUpperCase()}`}
    aria-pressed={theme === 'b'}
    onClick={() => setTheme(next)}
  >
    <Moon size={14} aria-hidden="true" />
    <span>主题 {theme.toUpperCase()}</span>
  </button>
}

export function WorkItemKindIcon({ kind }: { kind: WorkItemKind }) {
  return kind === 'issue' ? <CircleDot size={14} aria-hidden="true" /> : <Ticket size={14} aria-hidden="true" />
}
