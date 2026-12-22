# Superagent Web UI and UX standard — Bento Grid 2.0

The console opens at `/console/` on the Issue and Ticket board. Use this
standard when building or reviewing a console view. See
[local development](../../README.md#develop-the-web-locally) for startup and
[Core API](../api/core.md#session-chat) for Session access rules.

## Bento Grid 2.0 layout

Bento Grid 2.0 is the console's name for its adaptation of
[Setproduct's bento grid guide](https://www.setproduct.com/blog/bento-grid-layout-design-guide).
Give the reader's main task the largest area. Align adjacent panes at the
top and keep keyboard order consistent with the reading order when panes
stack. Keep board lanes equal and let lists grow inside their own panes.

### Viewport height and scrolling

The [workspace](../../web/src/observe/observe.css) owns outer spacing.
Use 24 px above the content and a 4 px spacing scale with 16 px between
modules. In Message and Issue or Ticket details, keep a 24 px bottom
inset and subtract the height of any global alert from the available space.
Center the workspace inside the main column. Cap its outer width at
1,680 px and its single-screen content height at 1,080 px, excluding
the two 24 px insets. Keep the pane limits in [Resizable panes](#resizable-panes)
at every screen size. Size ordinary cards to their content up to 1,080 px
and scroll long content inside the card. Keep board lanes independently
scrollable with at least 260 px for the board viewport.
Keep filters, errors, pagination and bottom actions reachable in short
windows. Allow the page to scroll when panes stack.

| Viewport width | Padding per side | Board lane width |
| --- | ---: | ---: |
| Above 900 px | 28 px | 300 px |
| 651–900 px | 18 px | 280 px |
| Up to 650 px | 16 px | Up to 280 px, limited by the available width |

### Complete collections

Choose the presentation for each component by how people use the
collection. For a complete collection, follow every cursor automatically
and publish the rows and total together after the final page. Show only
the total beside the heading. Reject repeated cursors and stop with a
read error if 1,000 pages still leave a continuation. On failure, flag
any previous complete snapshot as stale and allow a refresh to retry.

### Incremental browsing

Use a fixed batch by default. Offer a page size selector only when the
task calls for one. The recent Router messages list is the sole current
example. Keep the heading accessible, scroll the body independently
and place a manual load action at the bottom when more rows are
available. Reserve space for the scrollbar. Appending a page, including
the last one, may move a card edge or a neighboring card by at most
1 CSS pixel.

| Card | Outer height |
| --- | --- |
| Issue activity, Ticket progress, recent Router messages, Message path and diagnostic table | `clamp(280px, 52dvh, 560px)` |
| Issue and Ticket flows | `clamp(420px, 60dvh, 640px)` |
| Router flow | `clamp(240px, 38dvh, 420px)` |
| Expanded routing events and saved diagnostic history | `clamp(260px, 42dvh, 384px)` |

Allow the heading controls to wrap. Keep at least 96 px for the body,
allowing the card itself to scroll when the controls need more space.
Message and Sessions lists use the available pane height on desktop.

| Collection | Rows per read |
| --- | ---: |
| All Sessions, Ticket flow Session bindings, Ticket progress and routing events | 20 |
| Recent Messages and diagnostic tables | 50 |
| Issue activity | 10 |
| Message path Ticket references and channel receipts | 6 |
| Manual board Issues and Tickets | 100 each |
| Recent Router messages | 20 by default, with 50 and 100 available |

Keep the Router limit in the URL and on every continuation. Changing it
starts the list on its first page and retains the selected message and
the diagram. Restore the previous limit and scroll position on return.
Keep the diagram's original read size and continuation across navigation
and reloads, even when the list uses a different size.
Keep filters, loaded rows and retry actions on read failure. Preserve the
automatic board scan and contextual Session lookup rules.

Show three flow lanes initially. Each click reveals up to three more.
Use loaded rows first and read at most one additional source page per
click. A sparse page can leave another manual continuation. Keep the
list and diagram visible ranges independent while sharing matching reads.
Keep the diagram's order and expanded details across appends. Use stable
identities within each object and filter. Update existing details in
place on a poll and append new identities at the end. Retry a failed
read from its cursor. A manual refresh starts a fresh snapshot after a
successful read. If a manual refresh arrives during a continuation,
finish the continuation first and apply the latest refresh to all sources.

For Issue activity, choose representative deliveries, returns and
Ticket actions once per snapshot. Use descending server `seq` for the
remaining records in each batch. Include each activity ID once.
For Ticket progress, include creation, Sessions with the current binding
first, and replies. Append new lanes after
those already displayed, even when older Sessions arrive after replies.
Count each lane once and skip events other than replies. A Router
message can contribute several lanes. A selected message limits the
diagram to its own lanes. On each update, replace obsolete outcomes and
targets with the selected message's current routing result.

In diagnostics, show each saved Session history page in full using the
protocol's fixed 50-event reads. Keep live previews synchronized
separately. In the Session transcript, prepend
whole protocol pages and preserve grouped records, expanded state,
the reading anchor and the live synchronization checkpoint.

### Scrollbars

Use the [shared scrollbar styles](../../web/src/observe/observe.css) on
both axes. Let each container set its own overflow and scroll boundaries.
Use a `var(--line)` thumb on a transparent track. With forced colors or
a system contrast preference, let the browser choose the colors and size.

| Context | Native width | WebKit fallback width and height |
| --- | --- | --- |
| Standard — page, panels, board, lanes, dialogs and transcripts | `thin` | 8 px |
| Compact — navigation rail, popovers, subtask lists and code blocks | `thin` | 6 px |

The browser resolves `thin` for the platform and controls when overlay
scrollbars appear. Use the pixel sizes only in browsers that support
WebKit scrollbar styling and lack `scrollbar-color`.

Keep the rail's vertical scroll area inside its assigned grid column.
Leave the scrollbar and resize handle independently operable. Keep the
focus ring inside each control, including at the ends of a scroll area.

### Optional statistics grid

Use a 1×1 card for a label and count, 2×1 for a comparison or short trend
and 2×2 for the primary metric and its context. Each two-cell span includes
the gap between cells. Stack cards in priority order when space runs out.

## Navigation and spacing

Use a sticky left rail for Board, Sessions, Router, Message, Trace, Metrics
and Watchdog. Keep pause or resume, manual refresh and Diagnostics at the
bottom. Show the paused state across views. While paused and online,
readers can refresh once and stay paused.

Give every link an accessible name. Mark the current view with
`aria-current="page"` and keep Board selected on Issue and Ticket details.
Below 136 px, use 38 × 38 px icon controls. At 136 px and above, place
each icon and label in a single 38 px high control with one selection fill.
Measure the full rail width before subtracting the scrollbar.

At viewport widths up to 760 px, collapse the rail to 56 px and hide its
resize handle. Use 48 px on screens up to 650 px wide and over 520 px tall.
The extra space in shorter windows keeps controls clear of the scrollbar.

### Resizable panes

Use the shared [resize handle](../../web/src/observe/PaneResizer.tsx).
All sizes below are CSS pixels. The minimum reading width applies while
the panes sit side by side.

| Adjustable pane | Default | Range | Minimum reading width | Handle |
| --- | ---: | ---: | --- | ---: |
| Navigation | 56 | 56–240 | 700 for the main column | 10 at the rail edge |
| Sessions list | 390 | 280–560 | 350 for the conversation | 10 |
| Session summary | 260 | 220–420 | 350 for the conversation | 10 |
| Message list | 320 | 260–560 | 360 for the message | 16 |
| Shared Issue and Ticket sidebar | 280 | 220–420 | 520 for the detail | 16 |
| Trace span details | 300 | 220–420 | 400 for the waterfall | 14 |

Show the handle line on hover, keyboard focus or drag. Hide the handle when
its pane stacks or collapses. Drag the edge or focus it and use Left or
Right to move it by 16 px, or 40 px with Shift. Home and End select the
minimum and the current maximum. Clamp each pane to the available space
and restore its preferred width when space returns.

Save each preference on pointer release or keyboard adjustment. On pointer
cancellation, loss of window focus or unmount, release the drag and restore
the cursor and text selection settings. Keep the last saved preference.

## Visual hierarchy and interaction

Use the shared [color tokens](../../web/src/observe/workbench-tokens.css)
and [status labels](../../web/src/observe/WorkItemPresentation.tsx).

- Use neutral panels on the canvas. Set headings at 15–16 px, body text at
  13–14 px, metadata at 11–12 px and prominent values or titles at 22–28 px.
- Pair status text with an icon or marker. Use `--wb-issue` and `--wb-ticket`
  for type. Use warning, danger, success and muted status colors for active,
  blocked, completed and canceled work respectively.
- Use `--wb-panel-raised` on hover and `--wb-selected` across the selected
  item. Show a 2 px `--wb-focus` ring on all four sides of the keyboard
  target. Keep small text contrast at 4.5:1 or higher in each state.
- Use `<a href>` for navigation and buttons for actions such as copying
  and loading more. Announce pending states with `role="status"` and failures
  with `role="alert"`. Identify stale data.

### Lightweight links

Pair a small icon with a neutral label. Give both one transparent,
borderless hit area. On hover, highlight the whole target and use
`--wb-text` for its label. Keep the destination clear on touch screens.
Reserve `--wb-link` and persistent underlines for links within prose.

| Context | Presentation |
| --- | --- |
| Object references | Pair the type-colored icon with a `--wb-text` title. Use this for Router targets and Session owners. In a flow, make the linked node a single target and keep the type color on its icon and type label. |
| Related resources | Use the same 35 px row for every resource, including the parent Issue and expanded pull requests. Align the 14 px icons, 13 px medium labels and trailing arrows. Make the entire row clickable. Use a right chevron for navigation, rotate it down for an open group and use an up-right arrow for external targets. |
| Activity and event details | Show destinations such as Ticket, Session and Event record side by side. Use a 14 px icon, a 6 px gap, a 12 px medium `--wb-muted` label, a 6 px radius and a minimum height of 28 px. Wrap the group in narrow panes so each destination stays directly accessible. |
| Back navigation | Pair a left arrow with the destination in muted text. Restore the source filters, scroll position and focus on return. |
| External resources | Show a short label such as `zoumo/mass #203` and an up-right arrow. Underline the label on hover. Keep the full URL in the link target. |
| Trace IDs | Show long IDs in 12 px monospace with both ends visible, for example `8f23a1…c920`. Include the full ID in the accessible name and expose it on hover and focus. A separate copy button copies the complete value. Keep raw records intact. |
| Prose and Markdown | Use a 1 px underline with a 3 px offset. Increase its thickness to 2 px on hover. Apply this to both user and agent messages, descriptions and routing explanations. |

Use right arrows for flow direction. Name each destination once within
an action group. Keep copy and expand controls outside navigation links.

## Markdown and source text

Choose the presentation by what the reader needs to do.

| Context | Presentation |
| --- | --- |
| Message bodies, Issue summaries, status explanations, Ticket progress, routing reasons, replies, interaction descriptions and option prompts | Render completed Markdown with [MarkdownText](../../web/src/observe/StructuredContent.tsx). Offer the source toggle on message bodies. |
| Session history and live diagnostic previews | Render saved messages as static Markdown. Group live message and thinking chunks by type, message ID and source. Retire matching previews on save. When a session goes idle or offline, display unfinished previews as static text with their Markdown formatting. |
| Message subjects, activity summaries, flow labels, routing and receipt previews | Use [plain text previews](../../web/src/observe/markdownPreview.ts). Keep link labels, code text and word boundaries. Handle a preview cut inside formatting. |
| Channel originals, raw event fields, tool data and logs | Preserve literal text, whitespace and line breaks. Use plain labels for options, identifiers and status. |

Support Chinese emphasis, GFM tables, task lists, strikethrough, fenced
code and links. Keep HTML inert, suppress remote Markdown images and
filter link protocols. A source toggle shows the exact text supplied by
Core. Keep truncation notices visible in either view.

In details and diagnostics, wrap prose inside its pane and scroll wide
tables and code horizontally inside the block. Use the shared scrollbars.
Give table cells a minimum width of 7 em, 6 px vertical and 10 px horizontal
padding, a raised header and a 1 px divider in the shared line color.
Use 0.65 em between blocks and preserve nested list markers. Check the
[content scenarios](../../web/tests/content-markdown.spec.ts) at narrow
widths and with interleaved Session sources.

## Search

Keep input method editor (IME) drafts local until composition ends.
Preserve applied filters in the URL across reloads and history navigation.
Keep long queries editable and the clear action reachable on narrow screens.

### A. Persistent board search

Keep the field and the All / Issue / Ticket switch above the lanes.
Filter as the reader types. Match any part of an item's title or ID or
its parent Issue's title or ID, ignoring case. Combine `search` and `kind`
within the current board scope. Replace the current history entry on each
change. Use arrow keys to change type. Clear or Escape removes the text
and refocuses the field. With an empty field, Escape resets the type to All.

Announce the matching count and total for a complete, filtered snapshot.
Keep all four lanes and announce zero matches. Compute Issue progress and
parent titles from the complete collections. On a filter change, reset lane
scroll positions and reveal the first matching lane. Restore the previous
position when the reader clears all filters in the same visit.

### B. Expandable list search

In Sessions, Message and the Diagnostics message table, expand search from
the list heading and focus the input. Submit with Enter or the
search button. Collapse the field and show the applied query with a clear
button. Escape or collapse discards the draft and keeps the applied query.
Return keyboard focus to the search toggle. Announce empty results.

- Sessions searches names or IDs with `search`. Preserve the role filter,
  Issue grouping, selected binding and return context.
- Message and Diagnostics match a complete Thread ID with `threadId`.
  Changing the Thread starts a new Message selection. Keep the Thread
  scope in message links and on return to the list.

## Board

The [board](../../web/src/observe/BoardView.tsx) shows active, blocked,
completed and canceled lanes in that order. Keep empty lanes in place
with a heading and zero count.

Follow each collection's cursors in sequence. Replace its snapshot only
after the last page. On failure, a repeated cursor or an unfinished scan
after 1,000 pages, name the affected collection in an alert and keep its
last complete snapshot until a successful poll or manual refresh. Use a
dash for unknown empty counts when data is incomplete.

Use a 14 px gap and lane radius. Scroll the board horizontally and each
lane vertically under a 48 px header. Once both collections load, reveal
the first nonempty lane if clipped. Preserve the position on later polls.

Make each card a single detail link with 12 px padding, a 10 px radius
and 8 px between rows. Show type, status, uppercase ID and a 14 px title
of up to three lines. Fall back to the ID for missing titles, including
a Ticket's parent Issue. Show completed and total Tickets for Issues with
subtasks. Otherwise show the update time or, if absent, the creation time.

## Lists, details and observability

### Message

Show up to two lines of title. Place the source and receipt time below it
and center the message acceptance status at the right edge. Keep the
selected message and its path together. At viewport widths up to 760 px,
show one pane at a time. On return, restore the list position and focus
the selected row.

### Issue and Ticket details

Open board cards and related links directly at `/console/issue?id=…` or
`/console/ticket?id=…`. Load the selected object and its related records.
A legacy Ticket URL with only `issueId` opens the parent Issue. Other
Issue or Ticket URLs without an ID return to the board. The old
`/console/issue-conversation` route opens the matching Issue when given an
ID and the board otherwise.

Move focus into the detail on entry from a card. Keep the Board link
available through loading, errors and retry. Both this link and Board in
the rail return to the saved board URL. Restore its filters, horizontal
position, individual lane positions and card focus when the card still
exists. A direct visit falls back to `/console/board`.

Keep the sidebar sticky and independently scrollable. At a detail width
of 840 px or less, stack it below the body. The heading shortcut opens
`panel=properties` with a compact overview and the same actions. Accept a
`returnTo` only for the same object's detail. Otherwise rebuild the detail
URL with its `filter` or `issueId` scope.

Place the Board link, type, ID, status and copy action above the title.
Pair project and last activity, then Ticket runtime and model. Give
reasoning effort its own row. Wrap long values under the value column.
At overview widths up to 520 px, put actions above identity and stack
fields. Omit empty sections.

Keep the Issue summary and status explanation separate. Preserve activity
filters in the URL and link events to available Traces. Follow Ticket
status with the latest action, showing its local time only if it differs
from the last activity minute. Show current and historical Session records
in the Ticket progress flow. Use the sidebar action to open the current
conversation. Page earlier bindings independently of progress events.

Stack sidebar cards with 16 px gaps.

1. **Open Session** uses the Issue's `sessionBindingId` or the Ticket's
   `currentSessionBindingId` as `id`. Include `issueId`, any `ticketId`,
   `group=issue` and the source path and query as `returnTo`. Disable the
   action when the current binding is absent.
2. **Issue subtasks** always show the complete collection. Read 50
   Tickets per request automatically. Omit empty results. Fit the card
   to its contents up to `clamp(260px, 42dvh, 384px)` and scroll the list
   inside it. Link each ID, status and two-line title to Ticket details.
   One Tab from Open Session focuses the first Ticket. Enter opens it.
3. **Related resources** include channel receipts and registered pull
   requests for Issues, and the parent Issue and full record for Tickets.
   Use the short label “父 Issue” and expose the parent title or ID on
   hover and in the accessible name. Place subscription details below
   the pull request link, aligned with its label.
   Place Trace directly below Metrics using the same 35 px resource row,
   with an icon, a plain label and a trailing chevron. Link to the saved
   creation Trace of the Issue's current Session binding or the Ticket
   itself. Omit the row when that Trace is unavailable. Expose the source
   and full ID on hover and in the accessible name. Show a separate copy
   button on hover, keyboard focus and touch screens. Keep event Trace IDs
   inline with their own activity records.

### Trace and Metrics

Place query controls and source context above results. Restore source
filters when the return URL matches the object type and ID. Otherwise
link directly to the known Issue or Ticket.

Keep span selection, tool filter, zoom and collapsed branches in the Trace
URL. Reuse loaded data when controls change. A parent jump clears the tool
filter and reveals the parent at the current zoom. Derive context from
the new events on a Trace ID change. Stack span details below the waterfall
at viewport widths up to 900 px.

Stack [Metrics plots](../../web/src/observe/performance.css) at viewport
widths up to 820 px. Save the timestamp in the URL on click or keyboard
selection. Hover previews a sample. Reload restores the saved sample
when available.

## Sessions

The [Sessions workspace](../../web/src/observe/SessionsWorkspace.tsx) opens a
binding by ID. Give each pane a clear scrolling boundary.

| Pane | Contents |
| --- | --- |
| Left | Search, role filters, Issue grouping and paginated rows with accessible names. |
| Center | Selected title above the transcript, feedback and permitted chat controls. |
| Right | Owner links, binding and archive state, identifiers, last activity, Session details, receipts and event stream controls. |

Use a static avatar and a title of up to two lines. Place the role and
activity date below the title. Hide the clock in narrow rows and include
the full timestamp in the tooltip and accessible name.

Center the status at the right edge. Pair a static dot with the observed
work state for current bindings. Use green for idle, amber for running or
awaiting action and red for offline. Show unknown after 10 seconds without
a fresh observation. Use a muted history icon and the binding state for
historical bindings. Include current or historical ownership in the
accessible name. Reserve `aria-current` and the selection fill for the
selected row.

Validate Session return links against the same origin and known console
routes. Preserve the source query and hide invalid links. A standalone
chat links back to the Issue or Ticket that owns the Session.

When opened from an Issue or Ticket, read pages in sequence until the list
contains the selected binding or reaches the end. If the link omits a binding
ID, stop at the first matching page. On a failed read or repeated cursor,
keep the loaded rows, show an alert and pause automatic paging until the
reader retries or the list refreshes.

### Session usage

In the Sessions workspace and standalone chat, show only a context usage
ring next to one primary button. With a nonblank draft, the button sends
the message even during running work. With an empty or whitespace-only
draft, show Stop while connected and running, and disabled Send otherwise.
Disable Stop while cancellation is pending or acknowledged until the work
state changes. Ignore pointer clicks on Stop for 350 ms after clicking
or tapping Send to avoid accidental cancellation on a double tap.
Enter in the editor never cancels work. Where supported,
grow the editor with the draft up to 22% of the viewport height, then
scroll the text inside the editor. While running, show three pulsing dots
and “正在处理” at the end of the conversation, even before the first reply
and while drafting another message. Remove the row when idle. Keep interaction
and reconnection prompts in the conversation. Keep the keyboard hint right-aligned below the
composer. In read-only views, place
the ring beside the access notice. Context can shrink after compaction.
Show the percentage inside the panel only for a positive window. At 90% or above the ring
turns amber. Focus, tap or hover over the control to inspect context,
cumulative tokens and cache reads and writes. Move into the panel to keep it
open. Press Escape, tap outside or move away to close it. Cache counts are
already included in the total. Missing counters differ from reported zeros.
An omitted `contextUsage` means no context reading was reported. An explicit
`null` means the context is unknown and clears any previous reading, even
when the first response after a page reload contains `null`.
Without native totals, estimates cover reported turns and may omit earlier
activity. A later native reading can correct the estimate.

Refresh the selected binding on usage notifications, reconnect, return to
the tab and every ten seconds while visible and connected. History-only
views read once and allow manual retry. Label details as the latest saved
record, not a live measurement. Use the previous-record label while
disconnected, offline, closing, in an unknown state, showing history, or
waiting for a new reading after reconnect. Read-only Router observation
also needs a current idle, running, or requires-action state before showing
the latest-record label. Discard stale readings on identity mismatch.

### Chat messages

Render sent user messages and Agent replies with Streamdown and its CJK
plugin. Support headings, emphasis, lists, code and GFM tables in both
live messages and history. Combine adjacent text chunks per reply and
replace them with the final message. Keep closed CJK emphasis intact
while streaming. Render completed, interrupted and cancelled replies
and history as static Markdown. Open console links in the current tab
and isolate external links with `noopener noreferrer`.
Preserve the exact source in the original-text view and keep media and
tool blocks separate. Disable raw HTML, Markdown images and unsafe links.

Right-align sent user bubbles and size them to their content. As the
panes resize, cap each bubble, including padding and borders, at two
thirds of the available transcript width. Apply this limit only to sent
messages. Wrap long strings, JSON, inline and fenced code, and original
text. Allow wide tables to scroll horizontally within the message.

### Sizing a Sessions workspace

At 1440 × 900 px with default widths, the workspace is 1328 × 852 px.
The conversation gets `1328 − 390 − 10 − 10 − 260 = 658 px`. Align the
three panes at the top and bottom. Above 820 px viewport width, use a
minimum pane height of 440 px.

When the workspace content width falls to 960 px or less, place the
summary below the conversation. At viewport widths of 820 px or less,
stack list, conversation and summary in that order. Limit the scrolling
rows to 30% of the viewport height.

## Acceptance

After [preparing the environment](../../../docs/development.md), run
`npm run build` in `superagent/web`. Run `git diff --check` and
`bash scripts/test-superagent-web.sh` from the repository root.

- Check 1440, 1024, 390 and 320 px widths and both sides of the layout
  breakpoints. Resize each pane by pointer and keyboard. Cancel a drag,
  reload and check saved widths after shrinking and enlarging the window.
- At 320 px height, check rail labels at 135 and 136 px, tab through the
  last control and back, and check forced colors. Scroll both axes to their
  limits. Verify that adjacent lanes and panes stay put. In Sessions,
  drag the dividers and check that code wraps and wide tables scroll
  within the message.
- Exercise both [search patterns](#search) with IME input, keyboard
  navigation, no matches, clearing, refresh and browser history.
- Check [lightweight links](#lightweight-links) in both themes. At 320 px,
  reach every activity link by touch and keyboard. Follow a Router target,
  return to the same row, expand a resource group and copy a full Trace ID
  independently of opening its detail. Verify underlines in chat and prose.
- Open a [board card](../../web/tests/object-workspace.spec.ts), retry a
  failed read and verify the total and final link across multiple pages
  of subtasks. Follow properties and Session links.
  Verify return paths, focus and scroll restoration.
- Check [Session paging and access](../../web/tests/sessions-workspace.spec.ts)
  for current, historical and unavailable bindings. Check Message receipt
  placement and [short-window scrolling](../../web/tests/workspace-height.spec.ts).
- Exercise [Trace and Metrics navigation](../../web/tests/observability-navigation.spec.ts).
  Jump to a parent span, change Trace ID, follow a source link, select a
  sample and reload after previewing another.
