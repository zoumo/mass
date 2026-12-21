# Superagent Web UI and UX standard

The console opens at `/console/` on the Issue and Ticket board. Use this
standard when building or reviewing a console view. See
[local development](../../README.md#develop-the-web-locally) for startup and
[Core API](../api/core.md#session-chat) for Session access rules.

## Navigation and spacing

Use one sticky left rail for global navigation. Give each icon link an
accessible name and mark the current page with `aria-current="page"`. Keep
the page heading available to assistive technology. Start the visible content
directly in the workspace, without a full-width header. Put local titles,
filters and actions beside the content they affect.

The [workspace](../../web/src/observe/observe.css) owns the outer padding.
Components own their internal spacing and scrolling. Use a 4 px spacing scale
and allow 16 px between modules and between a local toolbar and its results.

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
Separate groups with space and subtle dividers. Limit each module to one
outer border.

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
unfinished scan after 1,000 pages stops that collection until the next poll.
Name the affected collection in an alert and keep its last complete snapshot.
If none exists, mark the data incomplete and show a dash for unknown empty
counts. Clear the alert when both reads succeed.

Set the gap between lanes to 14 px. Scroll the board horizontally and each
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
On small screens, let readers open a detail and return to the list.

Lead Issue and Ticket details with the object path, title and summary, then
show activity and related records. Put populated properties and links to
Sessions, Trace or Metrics alongside the body. At 900 px or less, stack the
dedicated detail layout. Keep a return path from the properties view.

On Trace and Metrics, show the query and source context before the results.
Give overview values enough room to scan, then show the waterfall and selected
span or the time series and sample values. Reduce columns as space narrows.
Distinguish empty, partial and unavailable data. Keep record links and the
route back to the source object available when the source is known.

## Sessions

The [Sessions workspace](../../web/src/observe/SessionsWorkspace.tsx) opens a
binding by ID. Give each pane a clear scrolling boundary.

| Pane | Contents |
| --- | --- |
| Left | Search, role filters, Issue grouping, paginated Session rows and the current selection. Include identifying information in accessible row names. |
| Center | Only the selected title in the header. Keep the transcript, feedback and permitted chat controls below it. |
| Right | Owner links, binding and archive state, IDs, namespace, name, last activity, Session details, receipts and the event stream toggle when available. |

Above 1180 px, give the summary a 260 px track and the conversation at least
320 px. The list starts at 390 px when space allows. Drag the divider or
focus it and press Left or Right to change the preferred width by 16 px.
Shift increases the step to 40 px. Home and End select 280 px and 560 px.
Remember the preference across reloads.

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

- Check the rail, padding and scroll boundaries at 1440 × 900, 1024 × 768
  and 390 × 844. Verify that long titles and IDs stay inside their panels.
- Exercise two long lanes, empty lanes and a late response from one collection.
  Check initial positioning, scroll manually, then wait for fresh data.
  Verify card destinations, parent links in details, counts and time fallbacks.
- Navigate by keyboard through the rail, lists and record links. Check focus,
  current selection, contrast and the return path after filtering or paging.
- Resize the Sessions list by pointer and keyboard, reload and cross both
  breakpoints. Check the title and summary for current, historical and
  unavailable bindings. Verify that only eligible bindings offer chat controls.
