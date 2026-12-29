import { memo, useMemo, useState, type ReactNode } from 'react'
import { cjk } from '@streamdown/cjk'
import { defaultUrlTransform } from 'react-markdown'
import { Streamdown, type Components } from 'streamdown/core'
import {
  Activity, ArrowRight, ArrowUpRight, Bot, Brain, ChevronRight, CircleAlert, CircleCheck, Clock3, Gauge, Info, ListTree,
  MessageSquareDashed, Radio, ShieldQuestion, SlidersHorizontal, SquareTerminal, Terminal, UserRound, Workflow, type LucideIcon,
} from 'lucide-react'
import { Button } from '../../components/ui/button'
import { MarkdownBody, MarkdownText, markdownElements } from '../StructuredContent'
import { streamingOptions } from '../markdownPreview'
import { conversationRows, correlationKey, eventLabels, eventSource, list, record, recordKey, text, workLabels, type indexEvents, type SessionEvent } from './protocol'

const clock = new Intl.DateTimeFormat('zh-CN', { timeStyle: 'medium', hourCycle: 'h23' })
const imageTypes = ['image/png', 'image/jpeg', 'image/gif', 'image/webp', 'image/avif']
const audioTypes = ['audio/wav', 'audio/mpeg', 'audio/ogg', 'audio/mp4', 'audio/webm', 'audio/flac']
const stopLabels: Record<string, string> = { end_turn: '本轮结束', completed: '本轮结束', cancelled: '已取消', interrupted: '已中断' }
const outcomeLabels: Record<string, string> = { answered: '已回答', completed: '已完成', cancelled: '已取消', expired: '已过期', failed: '失败' }
const toolLabels: Record<string, string> = { pending: '待执行', in_progress: '执行中', completed: '已完成', failed: '失败', declined: '已拒绝' }

const eventStyles: Record<string, { icon: LucideIcon; tone: string }> = {
  'user.message': { icon: UserRound, tone: 'user' },
  'agent.message': { icon: Bot, tone: 'reply' },
  'agent.message_chunk': { icon: MessageSquareDashed, tone: 'reply-stream' },
  'agent.thinking': { icon: Brain, tone: 'thinking' },
  'agent.thinking_chunk': { icon: Radio, tone: 'thinking-stream' },
  'agent.tool_call': { icon: SquareTerminal, tone: 'tool-call' },
  'agent.tool_call_chunk': { icon: Terminal, tone: 'tool-stream' },
  'agent.tool_result': { icon: CircleCheck, tone: 'tool-result' },
  'session.state_update': { icon: Activity, tone: 'state' },
  'session.error': { icon: CircleAlert, tone: 'error' },
  'session.info_update': { icon: Info, tone: 'info' },
  'session.config_option_update': { icon: SlidersHorizontal, tone: 'config' },
  'session.available_commands_update': { icon: ListTree, tone: 'commands' },
  'session.usage_update': { icon: Gauge, tone: 'usage' },
  'session.interaction_requested': { icon: ShieldQuestion, tone: 'interaction' },
  'session.interaction_closed': { icon: Workflow, tone: 'settled' },
}

export const json = (value: unknown) => JSON.stringify(value, null, 2)
const label = (dictionary: Record<string, string>, value: unknown) => dictionary[text(value)] || text(value)
const configValue = (value: unknown) => typeof value === 'boolean' ? (value ? '开启' : '关闭') : text(value)
const stateName = (value: unknown) => value === 'unknown' ? '未知' : label(workLabels, value) || '未知'
const usageCoverage: Record<string, string> = { main: '主线程', tree: '含子 Agent', native: '原生口径' }
const usageScope: Record<string, string> = { session: 'Session 累计', attachment: '本次附着累计' }

function usageBlock(value: unknown) {
  return value && typeof value === 'object' && !Array.isArray(value) ? value as Record<string, unknown> : undefined
}

function usageNumber(value: unknown, positive = false) {
  return typeof value === 'number' && Number.isFinite(value) && (positive ? value > 0 : value >= 0) ? value : undefined
}

function tokenCount(value: unknown) {
  const count = usageNumber(value)
  return count === undefined ? '' : `${count.toLocaleString('zh-CN')} tokens`
}

function UsageCost({ value }: { value: unknown }) {
  const cost = record(value)
  const amount = typeof cost.amount === 'number' || typeof cost.amount === 'string' ? String(cost.amount) : ''
  const currency = text(cost.currency)
  if (!amount || !currency) return null
  return <span>{amount} {currency}</span>
}

function UsageBlocks({ payload }: { payload: Record<string, unknown> }) {
  const context = usageBlock(payload.context)
  const turn = usageBlock(payload.turn)
  const totals = usageBlock(payload.totals)
  const blocks: ReactNode[] = []

  if (context) {
    const state = text(context.state)
    const used = usageNumber(context.usedTokens)
    const window = usageNumber(context.windowTokens, true)
    const percent = usageNumber(context.usedPercent)
    blocks.push(<div className="sc-usage-block" data-usage-block="context" key="context">
      <div className="sc-event-inline">
        <strong>上下文</strong>
        {state === 'unknown'
          ? <span className="sc-event-chip">未知</span>
          : used === undefined
            ? <span className="sc-event-chip">读数不完整</span>
            : <span>{tokenCount(used)}{window !== undefined && ` / ${tokenCount(window)}`}</span>}
        {state !== 'unknown' && percent !== undefined && percent <= 100 && <small>{percent}%</small>}
        {state !== 'unknown' && !!context.model && <code>{text(context.model)}</code>}
        {!!context.observedAt && <time dateTime={text(context.observedAt)}>{clock.format(new Date(text(context.observedAt)))}</time>}
      </div>
      {state !== 'unknown' && used !== undefined && window !== undefined &&
        <progress value={Math.min(used, window)} max={window} aria-label="上下文占用"/>}
    </div>)
  }

  if (turn) {
    blocks.push(<div className="sc-usage-block" data-usage-block="turn" key="turn">
      <div className="sc-event-inline">
        <strong>本轮</strong>
        <span>{tokenCount(turn.totalTokens) || '未提供 token 读数'}</span>
        {!!turn.coverage && <span className="sc-event-chip">{label(usageCoverage, turn.coverage)}</span>}
        {!!turn.turnId && <code>{text(turn.turnId)}</code>}
      </div>
    </div>)
  }

  if (totals) {
    const tokens = tokenCount(totals.totalTokens)
    blocks.push(<div className="sc-usage-block" data-usage-block="totals" key="totals">
      <div className="sc-event-inline">
        <strong>{label(usageScope, totals.scope) || '累计'}</strong>
        {tokens && <span>{tokens}</span>}
        {!!totals.coverage && <span className="sc-event-chip">{label(usageCoverage, totals.coverage)}</span>}
        {!!totals.cost && <UsageCost value={totals.cost}/>}
      </div>
    </div>)
  }

  return blocks.length > 0 ? <div className="sc-usage">{blocks}</div> : <small>没有可显示的用量块</small>
}

function safeURL(value: unknown) {
  try {
    const url = new URL(text(value))
    if (url.protocol === 'https:' || url.protocol === 'http:') return url.href
  } catch {
    return undefined
  }
}

const chatPlugins = { cjk }
const chatComponents: Components = {
  ...markdownElements,
  table: ({ children }) => <div className="sc-table-scroll"><table>{children}</table></div>,
}

const Content = memo(function Content({ value, textMode = 'plain', appendText = false, streaming = false }: {
  value: unknown; textMode?: 'plain' | 'markdown' | 'message'; appendText?: boolean; streaming?: boolean
}) {
  const blocks: Record<string, unknown>[] = []
  for (const block of list(value)) {
    const previous = blocks.at(-1)
    if (appendText && previous?.type === 'text' && block.type === 'text') {
      previous.text = text(previous.text) + text(block.text)
    } else {
      blocks.push({ ...block })
    }
  }
  return blocks.map((block, index) => {
    const mimeType = text(block.mimeType)
    if (block.type === 'text') {
      const body = text(block.text)
      if (textMode === 'message') return <MarkdownBody key={index} text={body}>
        <Streamdown className="markdown-text" plugins={chatPlugins} components={chatComponents}
          mode={streaming ? 'streaming' : 'static'} isAnimating={streaming} controls={false}
          remend={streaming ? streamingOptions(body) : undefined}
          skipHtml disallowedElements={['img']} urlTransform={defaultUrlTransform}>
          {body}
        </Streamdown>
      </MarkdownBody>
      if (textMode === 'markdown') return <MarkdownText key={index} text={body}/>
      return <span className="sc-text" key={index}>{body}</span>
    }
    if (block.type === 'image' && imageTypes.includes(mimeType)) return <img key={index} alt="消息图片" src={`data:${mimeType};base64,${text(block.data)}`} />
    if (block.type === 'audio' && audioTypes.includes(mimeType)) return <audio key={index} controls preload="none" src={`data:${mimeType};base64,${text(block.data)}`} />
    if (block.type === 'resource_link') {
      const href = safeURL(block.uri)
      return <p key={index}>{href ? <a className="external-link" href={href} target="_blank" rel="noreferrer">{text(block.title || block.name)}<ArrowUpRight size={14} aria-hidden="true"/></a> : <code>{text(block.name)} · {text(block.uri)}</code>}</p>
    }
    if (block.type === 'resource') {
      const resource = record(block.resource)
      return <details key={index}><summary>{text(resource.uri)}</summary>
        {typeof resource.text === 'string' ? <pre>{resource.text}</pre> : <p>内嵌二进制资源 · {text(resource.mimeType)}</p>}
      </details>
    }
    return <details key={index}><summary>{text(block.type) || '内容块'} {mimeType}</summary><pre>{json(block)}</pre></details>
  })
})

function Interaction({ event, enabled, answered, outcome, answer }: {
  event: SessionEvent; enabled: boolean; answered: boolean; outcome?: string; answer: (value: unknown) => void
}) {
  const request = record(event.payload.request)
  const [form, setForm] = useState('{}')
  const [error, setError] = useState('')
  const disabled = !enabled || answered
  const url = safeURL(request.url)
  return <div className="sc-interaction">
    <div className="sc-event-inline">
      <span className="sc-event-chip">{label({ permission: '权限', form: '表单', url: '外部流程' }, request.kind)}</span>
      {text(request.toolCallId) && <code>{text(request.toolCallId)}</code>}
      {outcome ? <small>{label(outcomeLabels, outcome)}</small>
        : event.payload.blocking !== false && <small>等待处理时暂停工作</small>}
    </div>
    {(!!request.title || !request.message) && <p className="sc-event-title">{text(request.title) || '等待交互'}</p>}
    {text(request.message) && request.message !== request.title && <MarkdownText text={text(request.message)}/>}
    <Content value={request.content} textMode="markdown"/>
    {request.kind === 'permission' && <div className="sc-actions">
      {list(request.options).map(option => <Button key={text(option.optionId)} variant="outline" size="sm" disabled={disabled}
        onClick={() => answer({ outcome: 'selected', optionId: option.optionId })}>{text(option.name)}</Button>)}
    </div>}
    {request.kind === 'form' && <>
      <details><summary>查看表单 Schema</summary><pre>{json(request.requestedSchema)}</pre></details>
      <textarea aria-label="表单 JSON" rows={3} value={form} disabled={disabled} onChange={event => setForm(event.target.value)}/>
    </>}
    {request.kind === 'url' && <p>{url ? <a className="external-link" href={url} rel="noreferrer" target="_blank">打开外部流程<ArrowUpRight size={14} aria-hidden="true"/></a> : <code>{text(request.url)}</code>}</p>}
    {(request.kind === 'form' || request.kind === 'url') && <div className="sc-actions">
      <Button size="sm" disabled={disabled} onClick={() => {
        try {
          const value = request.kind === 'form' ? { action: 'accept', content: JSON.parse(form) } : { action: 'accept' }
          setError('')
          answer(value)
        } catch {
          setError('表单内容需要是有效 JSON')
        }
      }}>提交</Button>
      <Button size="sm" variant="outline" disabled={disabled} onClick={() => answer({ action: 'decline' })}>拒绝</Button>
      <Button size="sm" variant="ghost" disabled={disabled} onClick={() => answer({ action: 'cancel' })}>取消交互</Button>
    </div>}
    {error && <p role="alert">{error}</p>}
    {answered && <small>已提交回答，等待原生结算</small>}
  </div>
}

type InteractionState = { answered: boolean; closed: boolean; outcome?: string }
type ReplyProps = {
  allowAnswer: boolean
  answers: Record<string, InteractionState>
  answer: (interaction: string, value: unknown) => void
}

function InteractionEvent({ event, allowAnswer, answers, answer }: ReplyProps & { event: SessionEvent }) {
  const interaction = text(event.payload.interaction)
  const state = answers[interaction]
  return <Interaction event={event} answered={!!state?.answered && !state.closed}
    enabled={allowAnswer && !state?.closed && !event.replay} outcome={state?.outcome}
    answer={value => answer(interaction, value)}/>
}

function toolActivity(group: SessionEvent[]) {
  const call = group.filter(event => event.type === 'agent.tool_call').at(-1)
  const result = group.filter(event => event.type === 'agent.tool_result').at(-1)
  const chunks = group.filter(event => event.type === 'agent.tool_call_chunk')
  const tool = result?.payload || call?.payload || group[0].payload
  const status = text(tool.status)
  const title = text(call?.payload.title || tool.title || tool.toolName || call?.payload.toolName)
  const input = call?.payload.rawInput ?? tool.rawInput
  const details = <>
    {text(tool.toolCallId) && <code>{text(tool.toolCallId)}</code>}
    {input !== undefined && <div className="sc-tool-section"><small>输入</small><pre>{json(input)}</pre></div>}
    {call && <Content value={call.payload.content}/>}
    {chunks.length > 0 && <div className="sc-tool-section"><small>工具增量</small>
      <div className="sc-tool-log"><Content appendText value={chunks.flatMap(row => list(row.payload.content))}/></div>
    </div>}
    {result && <div className="sc-tool-section" data-history-result={result.eventId}><small>结果</small><Content value={tool.content}/><pre>{json(tool.rawOutput)}</pre>
      {tool.exitCode != null && <span className="sc-event-chip">退出码 {String(tool.exitCode)}</span>}
      {!!tool.output && <details><summary>输出保留情况</summary><pre>{json(tool.output)}</pre></details>}
    </div>}
  </>
  return { tool, title, status, details }
}

function NativeDetails({ native, reason }: { native: NonNullable<SessionEvent['native']>; reason: string }) {
  const { raw } = native
  const name = text(raw.method) || [text(raw.type), text(raw.subtype)].filter(Boolean).join(' / ')
  return <details className="sc-event-json" data-native-event>
    <summary>原生 JSON <code>{[native.agentType, name, reason].filter(Boolean).join(' · ')}</code></summary>
    <pre>{json(raw)}</pre>
  </details>
}

export function EventRows({ events, ...reply }: ReplyProps & { events: SessionEvent[] }) {
  return <ol className="sc-events" data-mode="stream">
    {events.map(item => {
      const { type, payload, native, ...envelope } = item
      const { icon: Icon, tone } = eventStyles[type] || { icon: Info, tone: 'info' }
      let body
      let status = ''
      if (type === 'user.message' || type.startsWith('agent.message') || type.startsWith('agent.thinking')) {
        body = <Content value={payload.content}/>
      } else if (type.startsWith('agent.tool_')) {
        const activity = toolActivity([item])
        const { tool, title, details } = activity
        status = activity.status
        body = <>
          <div className="sc-event-inline">
            <strong>{title || '工具调用'}</strong>
            {!!tool.provider && <code>{text(tool.provider)} · {text(tool.toolName)}</code>}
            {status && <span className="sc-event-chip">{label(toolLabels, status)}</span>}
          </div>
          {details}
        </>
      } else if (type === 'session.interaction_requested') {
        body = <InteractionEvent event={item} {...reply}/>
      } else {
        switch (type) {
          case 'session.interaction_closed':
            status = text(payload.outcome)
            body = <div className="sc-event-inline"><span className="sc-event-chip">{label(outcomeLabels, status)}</span>{text(payload.reason)}</div>
            break
          case 'session.state_update': {
            status = text(payload.state)
            body = <>
              <div className="sc-event-inline">
                <span className="sc-state-before">{stateName(payload.previousState)}</span><ArrowRight size={14} aria-hidden="true"/>
                <span className="sc-event-chip">{stateName(status)}</span><small>{label(stopLabels, payload.stopReason)}</small>
              </div>
              {!!payload.error && <p className="sc-error">{text(record(payload.error).message)}</p>}
            </>
            break
          }
          case 'session.info_update':
            body = <div className="sc-event-inline">
              {typeof payload.title === 'string' && <strong>{payload.title}</strong>}
              {typeof payload.updatedAt === 'string' && <time dateTime={payload.updatedAt}>{new Date(payload.updatedAt).toLocaleString('zh-CN')}</time>}
            </div>
            break
          case 'session.error':
            body = <><p className="sc-event-title">{text(payload.message)}</p>{!!payload.reason && <code>{text(payload.reason)}</code>}</>
            break
          case 'session.native_event':
            break
          case 'session.usage_update': {
            body = <UsageBlocks payload={payload}/>
            break
          }
          case 'session.available_commands_update':
            body = list(payload.availableCommands).length > 0 ? <ul className="sc-command-list">
              {list(payload.availableCommands).map(command => <li key={text(command.name)}><code>{text(command.name)}</code>{text(command.description)}</li>)}
            </ul> : <small>暂无可用命令</small>
            break
          case 'session.config_option_update':
            body = list(payload.configOptions).length > 0 ? <dl className="sc-config-list">
              {list(payload.configOptions).map(option => {
                const choices = list(option.options).flatMap(choice => 'options' in choice ? list(choice.options) : [choice])
                const current = choices.find(choice => choice.value === option.currentValue)
                return <div key={text(option.id)}>
                  <dt title={text(option.description)}>{text(option.name)}</dt>
                  <dd><span className="sc-event-chip">{text(current?.name) || configValue(option.currentValue)}</span></dd>
                </div>
              })}
            </dl> : <small>暂无配置选项</small>
            break
          default:
            body = <pre>{json(payload)}</pre>
        }
      }
      return <li key={item.eventId} className="sc-event-card" data-event-id={item.eventId} data-tone={tone} data-status={status || undefined} data-event-type={type}>
        <div className="sc-row-heading">
          <span className="sc-event-icon"><Icon size={15} aria-hidden="true"/></span>
          <strong>{eventLabels[type] || type}</strong>
          {type.endsWith('_chunk') && <span className="sc-event-chip">增量</span>}
          {item.replay && <span className="sc-event-chip"><Clock3 size={12}/>回放</span>}
          <time dateTime={item.time}>{clock.format(new Date(item.time))}</time>
        </div>
        {body && <div className="sc-event-body">{body}</div>}
        {native && <NativeDetails native={native} reason={type === 'session.native_event' ? text(payload.reason) : ''}/>}
        {type !== 'session.native_event' && <details className="sc-event-json"><summary>原始字段 <code>{type}</code></summary><pre>{json({ ...envelope, type, payload })}</pre></details>}
      </li>
    })}
  </ol>
}

type TranscriptPart =
  | { kind: 'activity'; key: string; groups: SessionEvent[][] }
  | { kind: 'message'; key: string; group: SessionEvent[]; streaming: boolean }
  | { kind: 'interaction' | 'notice'; key: string; group: SessionEvent[] }
type Turn = { key: string; prompt?: SessionEvent; parts: TranscriptPart[]; threadPath?: string }
type Transcript = { turns: Turn[]; current: Map<string, number>; unresolved: Set<string> }

function threadPath(group: SessionEvent[]) {
  for (const event of group) {
    const codex = event._meta?.codex
    const parent = text(codex?.parentThreadId).trim()
    const child = text(codex?.sourceThreadId).trim()
    if (parent && child && parent !== child) return `${parent} → ${child}`
  }
}

function transcript(rows: SessionEvent[][], prefix?: Transcript): Transcript {
  const turns = prefix?.turns.slice() ?? []
  const current = new Map(prefix?.current)
  const unresolved = new Set(prefix?.unresolved)
  const streaming = new Map<Extract<TranscriptPart, { kind: 'message' }>, string>()
  for (const group of rows) {
    const first = group[0]
    const { type, payload } = first
    const source = eventSource(first)
    const key = JSON.stringify([first.sessionId, source])
    const notice = type === 'session.error' || (type === 'session.state_update' &&
      (payload.error || ['cancelled', 'interrupted'].includes(text(payload.stopReason))))
    const stopped = type === 'session.state_update' && (payload.stopReason || payload.state === 'idle' || payload.state === 'offline')
    if (!first.replay && (notice || stopped)) {
      for (const [part, thread] of streaming) {
        if (part.group[0].sessionId === first.sessionId && (!source || thread === key)) {
          part.streaming = false
          streaming.delete(part)
        }
      }
    }
    if (type === 'user.message') {
      const turn = { key: recordKey(first), prompt: first, parts: [], threadPath: threadPath(group) }
      if (source) current.delete(JSON.stringify([first.sessionId, null]))
      current.set(key, turns.length)
      turns.push(turn)
      continue
    }
    let part: TranscriptPart
    if (type.startsWith('agent.thinking') || type.startsWith('agent.tool_')) part = { kind: 'activity', key: recordKey(first), groups: [group] }
    else if (type.startsWith('agent.message')) {
      const incomplete = group.every(event => event.type === 'agent.message_chunk')
      part = { kind: 'message', key: recordKey(group.find(event => event.type === 'agent.message_chunk') ?? first), group, streaming: !first.replay && incomplete }
      if (part.streaming) streaming.set(part, key)
      const correlation = incomplete && correlationKey(first)
      if (correlation) unresolved.add(correlation)
    } else if (type === 'session.interaction_requested') part = { kind: 'interaction', key: first.eventId, group }
    else if (notice) part = { kind: 'notice', key: first.eventId, group }
    else continue

    const position = current.get(key)
    let turn = position === undefined ? undefined : turns[position]
    if (position === undefined || !turn) {
      turn = { key: recordKey(first), parts: [] }
      current.set(key, turns.length)
      turns.push(turn)
    } else if (turn === prefix?.turns[position]) {
      turn = { ...turn, parts: turn.parts.slice() }
      turns[position] = turn
    }
    turn.threadPath ??= threadPath(group)
    const previous = turn.parts.at(-1)
    if (part.kind === 'activity' && previous?.kind === 'activity') previous.groups.push(group)
    else turn.parts.push(part)
  }
  return { turns, current, unresolved }
}

const MessageContent = memo(function MessageContent({ group, thinking = false, streaming = false }: {
  group: SessionEvent[]; thinking?: boolean; streaming?: boolean
}) {
  const complete = group.filter(event => !event.type.endsWith('_chunk')).at(-1)
  const content = complete ? complete.payload.content : group.flatMap(event => list(event.payload.content))
  return <Content value={content} appendText={!complete} streaming={streaming} textMode={thinking ? 'markdown' : 'message'}/>
})

function ActivitySteps({ groups }: { groups: SessionEvent[][] }) {
  const tools = groups.filter(group => group[0].type.startsWith('agent.tool_')).length
  const summary = [tools < groups.length && '思考', tools > 0 && `${tools} 次工具调用`].filter(Boolean).join(' · ')
  return <details className="sc-activity">
    <summary data-activity-anchor="" data-event-id={groups[0][0].eventId} data-event-ids={groups.flat().map(event => event.eventId).join(' ')}>
      <ChevronRight size={14} className="sc-chevron"/><Activity size={15}/><span>{summary}</span>
    </summary>
    <div className="sc-steps">
      {groups.map(group => {
        const first = group[0]
        const key = recordKey(first)
        if (first.type.startsWith('agent.thinking')) return <details key={key} className="sc-step">
          <summary data-event-id={first.eventId} data-event-ids={group.map(event => event.eventId).join(' ')}>
            <ChevronRight size={13} className="sc-chevron"/><Brain size={15}/>思考过程
          </summary>
          <div className="sc-step-body"><MessageContent group={group} thinking/></div>
        </details>
        const { tool, title, status, details } = toolActivity(group)
        return <details key={key} className="sc-step">
          <summary data-event-id={first.eventId} data-event-ids={group.map(event => event.eventId).join(' ')}>
            <ChevronRight size={13} className="sc-chevron"/><SquareTerminal size={15}/>
            <span className="sc-tool-title">{title || '工具调用'}</span>
            {status && <span className="sc-tool-status" data-status={status}>{label(toolLabels, status)}</span>}
          </summary>
          <div className="sc-step-body">
            {!!tool.provider && <small>{text(tool.provider)} · {text(tool.toolName)}</small>}
            {details}
          </div>
        </details>
      })}
    </div>
  </details>
}

const ConversationTurn = memo(function ConversationTurn({ turn, reply }: { turn: Turn; reply?: ReplyProps }) {
  return <li className="sc-turn">
    {turn.threadPath && <small className="sc-thread">子线程 {turn.threadPath}</small>}
    {turn.prompt && <div className="sc-prompt" data-event-id={turn.prompt.eventId}>
      <span className="sr-only">用户</span>
      <Content value={turn.prompt.payload.content} textMode="message"/>
    </div>}
    {turn.parts.length > 0 && <div className="sc-reply">
      <div className="sc-speaker"><span><Bot size={15}/></span> Agent</div>
      {turn.parts.map(part => {
        if (part.kind === 'activity') return <ActivitySteps key={part.key} groups={part.groups}/>
        const event = part.group[0]
        if (part.kind === 'message') return <div className="sc-response" key={part.key}
          data-event-id={event.eventId} data-event-ids={part.group.map(event => event.eventId).join(' ')}>
          <MessageContent group={part.group} streaming={part.streaming}/>
        </div>
        if (part.kind === 'interaction') return <div className="sc-interaction-card" key={part.key} data-event-id={event.eventId}>
          {reply && <InteractionEvent event={event} {...reply}/>}
        </div>
        const error = event.type === 'session.error' ? text(event.payload.message) : text(record(event.payload.error).message)
        return <p className={error ? 'sc-error' : 'sc-subtle'} key={part.key} data-event-id={event.eventId}>
          {error || label(stopLabels, event.payload.stopReason)}
        </p>
      })}
    </div>}
  </li>
})

export function Conversation({ events, index, tail, targets, running, ...reply }: ReplyProps & {
  events: SessionEvent[]; index: ReturnType<typeof indexEvents>; tail: SessionEvent[]
  targets: WeakMap<SessionEvent, string>; running: boolean
}) {
  const prefix = useMemo(() => transcript(conversationRows(events, targets)), [events, targets])
  const { turns } = useMemo(() => {
    const seen = new Set<string>()
    const chunks = tail.filter(event => {
      if (event.type !== 'agent.message_chunk' || index.deliveries.has(event.eventId) || seen.has(event.eventId)) return false
      seen.add(event.eventId)
      return true
    })
    if (!chunks.length) return prefix
    const needsRegroup = chunks.some(event => {
      const correlation = correlationKey(event)
      return targets.has(event) || (correlation !== undefined && prefix.unresolved.has(correlation)) || index.rows.has(event.eventId)
    })
    if (!needsRegroup) return transcript(conversationRows(chunks), prefix)
    const rows = new Map(index.rows)
    for (const chunk of chunks) rows.set(chunk.eventId, chunk)
    return transcript(conversationRows([...rows.values()], targets))
  }, [index, prefix, tail, targets])
  return <>
    <ol className="sc-transcript">
      {turns.map(turn => <ConversationTurn key={turn.key} turn={turn}
        reply={turn.parts.some(part => part.kind === 'interaction') ? reply : undefined}/>)}
    </ol>
    {running && <div className="sc-running" role="status"><span aria-hidden="true"><i/><i/><i/></span>正在处理</div>}
    {!turns.length && !running && events.length > 0 && <p className="sc-subtle sc-event-only">暂无消息。可从顶部查看事件流。</p>}
  </>
}
