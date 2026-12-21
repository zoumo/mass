import { PageSize, useDisplayPage } from './Pagination'
import { Fragment, useState, type ReactNode } from 'react'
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

export default function PerspectiveFlow({ title, description, lanes, empty, scope, source }: {
  title: string; description?: string; lanes: FlowLane[]; empty?: string; scope: string; source?: Continuation
}) {
  const page = useDisplayPage(title + scope, 3, lanes.length, source)
  const visible = lanes.slice(0, page.shown)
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
