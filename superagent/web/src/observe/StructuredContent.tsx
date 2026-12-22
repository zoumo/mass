import { useState, type ReactNode } from 'react'
import { cjk } from '@streamdown/cjk'
import { defaultUrlTransform } from 'react-markdown'
import { Streamdown, type Components } from 'streamdown/core'
import { ChevronDown } from 'lucide-react'
import { streamingOptions } from './markdownPreview'
import './structured-content.css'

export type StructuredBody =
  | { type: 'markdown'; data: { text: string } }
  | { type: 'options'; data: { prompt: string; options: { id: string; label: string }[] } }

const plugins = { cjk }
export const markdownElements: Components = {
  a: ({ href, title, target, rel, children }) => {
    const local = href && URL.parse(href, location.href)?.origin === location.origin
    return <a href={href} title={title} target={local ? undefined : target} rel={rel}>{children}</a>
  },
  strong: 'strong', pre: 'pre', code: 'code',
}
const components: Components = {
  ...markdownElements,
  table: ({ children }) => <div className="markdown-table" tabIndex={0}><table>{children}</table></div>,
}

export function MarkdownText({ text, testId, streaming = false }: {
  text: string; testId?: string; streaming?: boolean
}) {
  return <div className="markdown-content" data-testid={testId}>
    <Streamdown className="markdown-text" plugins={plugins} components={components}
      mode={streaming ? 'streaming' : 'static'} isAnimating={streaming} controls={false}
      remend={streaming ? streamingOptions(text) : undefined}
      skipHtml disallowedElements={['img']} urlTransform={defaultUrlTransform}>
      {text}
    </Streamdown>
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
