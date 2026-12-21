import { useRefresh } from './observer'
import { Fragment, useLayoutEffect, useRef, useState, type ReactNode } from 'react'
import { ArrowRight, Boxes, ChevronDown, CircleDot, CircuitBoard, FileText, GitBranch, Mail, Milestone, Play, Workflow } from 'lucide-react'
import './perspective-flow.css'

export type FlowNode = {
  kind: 'message' | 'core' | 'router' | 'issue' | 'ticket' | 'session' | 'reply' | 'state'
  label: string
  href?: string
}
export type FlowLane = { id: string; identity?: string; nodes: FlowNode[]; edges: string[]; detail?: ReactNode }

const types = {
  message: [Mail, 'Message'], core: [CircuitBoard, 'Core'], router: [GitBranch, 'Router'], issue: [Boxes, 'Issue'],
  ticket: [CircleDot, 'Ticket'], session: [Play, 'Session'], reply: [FileText, '回复'], state: [Milestone, '状态'],
} as const

function Node({ node }: { node: FlowNode }) {
  const [Icon, name] = types[node.kind]
  const label = <><Icon size={15} aria-hidden="true"/><span>{node.label !== name && <small>{name}</small>}<strong>{node.label}</strong></span></>
  const style = 'flow-node flow-' + node.kind
  return node.href ? <a className={style} href={node.href} title={node.label}>{label}</a> :
    <span className={style} title={node.label}>{label}</span>
}

type Continuation = { path: string; next?: string; loading: boolean; error?: string; more: () => void }
const batch = 3

type FlowProps = {
  title: string; description?: string; lanes: FlowLane[]; empty?: string; scope: string; source?: Continuation; pinned?: number
}

export default function PerspectiveFlow(props: FlowProps) {
  return <FlowSnapshot key={props.title + props.scope} {...props}/>
}

function laneKey(lane: FlowLane) {
  return lane.identity ?? lane.id
}

function FlowSnapshot({ title, description, lanes, empty, scope, source, pinned = 0 }: FlowProps) {
  const key = title + scope
  const { online } = useRefresh()
  const saved: string[] = history.state?.observerFlowIds?.[key] || []
  const [shown, setShown] = useState(() => Math.max(batch, saved.length))
  const [expanded, setExpanded] = useState(() => new Set<string>())
  const snapshot = useRef<{ path?: string; rows: Map<string, FlowLane> } | null>(null)
  const previous = snapshot.current
  const reset = previous && !source?.loading && previous.path !== source?.path
  // A selected Router message supplies its complete, current set of targets.
  const rows = new Map(source && !reset ? previous?.rows : undefined)
  // Wait for the complete first preview. A poll updates details in place,
  // and a continuation contributes only previously unseen identities.
  if (!source?.loading) {
    for (const lane of lanes) rows.set(laneKey(lane), lane)
  }
  const ordered = new Map<string, FlowLane>()
  if (!source?.loading) {
    for (const lane of lanes.slice(0, pinned)) ordered.set(laneKey(lane), lane)
  }
  if (!reset) {
    for (const id of saved) {
      const lane = rows.get(id)
      if (lane) ordered.set(id, lane)
    }
  }
  for (const [id, lane] of rows) ordered.set(id, lane)
  // Keep the last successful window while a continuation is pending or failed.
  const limit = source?.loading || source?.error ? saved.length : shown
  const visible = Array.from(ordered.values()).slice(0, limit)
  const more = ordered.size > shown || source?.next
  function showMore() {
    const target = visible.length + batch
    setShown(target)
    if (target > ordered.size && source?.next) source.more()
  }
  useLayoutEffect(() => {
    if (source?.loading) return
    snapshot.current = { path: source?.path, rows: ordered }
    if (source?.error) return
    const ids = visible.map(laneKey)
    if (saved.length === ids.length && ids.every((id, i) => saved[i] === id)) return
    history.replaceState({ ...history.state, observerFlowIds: { ...history.state?.observerFlowIds, [key]: ids } }, '')
  })
  function toggle(id: string, open: boolean) {
    setExpanded(old => {
      if (old.has(id) === open) return old
      const next = new Set(old)
      if (open) next.add(id)
      else next.delete(id)
      return next
    })
  }
  return <section className="panel paged-panel perspective-flow" aria-label={title}>
    <header className="panel-heading"><div className="panel-title"><Workflow size={17}/><h2>{title}</h2></div>
    </header>
    <div className="page-body">
      {description && <p className="flow-description">{description}</p>}
      {visible.length ? <ul className="flow-canvas">{visible.map(lane => <li key={laneKey(lane)} data-flow-id={lane.id}>
        <div className="flow-route">{lane.nodes.map((node, index) => <Fragment key={index}>
          {index > 0 && <span className="flow-edge"><span>{lane.edges[index - 1]}</span><ArrowRight size={14} aria-hidden="true"/></span>}
          <Node node={node}/>
        </Fragment>)}</div>
        {lane.detail && <details className="flow-detail" open={expanded.has(laneKey(lane))}
          onToggle={event => toggle(laneKey(lane), event.currentTarget.open)}>
          <summary>展开记录<ChevronDown size={12}/></summary>
          {expanded.has(laneKey(lane)) && <div>{lane.detail}</div>}
        </details>}
      </li>)}</ul> : <p className="empty">{empty || '暂无流程记录'}</p>}
    </div>
    {source?.error && <p className="read-error" role="alert">{source.error}</p>}
    {more && <button className="flow-more" type="button" disabled={source?.loading || (!online && ordered.size <= shown)} onClick={showMore}>
      {source?.error ? '重试加载流程' : '再看更多流程'}<ChevronDown size={14}/>
    </button>}
  </section>
}
