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
  reply_reminder: '提醒回复', ticket_reply_missing: 'Ticket 缺少回复',
  ticket_execution_unconfirmed: 'Ticket 执行未确认', ticket_session_lost: 'Ticket 会话丢失',
  binding_recovered: '恢复会话', outbox_failed: '外部回复失败',
}

export function eventAction(kind?: string, sender?: string) {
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

function refLink(kind: string, id: string) {
  switch (kind) {
    case 'trigger_message': return viewHref('message', id)
    case 'ticket': return viewHref('ticket', id)
    case 'internal_event': return observerHome + '?' + new URLSearchParams({view: 'internal-events', id})
    case 'outbox': return observerHome + '?' + new URLSearchParams({view: 'outbox', id})
  }
}

export default function EventFacts({ event }: { event: EventContent }) {
  return <>
    {event.content && <StructuredContent content={event.content}/>}
    {!!event.refs?.length && <ul>{event.refs.map(({kind, id}, index) => {
      const href = refLink(kind, id)
      return <li key={kind + '/' + id + '/' + index}>{kind === 'pull_request' ? 'PR' : kind} · {href ? <a href={href}>{id}</a> : id}</li>
    })}</ul>}
  </>
}
