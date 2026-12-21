# Superagent Web UI and UX standard — Bento Grid 2.0

The console opens at `/console/` on the Issue and Ticket board. Use this
standard when building or reviewing a console view. See
[local development](../../README.md#develop-the-web-locally) for startup and
[Core API](../api/core.md#session-chat) for Session access rules.

## Bento Grid 2.0 layout

Bento Grid 2.0 is the console's name for its adaptation of
[Setproduct's bento grid guide](https://www.setproduct.com/blog/bento-grid-layout-design-guide).
Start a new view by naming the reader's main task. Give it the largest area
and reserve smaller regions for selection and context. Add a pane only
when the reader needs it alongside the main task. Keep the number of
regions fixed as data grows. Append rows or events within their pane.

| Reader's task | Layout | Narrow reading order |
| --- | --- | --- |
| Browse Issues or Tickets | Keep rows in one list. Give the selected detail the remaining width and place properties beside the body. | Move properties below the body first. At the [list breakpoint](#issue-and-ticket-details), switch between list and detail. |
| Read Messages | Keep the Thread filter and count with the list. Show the selected message and its path together. | Switch between the list and detail at 760 px. |
| Follow an Issue conversation | Place the timeline between the Issue list and group information or message details. | Move context below the timeline, then move the list above it. |
| Follow a Session | Place the conversation between a resizable list and a compact summary. | Move the summary below the conversation first, then stack all three panes in source order. |
| Inspect telemetry | Give the Trace waterfall more space than span details. Place comparable Metrics plots side by side with sample values below each plot. | Keep source context and query controls above the results. Move span details below the waterfall. Stack Metrics plots in one column. |
| Compare states | The board is the exception to area-based priority. Keep four equal lanes for peer states. Omit hero panels and extra summary cards. | Preserve lane order and scroll sideways. |

Align adjacent regions along the top. Let the workspace set a common row
height for full-height panes and lanes. Let detail sections grow with their
content. Scroll long lists, transcripts and waterfall rows inside their
regions. Keep visual, DOM and keyboard order consistent as panes stack.

Use the [workspace spacing](#navigation-and-spacing) between modules and
tighter spacing within them. Match corner radii across peers and reduce
them inside a panel. Sessions uses a 12 px radius for panels and 8 px for rows.
Use whitespace and subtle dividers between groups, with at most one outer
border per module.

### Viewport height and scrolling

In Message, Issue, Ticket and Issue conversations, let the workspace fill
the dynamic viewport with 24 px of space above and below. A global alert
takes its actual height and gap inside those insets. Align the visible
panes and the first detail card at the top. Keep the bottom edges of
full-height panes aligned as the window grows or shrinks.

Keep short lists full height and size cards and properties to their content.
Scroll long lists, details, timelines and conversation context independently.
Keep filters, errors, pagination and bottom actions reachable even in a
short window. When panes stack, allow page scrolling in reading order.
When showing one pane at a time, give the visible pane the full available
height and remove its hidden peer from the layout.

For a new list and detail view, reuse the
[shared layout](../../web/src/observe/observe.css). Place `.split-view.message-layout`
directly inside `.workspace`, with `.object-scroll` inside `.object-list`
and a sibling `.detail-column`. Set `.has-selection` when the narrow view
shows the detail. Let the shell account for padding and alerts. Add the
route to the [browser layout checks](../../web/tests/workspace-height.spec.ts).

### Optional statistics grid

Use a grid of summary cards when readers need to compare a few statistics
of different importance. Keep the existing Metrics plots and four equal
board lanes in their own layouts. Choose each card's size by priority
(columns × rows).

- **1×1** — Give a supporting count just a short label and value.
- **2×1** — Give a secondary metric room for one comparison or a short trend.
- **2×2** — Reserve the largest area for the primary metric, its trend and
  the context needed to interpret it.

For example, a failure overview can group four cards in two rows.

```text
| Failure rate 2×2        | Latency 2×1             |
|                         | Calls 1×1  | Errors 1×1 |
```

Use a shared column width `w`, row height `h` and gap `g` within the grid.
A two-column card spans `2w + g`. A two-row card spans `2h + g`.
When the grid no longer fits, stack cards in priority order, reset both
spans to one and let the content determine each card's height.

### Sizing a Sessions workspace

With the default list width, subtract the rail and both side paddings first.
At 1440 × 900 px that leaves `1440 - 56 - 2 × 28 = 1328 px` across and
`900 - 2 × 24 = 852 px` high.

```text
1440 px viewport
| List 390      |10| Conversation 668         |10| Summary 250 |

390 px viewport
| List         310 |
| Conversation 310 |
| Summary      310 |
```

The divider takes 10 px. The [Sessions grid](../../web/src/observe/sessions-workspace.css)
includes the 10 px left margin in the 260 px summary track. The conversation gets
`1328 - 390 - 10 - 260 = 668 px`. At 390 px, each pane gets the full
`390 - 48 - 2 × 16 = 310 px` workspace width.

## Navigation and spacing

Use one sticky left rail for global navigation. Give each icon link an
accessible name and mark the current page with `aria-current="page"`. Keep
the page heading available to assistive technology. Start the visible content
directly in the workspace, without a full-width header. Put local titles,
filters and actions beside the content they affect.

Keep manual refresh and pause or resume controls in the rail on every
observer view, including the board. Show a visible pause indicator across
views. While paused and online, readers can refresh once and stay paused.

Require return links to stay on the same origin and target the console
root or a known console view. Preserve the source query. If the destination
is invalid, hide the link in Sessions and return to the object's detail
from its properties page.

The [workspace](../../web/src/observe/observe.css) owns the outer padding.
Components own their internal spacing and scrolling.
Use a 4 px spacing scale. The default gap between modules and between a
local toolbar and its results is 16 px. The Message, Issue and Ticket workspaces
use a 20 px gap between list and detail.

| Viewport width | Rail | Top padding | Padding per side | Board lane |
| --- | ---: | ---: | ---: | ---: |
| Above 900 px | 56 px | 24 px | 28 px | 300 px |
| 651–900 px | 56 px | 24 px | 18 px | 280 px |
| Up to 650 px | 48 px | 24 px | 16 px | 280 px or the available width, whichever is smaller |

## Visual hierarchy and interaction

Use the shared [color tokens](../../web/src/observe/workbench-tokens.css).
In the default dark palette, the rail (`--wb-rail`, `#0a0a0d`) frames the
canvas (`--wb-canvas`, `#101012`). Place neutral cards and panels
(`--wb-panel`, `#17171a`) on the canvas or a lane (`--wb-lane`, `#1b1b1d`).

- Use `--wb-text` for primary content and `--wb-muted` or `--wb-faint` for
  secondary content. Aim for 15–16 px semibold module headings, 13–14 px
  body text and 11–12 px metadata. Reserve 22–28 px for prominent values
  and detail titles.
- Reuse the [type and status labels](../../web/src/observe/WorkItemPresentation.tsx).
  Identify Issues with `--wb-issue` and Tickets with `--wb-ticket`. Pair
  status text with a marker or icon. Use `--wb-warning` for active,
  `--wb-danger` for blocked, `--wb-success` for completed and
  `--wb-muted-status` for canceled. Keep status color local to the indicator.
- Use `--wb-link` for links and `--wb-panel-raised` for hover feedback.
  Keep the current item selected (`--wb-selected`, `#2f2f33`) after the
  pointer leaves. Give keyboard focus a visible outline using `--wb-focus`.
  Keep small text at or above 4.5:1 contrast against its rendered background,
  including hover and selection.
- Fill the entire current item with `--wb-selected` and emphasize its label
  or icon. Never highlight a single edge of a filter, row, card or detail
  panel with a border, inset shadow or decorative strip. Keep dividers,
  flow connectors, block quotes and status indicators legible.
- In Sessions, select Ticket and a session, then move the pointer away.
  Check that each current link exposes `aria-current`, retains its fill and
  text emphasis, and keeps its original dimensions and edges. Repeat on
  the Ticket and Issue conversation lists. Tab back to each link and verify
  that the focus outline is visible on all four sides, even at a scroll boundary.
- Use links for navigation and buttons for actions. Keep disabled actions
  visibly distinct and inoperable. Announce pending states with `role="status"`
  and read failures with `role="alert"`. Identify stale results when a refresh
  fails. Keep names, status text and focus visible or accessible independently
  of color and pointer hover.

## Board

The [default board](../../web/src/observe/BoardView.tsx) contains only four
lanes in this order — active, blocked, completed, canceled. Keep every lane
in place. An empty lane shows just its heading and zero count. Leave collection
controls and manual pagination on the list pages.

On entry and refresh, follow each collection's cursors in sequence. Replace
its snapshot only after the last page so lane counts, parent titles and
Ticket progress include later pages. A failed read, repeated cursor or
unfinished scan after 1,000 pages stops that collection until the next
manual refresh or poll. Name the affected collection in an alert and keep
its last complete snapshot.
If none exists, mark the data incomplete and show a dash for unknown empty
counts. Clear the alert when both reads succeed.

Use a 14 px lane radius and a 14 px gap. Scroll the board horizontally and each
card list vertically. Keep the 48 px lane headers in view. Once both collections
have complete snapshots, bring the first nonempty lane into view only
if it is clipped or off screen. Keep the initial position if all lanes are
empty. Subsequent refreshes preserve the reader's position.

Make each card a single link to its detail page. Use 12 px padding, a 10 px
radius and 8 px between rows. Present the following information in order.

1. Type and status, followed by the uppercase ID.
2. A 14 px title spanning up to three lines. Fall back to the object ID.
3. For a Ticket with a parent, the Issue title or its ID if the title is missing.
4. For an Issue with loaded Tickets, the completed count over the total.
   Otherwise show the update time, falling back to the creation time.

## Lists, details and observability

Keep row titles, status and timestamps aligned across lists. Keep search,
filters and pagination near the rows they affect. Preserve the selected
record and filter context across deep links and browser navigation.

### Issue and Ticket details

On viewports wider than 760 px, keep the scrollable list beside the detail,
including when a link selects a record by ID. At 760 px or less, show one
at a time. Focus the detail when it opens and provide a link back to the
list. On return, restore the loaded pages and scroll position, then focus
the selected row.

Align the list, overview card and content-sized properties panel at the top
for both the default selection and explicit IDs. Put the ID beside the
type and status in the overview. Use the rail for board navigation and
keep copy and parent links in the overview.

Follow the metadata with the title and summary. Keep the Issue activity and
Ticket progress diagrams available from both lists and deep links. Let
readers inspect deliveries, returns and replies, follow related records
and load earlier Ticket Sessions.

Show populated properties and links to Sessions and Metrics beside the body.
When the **detail column** is 840 px wide or narrower, stack properties below
the body. The separate properties page always links back to the original
detail with its filters. Show loading or error feedback until a record is
available, then offer its actions.

Load Issue subtasks in pages of 50. While a cursor remains, label the count
as the number loaded and offer the next page. Show the total after the
last page arrives.

### Issue conversations

Above 850 px, apply the [viewport rules](#viewport-height-and-scrolling)
to all three panes. Keep search, pagination and
the jump to the latest message accessible as the viewport changes.
At 850 px or less, place context below the timeline. At 610 px or less,
move the Issue list above the timeline and scroll its rows horizontally.

### Trace and Metrics

Show the query and source context before the results. Restore the original
filters when a valid return URL also matches the object type and ID.
Otherwise link directly to the known Issue or Ticket. Distinguish empty,
partial and unavailable results.

Keep the selected span, MCP tool filter, zoom and collapsed branches in the
Trace URL. Reuse the loaded Trace when these controls change. Jumping to a
parent clears the tool filter, expands the tree and brings the selected
parent into view at the current zoom. A query for a different Trace ID
derives its source from the new Trace's events. At viewport widths up to
900 px, place span details below the waterfall.

At viewport widths up to 820 px, [Metrics plots](../../web/src/observe/performance.css)
stack in a single column. Clicking a plot or moving the sample slider by keyboard saves
the timestamp in the URL. Hovering previews the nearest sample while keeping
the saved timestamp. Reloading restores the saved sample if it is available.

## Sessions

The [Sessions workspace](../../web/src/observe/SessionsWorkspace.tsx) opens a
binding by ID. Give each pane a clear scrolling boundary.

| Pane | Contents |
| --- | --- |
| Left | Search, role filters, Issue grouping, paginated Session rows and the current selection. Include identifying information in accessible row names. |
| Center | Only the selected title in the header. Keep the transcript, feedback and permitted chat controls below it. |
| Right | Owner links, binding and archive state, IDs, namespace, name, last activity, Session details, receipts and the event stream toggle when available. |

When opened from an Issue or Ticket, read pages in sequence until the list
contains the selected binding or reaches the end. If the link omits a binding
ID, stop at the first matching page. On a failed read or repeated cursor,
keep the loaded rows, show an alert and pause automatic paging until the
reader retries or the list refreshes.

Above 1180 px, give the summary a 260 px track and the conversation at least
320 px. The list starts at 390 px when space allows. Drag the divider or
focus it and press Left or Right to change the preferred width by 16 px.
Shift increases the step to 40 px. Home and End select 280 px and 560 px.
Save the width on pointer release or keyboard adjustment. If the pointer
action is canceled or the reader leaves Sessions mid-drag, restore the
previous cursor and text selection settings and keep the saved preference.

At 821–1180 px, move the summary below the conversation. At 820 px or less,
stack the list, conversation and summary in that order, hide the divider
and limit the scrolling list of rows to 30% of the viewport height.

## Acceptance

After [preparing the development environment](../../../docs/development.md),
run `npm run build` in `superagent/web` for type checking and bundling.
From the repository root, run `git diff --check` and
`bash scripts/test-superagent-web.sh`. The browser suite includes
[board scrolling](../../web/tests/board.spec.ts) and
[Sessions layout and access](../../web/tests/sessions-workspace.spec.ts).

After building the Web assets, run the [viewport](../../web/tests/workspace-height.spec.ts),
[selection and focus](../../web/tests/selection.spec.ts) and
[event card border](../../web/tests/session-chat.spec.ts) checks from the
repository root. The offline System Testing job includes these checks in
the full Playwright suite.

```sh
bash scripts/test-superagent-web.sh workspace-height.spec.ts selection.spec.ts session-chat.spec.ts \
  --grep 'workspace-height\.spec\.ts|selection\.spec\.ts|Live tool revisions'
```

- In Message, Issue, Ticket and Issue conversations, wait for the selected
  content to load. Shrink and enlarge the window with short and overflowing
  content. Check the 24 px insets, aligned top edges and page dimensions.
  Scroll each pane to the end and verify that adjacent panes stay put.
  Exercise filters and read errors at low heights. On narrow screens,
  check list return, the selected row and access to stacked content.
- For an [optional statistics grid](#optional-statistics-grid), measure
  each two-cell span against two single cells plus one gap. Check that
  1×1 cards show only a label and value. At 390 px, verify that the primary
  metric appears first, labels and values fit, and the grid needs no
  horizontal scrolling.
- At 1440 × 900 with the default list width, compare the Sessions pane
  bounds with the [sizing example](#sizing-a-sessions-workspace). Check
  that all three share top and bottom edges. Scroll the transcript and
  verify that the list and summary stay put.
- At 1024 × 768 and 390 × 844, check rail width, padding and scroll
  boundaries. Tab through each view and compare focus order with the
  [layout table](#bento-grid-20-layout). Check that long titles and IDs stay
  inside their panels and the page fits the viewport width.
- Exercise two long lanes, empty lanes and a late response from one collection.
  Verify that all four lanes stay equal in width as the board scrolls sideways.
  Check initial positioning, scroll manually, then wait for fresh data.
  Verify card destinations, parent links in details, counts and time fallbacks.
- Navigate by keyboard through the rail, lists and record links. Check focus,
  current selection and contrast. In the [object workspace](../../web/tests/object-workspace.spec.ts),
  load the 51st subtask and verify the total. Open the 51st Ticket from a
  filtered list and return. Check the properties link, filters and read errors.
- Exercise [Trace and Metrics navigation](../../web/tests/observability-navigation.spec.ts).
  Jump from a tool span to its parent, query a different Trace, and follow
  a source link. Select a sample, hover over another and reload.
- Check Sessions paging after a failed request and a repeated cursor. Verify
  recovery on manual retry and on the next poll.
- Resize the Sessions list by pointer and keyboard, interrupt a drag, reload
  and cross both breakpoints. Check the title and summary for current,
  historical and unavailable bindings. Verify that only eligible bindings
  offer chat controls.
