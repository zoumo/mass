import WorkbenchLink from './WorkbenchLink'
import { stateLabel } from '../workbench'
import { observerHome, viewHref } from './observer'
import StructuredContent, { type StructuredBody } from './StructuredContent'

const actions: Record<string, string> = {
  routed_message: '投往 Issue', ticket_created: '创建 Ticket',
  ticket_session_started: '启动 Ticket Session', ticket_session_update: '发送指令',
  context_supplement: '补充上下文', ticket_reply: 'Ticket 回复', ticket_completed: '验收 Ticket',
  ticket_blocked: '阻塞 Ticket', ticket_canceled: '取消 Ticket', ticket_reopened: '重开 Ticket',
  issue_retitled: '修改标题', issue_summary_updated: '更新摘要', issue_completed: '完成 Issue',
  issue_blocked: '标记 Issue 受阻', issue_unblocked: '解除 Issue 阻塞',
  issue_canceled: '取消 Issue', issue_reopened: '重开 Issue', pull_request_registered: '登记 PR',
  reply_reminder: '提醒回复',
  ticket_execution_unconfirmed: 'Ticket 执行未确认',
  binding_recovered: '恢复会话', outbox_failed: '外部回复失败',
}

const boardActions: Record<string, string> = {
  issue_blocked: '看板阻塞 Issue', issue_unblocked: '看板解除 Issue 阻塞', issue_reopened: '看板重开 Issue',
  issue_completed: '看板完成 Issue', issue_canceled: '看板取消 Issue',
  ticket_activated: '看板激活 Ticket', ticket_blocked: '看板阻塞 Ticket', ticket_reopened: '看板重开 Ticket',
  ticket_completed: '看板完成 Ticket', ticket_canceled: '看板取消 Ticket',
}

export function boardAction(kind: string, sender: string) {
  return sender === 'core' && Object.hasOwn(boardActions, kind) ? boardActions[kind] : undefined
}

export function eventAction(kind?: string, sender?: string) {
  const action = boardAction(kind || '', sender || '')
  if (action) return action
  if (kind === 'route_request') {
    if (sender === 'issue') return 'Issue 退回'
    if (sender === 'core') return 'Core 请求路由'
  }
  return (kind && actions[kind]) || stateLabel(kind)
}

export type EventContent = {
  content?: StructuredBody
  refs?: { kind: string; id: string }[]
}

function reference(kind: string, id: string) {
  switch (kind) {
    case 'trigger_message': return <WorkbenchLink variant="object" kind="message" href={viewHref('message', id)}>{id}</WorkbenchLink>
    case 'ticket': return <WorkbenchLink variant="object" kind="ticket" href={viewHref('ticket', id)}>{id}</WorkbenchLink>
    case 'internal_event': return <WorkbenchLink kind="event" href={observerHome + '?' + new URLSearchParams({ view: 'internal-events', id })}>{id}</WorkbenchLink>
    case 'outbox': return <WorkbenchLink kind="outbox" href={observerHome + '?' + new URLSearchParams({ view: 'outbox', id })}>{id}</WorkbenchLink>
    default: return id
  }
}

export default function EventFacts({ event }: { event: EventContent }) {
  return <>
    {event.content && <StructuredContent content={event.content}/>}
    {!!event.refs?.length && <ul>{event.refs.map(({kind, id}, index) => {
      return <li key={kind + '/' + id + '/' + index}>{kind === 'pull_request' ? 'PR' : kind} · {reference(kind, id)}</li>
    })}</ul>}
  </>
}
