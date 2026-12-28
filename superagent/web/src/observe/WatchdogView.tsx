import { useEffect, useState } from 'react'
import WorkbenchLink from './WorkbenchLink'
import { formatTime } from '../workbench'
import { useRefresh, viewHref } from './observer'
import './watchdog.css'

const statuses = {
  finding: '有发现',
  no_finding: '无发现',
  incomplete: '巡检未完成',
}

const reasons: Record<string, string> = {
  suspected_missed_acceptance: '疑似漏验收',
  no_candidate: '没有待巡检的 回复',
  normal_waiting: '回复 正在正常等待验收',
  insufficient_evidence: '证据不足',
  evidence_unavailable: 'Core 巡检证据不可用',
  invalid_endpoint: 'Core 地址无效',
  agent_failed: '巡检 Session 执行失败',
  invalid_output: '巡检 Session 的输出无效',
  timed_out: '巡检超时',
  canceled: '巡检已取消',
  release_unconfirmed: '巡检 Session 的退出尚未确认',
}

type Check = {
  observedAt: string
  status: keyof typeof statuses
  reason: string
  releaseUnconfirmed?: boolean
  issueId?: string
  ticketId?: string
  judgment?: string
  recommendation?: string
}

type Status = { enabled: boolean; state: string; observation?: { latest?: Check } }

let managementCredential = ''

export default function WatchdogView() {
  const { online, revision } = useRefresh()
  const [token, setToken] = useState(managementCredential)
  const [draft, setDraft] = useState('')
  const [record, setRecord] = useState<Status>()
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState('')
  useEffect(() => {
    if (!online || !token) return
    const controller = new AbortController()
    setLoading(true)
    fetch('/apis/supervisor/v1/components/watchdog/status', {
      signal: controller.signal, headers: { Authorization: 'Bearer ' + token },
      cache: 'no-store', redirect: 'error', credentials: 'omit',
    }).then(async response => {
      if (response.status === 404) return { enabled: false, state: 'stopped' }
      if (!response.ok) throw new Error('HTTP ' + response.status)
      return response.json() as Promise<Status>
    }).then(data => {
      if (controller.signal.aborted) return
      setRecord(data)
      setError('')
    }).catch(reason => {
      if (!controller.signal.aborted) setError(reason instanceof Error ? reason.message : '无法连接 Supervisor')
    }).finally(() => {
      if (!controller.signal.aborted) setLoading(false)
    })
    return () => controller.abort()
  }, [online, revision, token])

  const latest = record?.observation?.latest
  return <>
    <form onSubmit={event => {
      event.preventDefault()
      managementCredential = draft.trim()
      setToken(managementCredential)
      setDraft('')
      setRecord(undefined)
      setError('')
    }}>
      <label>Supervisor 管理凭据 <input type="password" autoComplete="off" value={draft} onChange={event => setDraft(event.target.value)} /></label>
      <button type="submit" disabled={!draft.trim()}>连接</button>
      {token && <button type="button" onClick={() => {
        managementCredential = ''
        setToken('')
        setRecord(undefined)
        setError('')
        setLoading(false)
      }}>断开</button>}
    </form>
    {!token && <p className="empty">输入当前部署的管理凭据以读取巡检结果。</p>}
    {loading && !record && <p className="empty" role="status">正在读取巡检结果…</p>}
    {error && <p className="read-error" role="alert">
      巡检结果读取失败 · {error}{record && ' · 快照已过时'}
    </p>}
    {record && <p className="panel empty" role="status">
      {!record.enabled ? 'Watchdog 尚未启用。' : record.state !== 'ready' ? 'Watchdog 未就绪。'
        : latest ? 'Watchdog 正在运行。' : 'Watchdog 正在运行，等待首轮巡检完成。'}
    </p>}
    {latest && <section className="panel watchdog-check" aria-labelledby="watchdog-latest">
      <header className="panel-heading">
        <div className="panel-title"><h2 id="watchdog-latest">最近一次巡检</h2></div>
        <span className="watchdog-status" data-status={latest.status}>{statuses[latest.status] ?? latest.status}</span>
      </header>
      <dl className="watchdog-facts">
        <div>
          <dt>巡检时间</dt>
          <dd><time dateTime={latest.observedAt} title={latest.observedAt}>{formatTime(latest.observedAt)}</time></dd>
        </div>
        <div><dt>结果</dt><dd>{reasons[latest.reason] ?? latest.reason}</dd></div>
        {latest.releaseUnconfirmed && latest.reason !== 'release_unconfirmed' && <div>
          <dt>进程回收</dt><dd>{reasons.release_unconfirmed}</dd>
        </div>}
        {latest.judgment && <div>
          <dt>{latest.status === 'finding' ? '发现' : '判断'}</dt>
          <dd>{latest.judgment}</dd>
        </div>}
        {latest.recommendation && <div><dt>建议</dt><dd>{latest.recommendation}</dd></div>}
      </dl>
      {(latest.issueId || latest.ticketId) && <footer className="watchdog-links">
        {latest.issueId && <WorkbenchLink kind="issue" label="查看 Issue" href={viewHref('issue', latest.issueId)}>Issue</WorkbenchLink>}
        {latest.ticketId && <WorkbenchLink kind="ticket" label="查看 Ticket" href={viewHref('ticket', latest.ticketId)}>Ticket</WorkbenchLink>}
      </footer>}
    </section>}
  </>
}
