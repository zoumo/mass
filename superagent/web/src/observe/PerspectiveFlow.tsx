import { PageSize, useDisplayPage } from './Pagination'
import { Fragment, useLayoutEffect, useState, type ReactNode } from 'react'
import { ArrowRight, Boxes, ChevronDown, CircleDot, CircuitBoard, FileText, GitBranch, Mail, Milestone, Play, Workflow } from 'lucide-react'
import type { Continuation } from './Pagination'
import './perspective-flow.css'

export type FlowNode = {
  kind: 'message' | 'core' | 'router' | 'issue' | 'ticket' | 'session' | 'reply' | 'state'
  label: string
  href?: string
}
export type FlowLane = { id: string; nodes: FlowNode[]; edges: string[]; detail?: ReactNode }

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

function LaneDetails({ children }: { children: ReactNode }) {
  const [open, setOpen] = useState(false)
  return <details className="flow-detail" onToggle={event => setOpen(event.currentTarget.open)}>
    <summary>展开记录<ChevronDown size={12}/></summary>{open && <div>{children}</div>}
  </details>
}

export default function PerspectiveFlow({ title, description, lanes, empty, scope, source, pinned }: {
  title: string; description?: string; lanes: FlowLane[]; empty?: string; scope: string; source?: Continuation; pinned?: number
}) {
  const key = title + scope
  // Independent Session and reply cursors can insert rows in the middle.
  // Keep the displayed prefix by ID, taking current details from the new read.
  const ordered = new Map<string, FlowLane>()
  if (pinned) {
    const byId = new Map(lanes.map(lane => [lane.id, lane]))
    for (const lane of lanes.slice(0, pinned)) ordered.set(lane.id, lane)
    for (const id of history.state?.observerLaneOrder?.[key] || []) {
      const lane = byId.get(id)
      if (lane) ordered.set(id, lane)
    }
  }
  for (const lane of lanes) ordered.set(lane.id, lane)
  const page = useDisplayPage(key, 3, ordered.size, source)
  const visible = Array.from(ordered.values()).slice(0, page.shown)
  useLayoutEffect(() => {
    if (!pinned || source?.loading) return
    const ids = visible.map(lane => lane.id)
    const previous = history.state?.observerLaneOrder?.[key]
    if (page.busy && previous?.length > ids.length) return
    if (previous?.length === ids.length && ids.every((id, i) => previous[i] === id)) return
    history.replaceState({ ...history.state, observerLaneOrder: { ...history.state?.observerLaneOrder, [key]: ids } }, '')
  }, [pinned, page.busy, source, visible, key])
  return <section className="panel paged-panel perspective-flow" aria-label={title}>
    <header className="panel-heading"><div className="panel-title"><Workflow size={17}/><h2>{title}</h2></div>
      <PageSize name={title} page={page.pagination}/>
    </header>
    <div className="page-body" key={scope + '/' + page.pagination.size}>
      {description && <p className="flow-description">{description}</p>}
      {visible.length ? <ul className="flow-canvas">{visible.map(lane => <li key={lane.id} data-flow-id={lane.id}>
        <div className="flow-route">{lane.nodes.map((node, index) => <Fragment key={index}>
          {index > 0 && <span className="flow-edge"><span>{lane.edges[index - 1]}</span><ArrowRight size={14} aria-hidden="true"/></span>}
          <Node node={node}/>
        </Fragment>)}</div>
        {lane.detail && <LaneDetails>{lane.detail}</LaneDetails>}
      </li>)}</ul> : <p className="empty">{empty || '暂无流程记录'}</p>}
    </div>
    {page.hasMore && <button className="flow-more" type="button" disabled={page.busy} onClick={page.more}>
      {source?.error ? '重试加载流程' : '再看更多流程'}<ChevronDown size={14}/>
    </button>}
  </section>
}
