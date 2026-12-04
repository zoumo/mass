import { useState } from 'react'
import { Button } from '../../components/ui/button'
import { reportHref } from '../observer'
import { TraceLink } from '../TraceLinks'
import ExecutionProfileFields from '../ExecutionProfileFields'
import StructuredContent from '../StructuredContent'
import { eventStatusLabel, messageBody, stateLabel } from '../../workbench'
import SessionEvidence from './SessionEvidence'
import ChannelEvidence from './ChannelEvidence'
import { identity, replyLabel, type RecordProps, type Kind } from './records'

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
  return (
    <>
      {kind !== 'session-bindings' && (detail.acceptance || detail.status || detail.state) && (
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
      {(kind === 'outbox' || kind === 'internal-events') && detail.content && typeof detail.content !== 'string' && <StructuredContent content={detail.content} />}
      {body && (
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
          {detail.description && <p>{detail.description}</p>}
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
      {(detail.cancellation || detail.reopening) && (
        <dl data-testid="lifecycle-history">
          {detail.cancellation && (
            <>
              <dt>取消</dt>
              <dd>
                {detail.cancellation.reason} · {detail.cancellation.at}
              </dd>
            </>
          )}
          {detail.reopening && (
            <>
              <dt>重开</dt>
              <dd>
                {detail.reopening.reason} · {detail.reopening.at}
              </dd>
            </>
          )}
        </dl>
      )}
      {kind === 'issues' && detail.cancellation?.sessionBindingId && detail.cancellation.sessionBindingId !== detail.sessionBindingId && (
        <button onClick={() => showRecord('session-bindings', detail.cancellation!.sessionBindingId)} type="button">
          已停用的 Issue Session
        </button>
      )}
      {kind === 'issues' && detail.goal && <p>{detail.goal}</p>}
      {kind === 'tickets' && (
        <>
          <h2>目标</h2>
          <pre className="body-text">{detail.goal}</pre>
          <dl>
            <dt>工作目录</dt>
            <dd>{detail.workspace}</dd>
            <dt>Ticket 版本</dt>
            <dd>{detail.revision}</dd>
            <dt>目标版本</dt>
            <dd>{detail.goalRevision}</dd>
            {detail.executionProfile && <ExecutionProfileFields profile={detail.executionProfile}/>}
            <dt>Ticket Session</dt>
            <dd>
              {detail.currentSessionBindingId ? stateLabel(detail.ticketSession?.state) : '当前没有会话'}
              {detail.ticketSession?.observedAt && <span> · {detail.ticketSession.observedAt}</span>}
              {detail.ticketSession?.observationGap && <span> · {detail.ticketSession.observationGap}</span>}
            </dd>
            <dt>最近一次目标变更通知</dt>
            {detail.latestRequirementsNotification && (
              <dd>
                {eventStatusLabel(detail.latestRequirementsNotification.status)} · 目标版本{' '}
                {detail.latestRequirementsNotification.revision}
                <button
                  onClick={() =>
                    showRecord('internal-events', identity(detail.latestRequirementsNotification!))
                  }
                  type="button"
                >
                  通知事件
                </button>
              </dd>
            )}
            {!detail.latestRequirementsNotification && <dd>None</dd>}
          </dl>
          {!!detail.resolvedBlockers?.length && (
            <>
              <h2>已解除的阻塞</h2>
              <ul>
                {detail.resolvedBlockers.map((blocker) => (
                  <li key={blocker.id}>
                    {blocker.reason} · {blocker.resolution?.reason} · {blocker.resolution?.at}
                    {blocker.resolution?.messageId && (
                      <button onClick={() => showRecord('messages', blocker.resolution!.messageId!)} type="button">
                        查看解除依据
                      </button>
                    )}
                  </li>
                ))}
              </ul>
            </>
          )}
          {!!detail.blockers?.length && (
            <>
              <h2>受阻原因</h2>
              <ul>
                {detail.blockers.map((blocker) => (
                  <li key={blocker.id}>
                    <strong>{blocker.kind === 'human' ? '等待人工处理' : '依赖的 Ticket'}</strong>· {blocker.reason}
                    {blocker.dependencyTicketId && (
                      <button
                        onClick={() => showRecord('tickets', blocker.dependencyTicketId!)}
                        type="button"
                      >{`查看依赖的 Ticket ${blocker.dependencyTicketId}`}</button>
                    )}
                  </li>
                ))}
              </ul>
            </>
          )}
        </>
      )}
      {!!(kind === 'tickets' && detail.materials?.length) && (
        <>
          <h2>材料</h2>
          <ul>
            {detail.materials.map((material, index) => (
              <li key={index}>
                {material.messageId && (
                  <button onClick={() => showRecord('messages', material.messageId!)} type="button">
                    {material.label || material.messageId}
                  </button>
                )}
                {!material.messageId && (
                  <span>
                    {material.label ? material.label + ' · ' : ''}
                    {material.uri}
                  </span>
                )}
              </li>
            ))}
          </ul>
        </>
      )}
      {kind === 'tickets' && (
        <>
          {detail.currentSessionBindingId && (
            <button onClick={() => showRecord('session-bindings', detail.currentSessionBindingId!)} type="button">
              当前会话
            </button>
          )}
          <button onClick={() => navigate('session-bindings', identity(detail), 'ticketId')} type="button">
            会话绑定历史
          </button>
          <h2>报告历史</h2>
          {detail.reports?.length ? <ol>
            {detail.reports.map(report => <li key={report.id}>
              <a href={reportHref(identity(detail), report.id)}>{report.summary}</a> · {report.current ? '当前报告' : '历史报告'}
            </li>)}
          </ol> : <p>暂无报告。</p>}
        </>
      )}
      <SessionEvidence kind={kind} detail={detail} navigate={navigate} />
      {kind === 'reports' && (
        <>
          <h2>{detail.summary}</h2>
          <p>
            {stateLabel(detail.kind)} · {detail.createdAt}
            {!!detail.goalRevision && <span> · 目标版本 {detail.goalRevision}</span>}
            <span> · {detail.current ? '当前报告' : '历史报告'}</span>
          </p>
          {detail.details && <pre className="body-text">{detail.details}</pre>}
          {!!detail.evidence?.length && <h3>证据</h3>}
          {!!detail.evidence?.length && (
            <ul>
              {detail.evidence.map((ref, index) => (
                <li key={index}>{ref}</li>
              ))}
            </ul>
          )}
          {!!detail.questions?.length && <h3>待确认问题</h3>}
          {!!detail.questions?.length && (
            <ul>
              {detail.questions.map((question, index) => (
                <li key={index}>{question}</li>
              ))}
            </ul>
          )}
          <button onClick={() => showRecord('internal-events', String(detail.eventId))} type="button">
            Issue 通知
          </button>
        </>
      )}
      {detail.completion && (
        <>
          <h2>业务验收</h2>
          <p>{detail.completion.reason}</p>
          <p>{detail.completion.completedAt}</p>
          <ul>
            {detail.completion.evidence.map((ref, index) => (
              <li key={index}>{ref}</li>
            ))}
          </ul>
        </>
      )}
      {kind === 'internal-events' && detail.sender?.session_binding_id && (
        <button onClick={() => showRecord('session-bindings', detail.sender!.session_binding_id!)} type="button">
          查看发送会话
        </button>
      )}
      {kind === 'internal-events' && detail.recipient?.session_binding_id && (
        <button onClick={() => showRecord('session-bindings', detail.recipient!.session_binding_id!)} type="button">
          查看接收会话
        </button>
      )}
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
