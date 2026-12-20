import { ObjectPath, type ObjectPathNode } from './WorkItemPresentation'
import { observerHome, viewHref, type Perspective } from './observer'

type Identity = { kind?: string; issue_id?: string; ticket_id?: string }

export type ContextRecord = {
  issueId?: unknown
  issueTitle?: unknown
  ticketId?: unknown
  ticketTitle?: unknown
  sessionBindingId?: unknown
  messageId?: unknown
  ownerId?: unknown
  ownerTitle?: unknown
  role?: unknown
  sender?: Identity
  recipient?: Identity
  refs?: { kind?: string; id?: string }[]
}

export type ObjectContext = {
  issueId?: string
  issueTitle?: string
  ticketId?: string
  ticketTitle?: string
  sessionBindingId?: string
  sessionTitle?: string
  sessionRole?: string
  messageId?: string
}

const text = (value: unknown) => typeof value === 'string' && value ? value : undefined

function identityId(identity: Identity | undefined, kind: 'issue' | 'ticket') {
  if (!identity || identity.kind !== kind) return undefined
  return text(kind === 'issue' ? identity.issue_id : identity.ticket_id)
}

export function contextFromRecord(row: ContextRecord): ObjectContext {
  const refs = row.refs || []
  const issueId = text(row.issueId)
    || identityId(row.sender, 'issue')
    || identityId(row.recipient, 'issue')
    || refs.find(ref => ref.kind === 'issue')?.id
  const ticketId = text(row.ticketId)
    || identityId(row.sender, 'ticket')
    || identityId(row.recipient, 'ticket')
    || refs.find(ref => ref.kind === 'ticket')?.id
  const sessionBindingId = text(row.sessionBindingId)
  const messageId = text(row.messageId)
  const role = text(row.role)
  const ownerId = text(row.ownerId)
  return {
    issueId,
    issueTitle: text(row.issueTitle),
    ticketId,
    ticketTitle: text(row.ticketTitle),
    sessionBindingId,
    sessionTitle: text(row.ownerTitle) || (role && ownerId ? role + ' Session' : undefined),
    sessionRole: role,
    messageId,
  }
}

export function contextHref(view: Perspective, id: string, filters: Record<string, string> = {}, returnTo = '') {
  const next = { ...filters }
  if (returnTo) next.returnTo = returnTo
  return viewHref(view, id, next)
}

export function currentPath() {
  return location.pathname + location.search
}

export function ObjectContextBreadcrumb({
  context,
  current,
  filters = {},
  returnTo = '',
}: {
  context: ObjectContext
  current: { kind: ObjectPathNode['kind']; label: string; id?: string }
  filters?: Record<string, string>
  returnTo?: string
}) {
  const items: ObjectPathNode[] = []
  if (context.issueId) items.push({
    kind: 'issue', id: context.issueId, label: context.issueTitle || context.issueId,
    href: contextHref('issue', context.issueId, filters, returnTo),
  })
  if (context.ticketId) items.push({
    kind: 'ticket', id: context.ticketId, label: context.ticketTitle || context.ticketId,
    href: contextHref('ticket', context.ticketId, { ...filters, issueId: context.issueId || '' }, returnTo),
  })
  if (context.sessionBindingId) items.push({
    kind: 'session', id: context.sessionBindingId,
    label: context.sessionTitle || (context.sessionRole ? context.sessionRole + ' Session' : context.sessionBindingId),
    href: contextHref('sessions', context.sessionBindingId, {
      ...filters, issueId: context.issueId || '', ticketId: context.ticketId || '',
    }, returnTo || currentPath()),
  })
  items.push({ ...current, href: undefined })
  return <ObjectPath items={items} />
}

export function recordViewHref(view: string, id: string, filters: Record<string, string> = {}) {
  return observerHome + '?' + new URLSearchParams({ view, id, ...filters })
}
