import WorkbenchLink from './WorkbenchLink'
import { PageSize } from './Pagination'
import PaneResizer from './PaneResizer'
import CopyLink from './CopyLink'
import { useEffect, useLayoutEffect, useRef, useState } from 'react'
import { ArrowLeft, Check, ChevronDown, Clock3, Mail } from 'lucide-react'
import { Button } from '../components/ui/button'
import { formatTime, messageBody, messageText, messageTitle, sourceLabel, stateLabel } from '../workbench'
import { observerHome, navigate, usePages, useRecord, viewHref, type MessageRecord, type ViewProps } from './observer'
import { StatusToken } from './WorkItemPresentation'
import ListSearch, { ListSearchEmpty } from './ListSearch'
import MessagePath from './MessagePath'
import { MarkdownBody } from './StructuredContent'
import { contextFromRecord, ObjectContextBreadcrumb, type ContextRecord } from './ObjectContext'

export default function MessageView({ query }: ViewProps) {
  // A changed Thread starts its own list and selection.
  return <Messages key={query.get('threadId') || ''} query={query}/>
}

function Messages({ query }: ViewProps) {
  const threadId = query.get('threadId') || ''
  const requested = query.get('id') || ''
  const [lastSelected, setLastSelected] = useState('')
  const params = new URLSearchParams({ limit: '50', preview: 'true', order: 'newest' })
  if (threadId) params.set('threadId', threadId)
  const list = usePages<MessageRecord>('messages?' + params)
  const path = list.path
  const listRef = useRef<HTMLDivElement>(null)
  const restored = useRef('')
  const previousSelection = useRef(requested)
  useLayoutEffect(() => {
    if (restored.current === path || !list.data?.length || !listRef.current) return
    listRef.current.scrollTop = history.state?.observerScroll?.[path] || 0
    restored.current = path
  }, [path, list.data])
  useEffect(() => {
    if (requested) setLastSelected(requested)
    else if (!lastSelected && list.data?.length) setLastSelected(list.data[0].id)
  }, [requested, list.data, lastSelected])
  const id = requested || lastSelected
  const [wide, setWide] = useState(() => matchMedia('(min-width: 761px)').matches)
  useEffect(() => {
    const media = matchMedia('(min-width: 761px)')
    const onChange = () => setWide(media.matches)
    media.addEventListener('change', onChange)
    return () => media.removeEventListener('change', onChange)
  }, [])
  useLayoutEffect(() => {
    if (!wide && !requested && previousSelection.current && listRef.current) {
      const target = Array.from(listRef.current.querySelectorAll<HTMLAnchorElement>('.message-row'))
        .find(link => new URL(link.href).searchParams.get('id') === previousSelection.current)
      target?.focus({ preventScroll: true })
    }
    previousSelection.current = requested
  }, [requested, wide])
  const displayed = requested || (wide ? id : '')
  const detail = useRecord<MessageRecord>(displayed ? 'messages/' + encodeURIComponent(displayed) + '?trace=true' : '')
  const listHref = viewHref('message', '', { threadId })
  return <div className={'split-view message-layout' + (requested ? ' has-selection' : '')}>
    <aside className="panel object-list" aria-label="最近消息">
      <PageSize name="最近消息" page={list.pagination}/>
      <ListSearch page="message" value={threadId}
        commit={value => navigate(viewHref('message', '', { threadId: value }))}/>
      {list.error && <p role="alert" className="read-error">{list.error}{list.data && ' · 快照已过时'}</p>}
      <div className="object-scroll" ref={listRef} onScroll={event => {
        if (event.currentTarget.clientHeight) history.replaceState({ ...history.state, observerScroll: { ...history.state?.observerScroll, [path]: event.currentTarget.scrollTop } }, '')
      }}>
        {list.data?.map(row => <a href={viewHref('message', row.id, { threadId })} key={row.id} className="message-row" aria-current={id === row.id ? 'true' : undefined}>
          <span className="row-body" title={row.id}>
            <strong className="row-title">{messageTitle(row)}</strong>
            <span className="row-meta">
              <span className="workbench-type">{sourceLabel(row.source)}</span>
              <time dateTime={row.receivedAt}>{formatTime(row.receivedAt)}</time>
            </span>
          </span>
          <StatusToken compact status={row.acceptance}/>
        </a>)}
        {!list.data && !list.error && <p className="empty">正在读取消息…</p>}
        {list.data?.length === 0 && !list.next && !list.loading && !list.error &&
          <ListSearchEmpty>{threadId ? '没有匹配的消息' : '当前范围暂无消息'}</ListSearchEmpty>}
        {list.next && <Button className="load-more" variant="ghost" onClick={list.more} disabled={list.loading}>加载更多<ChevronDown/></Button>}
      </div>
      {list.data && <div className="list-footer">已显示 {list.data.length} 条消息</div>}
    </aside>
    <PaneResizer pane="message-list" label="调整消息列表宽度" side="left" min={260} initial={320} max={560}/>
    <section key={displayed} className="detail-column" aria-label="消息详情">
      {requested && <a className="mobile-back" href={listHref} onClick={event => {
        const prev = history.state?.observerPrevious
        if (prev === listHref) { event.preventDefault(); history.back() }
      }}><ArrowLeft size={17}/>返回消息列表</a>}
      {detail.error && <p role="alert" className="read-error">{detail.error}{detail.data && ' · 快照已过时'}</p>}
      {detail.data ? <MessageDetail row={detail.data} threadId={threadId}/> :
        <div className="empty panel">{displayed ? detail.error ? '无法显示此消息' : '正在读取消息详情…' : '从列表选择一条消息'}</div>}
    </section>
  </div>
}

function MessageDetail({ row, threadId }: { row: MessageRecord, threadId: string }) {
  const heading = useRef<HTMLHeadingElement>(null)
  const title = messageTitle(row)
  const relatedEvent = useRecord<ContextRecord>(row.eventId ? 'internal-events/' + encodeURIComponent(row.eventId) : '')
  const relation = row.relations?.find(item => item.issueId)
  const context = contextFromRecord({
    ...row,
    issueId: relatedEvent.data?.issueId || relation?.issueId,
    issueTitle: relatedEvent.data?.issueTitle,
    ticketId: relatedEvent.data?.ticketId,
    sessionBindingId: relatedEvent.data?.sessionBindingId,
    sender: relatedEvent.data?.sender,
    recipient: relatedEvent.data?.recipient,
    refs: relatedEvent.data?.refs,
  })
  useEffect(() => {
    if (new URLSearchParams(location.search).get('id') && matchMedia('(max-width: 760px)').matches) {
      heading.current?.focus({ preventScroll: true })
    }
  }, [])
  return <article aria-label="当前消息" className="message-detail">
    <div className="panel original">
      <div className="panel-heading"><div className="panel-title"><Mail size={17}/><span>消息详情</span></div>
        <div className="observable-actions"><CopyLink href={viewHref('message', row.id, {threadId})}/></div></div>
      <div className="detail-body"><div className="source-line"><span className="source-tag">{sourceLabel(row.source)}</span><span className="acceptance"><Check size={13}/>{stateLabel(row.acceptance)}</span></div>
        <ObjectContextBreadcrumb context={context} current={{ kind: 'message', id: row.id, label: 'Message' }} filters={{ threadId }} returnTo={location.pathname + location.search}/>
        <h2 ref={heading} tabIndex={-1}>{title}</h2>
        <div className="message-meta"><span><Clock3/><time dateTime={row.receivedAt}>{formatTime(row.receivedAt)}</time></span></div>
        <dl className="message-facts" aria-label="消息摘要">
          <div><dt>来源</dt><dd>{sourceLabel(row.source)}</dd></div>
          <div><dt>目标</dt><dd>{context.ticketId ? `Ticket · ${context.ticketId}` : context.issueId ? `Issue · ${context.issueId}` : 'Router / Core'}</dd></div>
          <div><dt>状态</dt><dd>{stateLabel(row.acceptance)}</dd></div>
          <div><dt>类型</dt><dd>Trigger Message</dd></div>
          <div><dt>摘要</dt><dd>{title}</dd></div>
        </dl>
        <MarkdownBody text={messageText(row)} fallback={messageBody(row) || '渠道未提供正文。'}
          originalLabel="查看全文" testId="message-body"/>
        <div className="link-group"><WorkbenchLink kind="record" href={observerHome + '?' + new URLSearchParams({view:'messages',mode:'records',id:row.id, ...(threadId ? { threadId } : {})})}>完整记录</WorkbenchLink>
          {row.threadId && <WorkbenchLink kind="thread" label="查看线程" href={observerHome + '?' + new URLSearchParams({view:'threads',id:row.threadId, ...(threadId ? { threadId } : {})})}>线程</WorkbenchLink>}</div>
      </div>
    </div>
    <MessagePath message={row}/>
  </article>
}
