import type { ReactNode } from 'react'
import {
  Boxes, ChartNoAxesColumn, ChevronRight, CircleDot, FileText, GitBranch, Inbox,
  ListTree, Mail, MessagesSquare, SquareTerminal, Workflow,
} from 'lucide-react'
import './links.css'

const icons = {
  issue: Boxes, ticket: CircleDot, message: Mail, session: SquareTerminal,
  router: GitBranch, path: Workflow, thread: MessagesSquare, outbox: Inbox,
  metrics: ChartNoAxesColumn, record: ListTree, event: FileText,
}

type LinkProps = {
  kind: keyof typeof icons
  href: string
  children: ReactNode
  variant?: 'auxiliary' | 'object' | 'resource'
  label?: string
}

export default function WorkbenchLink({ kind, href, children, variant = 'auxiliary', label }: LinkProps) {
  const Icon = icons[kind]
  return <a className={'workbench-link link-' + variant} data-kind={kind} href={href} aria-label={label}>
    <Icon size={14} aria-hidden="true"/>
    <span>{children}</span>
    {variant === 'resource' && <ChevronRight size={14} aria-hidden="true"/>}
  </a>
}
