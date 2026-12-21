import type { ReactNode } from 'react'
import {
  ArrowUpRight, Boxes, ChartNoAxesColumn, ChevronRight, CircleDot, ClipboardList, FileText,
  GitBranch, GitPullRequest, Inbox, ListTree, Mail, MessagesSquare, SquareTerminal, Workflow,
} from 'lucide-react'
import './links.css'

const icons = {
  issue: Boxes, ticket: CircleDot, message: Mail, session: SquareTerminal,
  router: GitBranch, path: Workflow, thread: MessagesSquare, outbox: Inbox,
  metrics: ChartNoAxesColumn, trace: ListTree, record: ClipboardList, event: FileText,
  pullRequest: GitPullRequest,
}

type LinkProps = {
  kind: keyof typeof icons
  href: string
  children: ReactNode
  variant?: 'auxiliary' | 'object' | 'resource'
  label?: string
  title?: string
}

export default function WorkbenchLink({ kind, href, children, variant = 'auxiliary', label, title }: LinkProps) {
  const Icon = icons[kind]
  const Arrow = kind === 'pullRequest' ? ArrowUpRight : ChevronRight
  return <a className={'workbench-link link-' + variant} data-kind={kind} href={href} aria-label={label} title={title}>
    <Icon size={14} aria-hidden="true"/>
    <span>{children}</span>
    {variant === 'resource' && <Arrow size={14} aria-hidden="true"/>}
  </a>
}
