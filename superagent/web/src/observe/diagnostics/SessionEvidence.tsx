import { eventStatusLabel, stateLabel } from '../../workbench'
import BindingConfigurationFields from '../BindingConfigurationFields'
import SessionPreview from './SessionPreview'
import { identity, reminderBasis, type RecordProps, type Kind } from './records'

export default function SessionEvidence({ kind, detail, navigate }: RecordProps) {
  const isBinding = kind === 'session-bindings'
  const isTicketBinding = isBinding && detail.role === 'ticket'
  const { close, recovery } = detail
  const showRecord = (view: Kind, id: string) => navigate(view, '', undefined, id)
  return (
    <>
      {isBinding && (
        <dl>
          <dt>角色</dt>
          <dd>{stateLabel(detail.role)}</dd>
          <dt>准备状态</dt>
          <dd>{stateLabel(detail.state)}</dd>
          <dt>MASS Session</dt>
          <dd>{detail.sessionId || '尚未准备'}</dd>
          {detail.runtimeRef && detail.config && detail.configRevision != null &&
            <BindingConfigurationFields binding={{ runtimeRef: detail.runtimeRef, config: detail.config,
              configRevision: detail.configRevision, configChange: detail.configChange }}/>}
          <dt>工作目录</dt>
          <dd>{detail.workspace}</dd>
          {detail.retiredAt && <><dt>停用时间</dt><dd>{detail.retiredAt}</dd></>}
        </dl>
      )}
      {isTicketBinding && (
        <dl>
          {detail.startup && <><dt>启动输入</dt><dd>{eventStatusLabel(detail.startup.status)}</dd></>}
          <dt>回复提醒</dt>
          <dd>
            {reminderBasis[String(detail.reminderEligibility)] || '未知'}
            {detail.reminder && ' · ' + eventStatusLabel(detail.reminder.status)}
          </dd>
        </dl>
      )}
      {detail.stop && (
        <dl data-testid="stop-evidence">
          <dt>停止请求</dt>
          <dd>
            {detail.stop.requestedAt} · {stateLabel(detail.stop.status)}
          </dd>
          {detail.stop.receipt && (
            <>
              <dt>停止回执</dt>
              <dd>
                {stateLabel(detail.stop.receipt.result)}
              </dd>
            </>
          )}
          {detail.stop.errorCode && (
            <>
              <dt>停止错误</dt>
              <dd>{detail.stop.errorCode}</dd>
            </>
          )}
          {detail.stop.observation && (
            <>
              <dt>Session 实时观测</dt>
              <dd>
                {stateLabel(detail.stop.observation.state)} · {detail.stop.observation.at}{' '}
                {detail.stop.observation.stopReason}
              </dd>
            </>
          )}
          {detail.stop.observationGap && (
            <>
              <dt>观测中断</dt>
              <dd>{detail.stop.observationGap}</dd>
            </>
          )}
        </dl>
      )}
      {close && (
        <dl data-testid="release-evidence">
          <dt>Session 已确认释放</dt>
          <dd>
            {close.method} · {close.at}
          </dd>
        </dl>
      )}
      {recovery && (
        <dl data-testid="recovery-evidence">
          <dt>恢复状态</dt>
          <dd>{stateLabel(recovery.status)} · {recovery.mode}</dd>
          <dt>请求恢复时间</dt>
          <dd>{recovery.createdAt}</dd>
          {recovery.completedAt && <><dt>恢复完成时间</dt><dd>{recovery.completedAt}</dd></>}
          {recovery.lastError && <><dt>恢复错误</dt><dd>{recovery.lastError}</dd></>}
        </dl>
      )}
      {recovery?.replacementSessionBindingId && (
        <button onClick={() => showRecord('session-bindings', recovery.replacementSessionBindingId!)} type="button">
          查看恢复后的会话绑定
        </button>
      )}
      {detail.previousSessionBindingId && (
        <button onClick={() => showRecord('session-bindings', detail.previousSessionBindingId!)} type="button">
          查看上一个会话绑定
        </button>
      )}
      {isTicketBinding && detail.startEventId && (
        <button onClick={() => showRecord('internal-events', detail.startEventId!)} type="button">
          启动事件
        </button>
      )}
      {isTicketBinding && detail.reminderEventId && (
        <button onClick={() => showRecord('internal-events', detail.reminderEventId!)} type="button">
          提醒事件
        </button>
      )}
      {isTicketBinding && detail.ticketId && (
        <button onClick={() => showRecord('tickets', String(detail.ticketId))} type="button">
          此 Ticket 的事件历史
        </button>
      )}
      {isBinding && (detail.sessionId && detail.sessionUid
        ? <SessionPreview key={identity(detail) + ':' + detail.sessionUid} sessionBindingId={identity(detail)}/>
        : <p>{detail.state === 'unassigned' ? '首次派发后启动 Session。' : '核心服务记录 Session 标识后，即可查看历史。'}</p>)}
    </>
  )
}
