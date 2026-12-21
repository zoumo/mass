import { useState, type ReactNode } from 'react'
import Markdown from 'react-markdown'
import { ChevronDown } from 'lucide-react'
import './structured-content.css'

export type StructuredBody =
  | { type: 'markdown'; data: { text: string } }
  | { type: 'options'; data: { prompt: string; options: { id: string; label: string }[] } }

export function MarkdownText({ text, testId }: { text: string; testId?: string }) {
  return <div className="markdown-text" data-testid={testId}>
    <Markdown skipHtml disallowedElements={['img']} unwrapDisallowed>{text}</Markdown>
  </div>
}

export function MarkdownBody({ text, fallback, originalLabel = '查看原文', testId, children }: {
  text: string; fallback?: string; originalLabel?: string; testId?: string; children?: ReactNode
}) {
  const [original, setOriginal] = useState(false)
  return <div className="markdown-body">
    <button type="button" className="markdown-source-toggle" aria-pressed={original} onClick={() => setOriginal(!original)}>
      <span>{originalLabel}</span><ChevronDown size={14} aria-hidden="true"/>
    </button>
    {original ? <pre className="markdown-source" data-testid={testId} tabIndex={0}>{text || fallback}</pre>
      : text ? children ?? <MarkdownText text={text} testId={testId}/> : <p data-testid={testId}>{fallback}</p>}
  </div>
}

export default function StructuredContent({ content }: { content: StructuredBody }) {
  const markdown = content.type === 'options' ? content.data.prompt : content.data.text
  return (
    <div className="structured-content" data-testid="structured-content">
      <MarkdownText text={markdown}/>
      {content.type === 'options' && (
        <ol>
          {content.data.options.map(option => <li key={option.id}>{option.label}</li>)}
        </ol>
      )}
    </div>
  )
}
