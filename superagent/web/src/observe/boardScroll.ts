import type { MouseEvent } from 'react'
import { currentPath } from './ObjectContext'
import type { BoardPosition, BoardSelection } from './observer'

export type BoardScroll = Pick<BoardPosition, 'left' | 'viewportTop' | 'tops' | 'lanes'>

const laneList = '.lane-items, .board-column-items'

export function readScroll(container: HTMLDivElement): BoardScroll {
  const lists = Array.from(container.querySelectorAll<HTMLElement>(laneList))
  return {
    left: container.scrollLeft,
    viewportTop: container.closest('.board-viewport')?.scrollTop,
    tops: lists.map(lane => lane.scrollTop),
    ...container.matches('.board-lanes') && { lanes: lists.map(lane => {
      const top = lane.getBoundingClientRect().top
      const cards = Array.from(lane.querySelectorAll<HTMLAnchorElement>('.lane-card'))
      const index = cards.findIndex(card => card.getBoundingClientRect().bottom > top)
      const card = cards[index]
      return {
        pages: Number(lane.dataset.pages) || 1,
        anchor: card && { card: card.pathname + card.search, index, offset: card.getBoundingClientRect().top - top },
      }
    }) },
  }
}

type CanUseNeighbor = (index: number, card: string) => boolean

export function restoreScroll(container: HTMLDivElement, scroll: BoardScroll, canUseNeighbor: CanUseNeighbor = () => true) {
  const viewport = container.closest('.board-viewport')
  if (viewport) viewport.scrollTop = scroll.viewportTop ?? 0
  container.scrollLeft = scroll.left
  container.querySelectorAll(laneList).forEach((lane, index) => {
    lane.scrollTop = scroll.tops[index] || 0
    const anchor = scroll.lanes?.[index]?.anchor
    if (!anchor) return
    const card = findCard(lane, anchor.card) || (canUseNeighbor(index, anchor.card) ? cardAt(lane, anchor.index) : undefined)
    if (card) lane.scrollTop += card.getBoundingClientRect().top - lane.getBoundingClientRect().top - anchor.offset
  })
}

export function findCard(container: Element, href: string) {
  return container.querySelector<HTMLAnchorElement>(`a[href="${CSS.escape(href)}"]`)
}

function cardAt(lane: Element, index: number) {
  const cards = lane.querySelectorAll<HTMLAnchorElement>('.lane-card')
  return cards[Math.min(index, cards.length - 1)]
}

export function readSelection(container: HTMLDivElement, card: HTMLAnchorElement): BoardSelection | undefined {
  const lanes = Array.from(container.querySelectorAll('.lane-items'))
  const lane = card.parentElement
  if (!lane) return
  const laneIndex = lanes.indexOf(lane)
  if (laneIndex >= 0) return { lane: laneIndex, index: Array.from(lane.children).indexOf(card) }
}

export function neighborCard(container: HTMLDivElement, selection?: BoardSelection) {
  if (!selection) return
  const lanes = Array.from(container.querySelectorAll('.lane-items'))
  const original = lanes[selection.lane]
  const sameLane = original && cardAt(original, selection.index)
  if (sameLane) return sameLane
  const nearest = lanes
    .map((lane, index) => ({ card: cardAt(lane, 0), distance: Math.abs(index - selection.lane) }))
    .filter(({ card }) => card)
    .sort((left, right) => left.distance - right.distance)
  return nearest[0]?.card
}

export function rememberCard(event: MouseEvent<HTMLDivElement>) {
  const card = (event.target as Element).closest<HTMLAnchorElement>('a')
  if (!card || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return
  const observerBoard: BoardPosition = {
    path: currentPath(),
    card: card.pathname + card.search,
    selection: readSelection(event.currentTarget, card),
    ...readScroll(event.currentTarget),
  }
  history.replaceState({ ...history.state, observerBoard }, '')
}
