import { PageSize, useDisplayPage } from './Pagination'
import { Fragment, useLayoutEffect, useRef, useState, type ReactNode } from 'react'
import { ArrowRight, Boxes, ChevronDown, CircleDot, CircuitBoard, FileText, GitBranch, Mail, Milestone, Play, Workflow } from 'lucide-react'
import type { Continuation } from './Pagination'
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

type FlowProps = {
  title: string; description?: string; lanes: FlowLane[]; empty?: string; scope: string; source?: Continuation; pinned?: number
  continuationFor?: (id: string) => Continuation | undefined
}

export default function PerspectiveFlow(props: FlowProps) {
  return <FlowSnapshot key={props.title + props.scope} {...props}/>
}

function laneKey(lane: FlowLane) {
  return lane.identity ?? lane.id
}

function FlowSnapshot({ title, description, lanes, empty, scope, source, continuationFor, pinned = 0 }: FlowProps) {
  const key = title + scope
  const [expanded, setExpanded] = useState(() => new Set<string>())
  const snapshot = useRef<{ path?: string; rows: Map<string, FlowLane> } | null>(null)
  const previous = snapshot.current
  const reset = previous && !source?.loading && previous.path !== source?.path
  const rows = new Map(reset ? undefined : previous?.rows)
  // Wait for the complete first preview. A poll updates details in place,
  // and a continuation contributes only previously unseen identities.
  if (!source?.loading) {
    for (const lane of lanes) rows.set(laneKey(lane), lane)
  }
  const ordered = new Map<string, FlowLane>()
  if (!source?.loading) {
    for (const lane of lanes.slice(0, pinned)) ordered.set(laneKey(lane), lane)
  }
  const saved: string[] = history.state?.observerLaneOrder?.[key] || []
  if (!reset) {
    for (const id of saved) {
      const lane = rows.get(id)
      if (lane) ordered.set(id, lane)
    }
  }
  for (const [id, lane] of rows) ordered.set(id, lane)
  // Restoring a page may need one specific source even when the other
  // source already supplies enough rows to fill the window.
  const missing = reset ? undefined : saved.find(id => !ordered.has(id))
  const restore = missing && continuationFor?.(missing)
  const read = restore ? { ...restore, path: source?.path, loading: !!source?.loading } : source
  const restoring = missing && read?.next && !read.error
  const available = restoring ? saved.filter(id => ordered.has(id)).length : ordered.size
  const page = useDisplayPage(key, 3, available, read)
  const visible = Array.from(ordered.values()).slice(0, page.shown)
  useLayoutEffect(() => {
    if (source?.loading) return
    snapshot.current = { path: source?.path, rows: ordered }
    if ((page.busy || read?.error) && !reset) return
    const ids = visible.map(laneKey)
    if (saved.length === ids.length && ids.every((id, i) => saved[i] === id)) return
    history.replaceState({ ...history.state, observerLaneOrder: { ...history.state?.observerLaneOrder, [key]: ids } }, '')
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
      <PageSize name={title} page={page.pagination}/>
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
    {read?.error && <p className="read-error" role="alert">{read.error}</p>}
    {page.hasMore && <button className="flow-more" type="button" disabled={page.busy} onClick={page.more}>
      {read?.error ? '重试加载流程' : '再看更多流程'}<ChevronDown size={14}/>
    </button>}
  </section>
}
