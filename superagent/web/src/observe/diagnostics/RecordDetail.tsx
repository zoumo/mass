import { useState } from 'react'
import { Button } from '../../components/ui/button'
import EventFacts, { eventAction } from '../EventFacts'
import { StatusToken } from '../WorkItemPresentation'
import { TraceLink } from '../TraceLinks'
import ExecutionProfileFields from '../ExecutionProfileFields'
import StructuredContent, { MarkdownBody, MarkdownText } from '../StructuredContent'
import { eventStatusLabel, messageBody, messageText, stateLabel } from '../../workbench'
import SessionEvidence from './SessionEvidence'
import ChannelEvidence from './ChannelEvidence'
import { identity, replyLabel, type RecordProps, type Kind } from './records'
import { contextFromRecord, currentPath, contextHref, ObjectContextBreadcrumb } from '../ObjectContext'

function TraceID({ traceId, phase, at }: { traceId: string; phase: string; at?: string }) {
  const [result, setResult] = useState('')
  async function copy() {
    try {
      await navigator.clipboard.writeText(traceId)
      setResult('已复制')
    } catch {
      setResult('复制失败')
    }
  }
  return (
    <li>
      {phase} · <TraceLink id={traceId} at={at}/>
      <Button type="button" variant="ghost" size="sm" onClick={copy}>
        <span aria-live="polite">{result || '复制 Trace ID'}</span>
      </Button>
    </li>
  )
}

export default function RecordDetail({ kind, detail, navigate }: RecordProps) {
  const showRecord = (view: Kind, id: string) => navigate(view, '', undefined, id)
  const showThread = (threadId: string) => showRecord('threads', threadId)
  const body = kind === 'messages' ? messageBody(detail) : detail.text
  const context = contextFromRecord(detail)
  const filter: Record<string, string> = {}
  if (detail.threadId) filter.threadId = String(detail.threadId)
  else if (detail.messageId) filter.messageId = String(detail.messageId)
  const contextLinks = <div className="record-context-links">
    {context.issueId && <a href={contextHref('issue', context.issueId, filter, currentPath())}>在 Issue 视角打开</a>}
    {context.ticketId && <a href={contextHref('ticket', context.ticketId, { ...filter, issueId: context.issueId || '' }, currentPath())}>在 Ticket 视角打开</a>}
    {context.sessionBindingId && <a href={contextHref('sessions', context.sessionBindingId, {
      ...filter, issueId: context.issueId || '', ticketId: context.ticketId || '',
    }, currentPath())}>在 Sessions 中打开</a>}
  </div>
  return (
    <>
      {(kind === 'messages' || kind === 'internal-events') && <ObjectContextBreadcrumb
        context={context}
        current={{ kind: kind === 'messages' ? 'message' : 'event', id: identity(detail), label: kind === 'messages' ? 'Message' : 'Internal Event' }}
        filters={filter}
        returnTo={currentPath()}/>}
      {contextLinks}
      {(kind === 'issues' || kind === 'tickets') && detail.status ? (
        <StatusToken compact status={detail.status}/>
      ) : kind !== 'session-bindings' && (detail.acceptance || detail.status || detail.state) && (
        <span className="record-state">
          {kind === 'outbox'
            ? replyLabel(String(detail.status))
            : kind === 'internal-events'
              ? eventStatusLabel(detail.status)
              : stateLabel(String(detail.acceptance || detail.status || detail.state))}
        </span>
      )}
      {detail.title && <h2>{detail.title}</h2>}
      {detail.reason && <p>{detail.reason}</p>}
      {detail.lastError && <p role="status">{detail.lastError}</p>}
      {kind === 'outbox' && detail.content && typeof detail.content !== 'string' && <StructuredContent content={detail.content} />}
      {kind === 'messages' && body && <MarkdownBody key={identity(detail)} text={messageText(detail)} fallback={body} testId="message-body"/>}
      {kind !== 'messages' && body && (
        <pre className="body-text" data-testid="message-body">
          {body}
        </pre>
      )}
      <dl>
        <dt>记录标识</dt>
        <dd>{identity(detail)}</dd>
        {detail.source && <dt>来源</dt>}
        {detail.source && <dd>{detail.source}</dd>}
        {detail.receivedAt && <dt>接收时间</dt>}
        {detail.receivedAt && <dd>{detail.receivedAt}</dd>}
      </dl>
      {!!detail.traceAssociations?.length && (
        <section>
          <h2>关联 Trace</h2>
          <ul>
            {detail.traceAssociations.map((association) => (
              <TraceID key={association.phase + '/' + association.traceId} {...association} at={detail.createdAt || detail.receivedAt} />
            ))}
          </ul>
        </section>
      )}
      {detail.observationGap && <p>观测中断 · {detail.observationGap}</p>}
      {detail.threadId && (
        <button
          onClick={() => showThread(String(detail.threadId))}
          type="button"
        >{`查看线程 ${detail.threadId}`}</button>
      )}
      <ChannelEvidence kind={kind} detail={detail} navigate={navigate} />
      {detail.issueId && (
        <button
          onClick={() => showRecord('issues', String(detail.issueId))}
          type="button"
        >{`查看 Issue ${detail.issueId}`}</button>
      )}
      {detail.sessionBindingId && (
        <button onClick={() => showRecord('session-bindings', String(detail.sessionBindingId))} type="button">
          查看 SessionBinding
        </button>
      )}
      {kind === 'issues' && (
        <>

          <dl>
            <dt>工作目录</dt>
            <dd>{detail.workspace}</dd>
          </dl>
        </>
      )}
      {kind === 'internal-events' && detail.messageId && (
        <button onClick={() => showRecord('messages', detail.messageId!)} type="button">
          查看来源消息
        </button>
      )}
      {kind === 'issues' && (
        <button onClick={() => navigate('tickets', identity(detail), 'issueId')} type="button">
          查看 Issue 下的 Ticket
        </button>
      )}
      {detail.ticketId && (
        <button onClick={() => showRecord('tickets', String(detail.ticketId))} type="button">
          查看 Ticket
        </button>
      )}
      {detail.summary && <StructuredContent content={detail.summary}/>}
      {detail.statusContent && <StructuredContent content={detail.statusContent}/>}
      {kind === 'internal-events' && <>
        <h2>{eventAction(detail.kind, detail.sender?.kind)}</h2>
        <EventFacts event={{content:typeof detail.content === 'object' ? detail.content : undefined,refs:detail.refs}}/>
        {typeof detail.internal_info === 'string' && <section><h2>路由依据</h2><MarkdownText text={detail.internal_info}/></section>}
      </>}
      {kind === 'tickets' && (
        <>
          <dl>
            <dt>工作目录</dt>
            <dd>{detail.workspace}</dd>
            <dt>Ticket 版本</dt>
            <dd>{detail.revision}</dd>
            {detail.executionProfile && <ExecutionProfileFields profile={detail.executionProfile}/>}
            <dt>Ticket Session</dt>
            <dd>
              {detail.currentSessionBindingId ? stateLabel(detail.ticketSession?.state) : '当前没有会话'}
              {detail.ticketSession?.observedAt && <span> · {detail.ticketSession.observedAt}</span>}
              {detail.ticketSession?.observationGap && <span> · {detail.ticketSession.observationGap}</span>}
            </dd>
          </dl>
          {detail.currentSessionBindingId && (
            <button onClick={() => showRecord('session-bindings', detail.currentSessionBindingId!)} type="button">
              当前会话
            </button>
          )}
          <button onClick={() => navigate('session-bindings', identity(detail), 'ticketId')} type="button">
            会话绑定历史
          </button>
          <button onClick={() => navigate('internal-events', identity(detail), 'ticketId')} type="button">事件历史</button>
        </>
      )}
      <SessionEvidence kind={kind} detail={detail} navigate={navigate} />
      {kind === 'internal-events' && (
        <pre data-testid="routing-record">{JSON.stringify(detail, null, 2)}</pre>
      )}
      {kind !== 'internal-events' && (
        <details>
          <summary>原始字段和引用</summary>
          <pre>{JSON.stringify(detail, null, 2)}</pre>
        </details>
      )}
    </>
  )
}
