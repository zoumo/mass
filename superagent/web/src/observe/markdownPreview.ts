import { cjk } from '@streamdown/cjk'
import type { Nodes } from 'mdast'
import remarkGfm from 'remark-gfm'
import remarkParse from 'remark-parse'
import remend, { type RemendOptions } from 'remend'
import { parseMarkdownIntoBlocks } from 'streamdown/core'
import { unified } from 'unified'

// Remend controls both single and double underscores with its italic option.
const emphasisOptions: Record<string, 'italic' | 'bold' | 'boldItalic' | 'strikethrough'> = {
  '*': 'italic', '**': 'bold', '***': 'boldItalic', '_': 'italic', '__': 'italic', '___': 'boldItalic',
  '~': 'strikethrough', '~~': 'strikethrough',
}

export function streamingOptions(body: string) {
  // Remend can reopen a closing marker between punctuation and a word.
  // A pair can span soft breaks within the active Markdown block.
  const block = parseMarkdownIntoBlocks(body).at(-1) ?? ''
  const options: RemendOptions = {}
  for (const match of block.matchAll(/[^\s\p{L}\p{N}*_~](\*{1,3}|_{1,3}|~~?)(?=[\p{L}\p{N}])/gu)) {
    const marker = match[1]
    const option = emphasisOptions[marker]
    if (options[option] === undefined && block.indexOf(marker) < match.index) options[option] = false
  }
  return options
}

const parser = unified().use(remarkParse)
  .use(cjk.remarkPluginsBefore).use(remarkGfm).use(cjk.remarkPluginsAfter)

function readableText(node: Nodes): string {
  switch (node.type) {
    case 'text':
    case 'inlineCode':
    case 'code':
      return node.value
    case 'image':
    case 'imageReference':
      return node.alt || ''
    case 'break':
      return ' '
    case 'tableRow':
      return node.children.map(readableText).join(' ')
    case 'root':
    case 'blockquote':
    case 'list':
    case 'listItem':
    case 'table':
      return node.children.map(readableText).join('\n')
    default:
      return 'children' in node ? node.children.map(readableText).join('') : ''
  }
}

// Core can end a list preview inside a link, code span or emphasis.
export function markdownPreview(source?: string, firstLine = false) {
  if (!source) return ''
  // Bound parsing of full records to the same 240 characters as Core previews.
  const prefix = source.length > 240 ? Array.from(source.slice(0, 480)).slice(0, 240).join('') : source
  const preview = remend(prefix, { ...streamingOptions(prefix), linkMode: 'text-only' })
  const text = readableText(parser.parse(preview)).trim()
  return (firstLine ? text.split('\n', 1)[0] : text).replace(/\s+/g, ' ').trim()
}
