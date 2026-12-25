package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"hash/crc32"
	"strings"

	"github.com/zoumo/mass/superagent/core/pkg/model"
)

const boardPageSize = 50

const boardCountCacheSize = 128

type boardRevision struct {
	Revision string `json:"revision"`
}

type boardScope struct {
	Status    string
	Filter    string
	Kind      string
	Completed bool
	Search    string
}

func (scope boardScope) shows(kind string) bool {
	switch scope.Filter {
	case "all":
		return true
	case "attention":
		return scope.Status == "blocked" || (scope.Status == "active" && kind == "issue")
	default:
		return scope.Completed || (scope.Status != "completed" && scope.Status != "canceled")
	}
}

type boardKey struct {
	CreatedAt string `json:"createdAt"`
	ID        string `json:"id"`
	Type      string `json:"type" enum:"issue,ticket"`
}

type boardCard struct {
	CreatedAt        string `json:"createdAt"`
	ID               string `json:"id"`
	Type             string `json:"type" enum:"issue,ticket"`
	Title            string `json:"title"`
	Status           string `json:"status" enum:"active,blocked,completed,canceled"`
	UpdatedAt        string `json:"updatedAt,omitempty"`
	TicketCount      *int   `json:"ticketCount,omitempty" doc:"Total children of an Issue"`
	CompletedTickets *int   `json:"completedTickets,omitempty" doc:"Completed children of an Issue"`
	IssueID          string `json:"issueId,omitempty" doc:"Parent ID of a Ticket"`
	IssueTitle       string `json:"issueTitle,omitempty" doc:"Parent title or parent ID of a Ticket"`
}

func (card boardCard) key() boardKey {
	return boardKey{CreatedAt: card.CreatedAt, ID: card.ID, Type: card.Type}
}

type boardPage struct {
	Revision   string      `json:"revision"`
	Total      int         `json:"total" doc:"Number of matching cards in the lane"`
	BaseTotal  int         `json:"baseTotal" doc:"Cards in the lane after the display mode, before search and type filters"`
	Items      []boardCard `json:"items" nullable:"false"`
	NextCursor string      `json:"nextCursor,omitempty"`
}

type boardCounts struct {
	total     int
	baseTotal int
}

type boardCountKey struct {
	revision  string
	search    [sha256.Size]byte
	status    string
	filter    string
	kind      string
	completed bool
}

type boardCountCache struct {
	entries map[boardCountKey]boardCounts
	order   [boardCountCacheSize]boardCountKey
	next    int
}

// The Board reader leases a single SQLite connection for the entire callback,
// serializing cache access and binding each value to the snapshot that counted it.
func (cache *boardCountCache) put(key boardCountKey, counts boardCounts) {
	if cache.entries == nil {
		cache.entries = make(map[boardCountKey]boardCounts, boardCountCacheSize)
	}
	delete(cache.entries, cache.order[cache.next])
	cache.entries[key] = counts
	cache.order[cache.next] = key
	cache.next = (cache.next + 1) % len(cache.order)
}

type boardCursor struct {
	Scope    boardScope
	Revision string
	After    boardKey
}

func (cursor boardCursor) encode() (string, error) {
	payload, err := json.Marshal(cursor)
	if err != nil {
		return "", err
	}
	checked := binary.BigEndian.AppendUint32(payload, crc32.ChecksumIEEE(payload))
	return base64.RawURLEncoding.EncodeToString(checked), nil
}

func parseBoardCursor(raw string, scope boardScope) (boardCursor, error) {
	var cursor boardCursor
	if raw == "" {
		return cursor, nil
	}
	invalid := model.Problem("invalid_argument", "invalid or mismatched board cursor")
	if strings.ContainsAny(raw, "\r\n") {
		return cursor, invalid
	}
	checked, err := base64.RawURLEncoding.Strict().DecodeString(raw)
	if err != nil || len(checked) <= 4 {
		return cursor, invalid
	}
	payload, checksum := checked[:len(checked)-4], checked[len(checked)-4:]
	if crc32.ChecksumIEEE(payload) != binary.BigEndian.Uint32(checksum) ||
		decodeStrict(payload, &cursor) != nil || cursor.Scope != scope || cursor.Revision == "" ||
		cursor.After.CreatedAt == "" || cursor.After.ID == "" ||
		(cursor.After.Type != "issue" && cursor.After.Type != "ticket") ||
		(scope.Kind != "all" && cursor.After.Type != scope.Kind) || !scope.shows(cursor.After.Type) {
		return boardCursor{}, invalid
	}
	return cursor, nil
}

func (s *Store) boardRevision(ctx context.Context) (string, error) {
	var revision string
	err := s.persistence.ReadBoard(ctx, func(_ *sql.Tx, snapshotRevision string) error {
		revision = snapshotRevision
		return nil
	})
	if err != nil {
		return "", storageError()
	}
	return revision, nil
}

func (s *Store) boardLane(ctx context.Context, scope boardScope, rawCursor string) (boardPage, error) {
	cursor, err := parseBoardCursor(rawCursor, scope)
	if err != nil {
		return boardPage{}, err
	}
	var page boardPage
	err = s.persistence.ReadBoard(ctx, func(tx *sql.Tx, revision string) error {
		if cursor.Revision != "" && cursor.Revision != revision {
			return model.Problem("conflict", "board cursor is stale")
		}
		// Count only after validating the cursor against the transaction's
		// revision. A cache miss can be served from that same snapshot.
		key := boardCountKey{
			revision: revision, status: scope.Status, filter: scope.Filter, kind: scope.Kind, completed: scope.Completed,
			search: sha256.Sum256([]byte(scope.Search)), // Keep retained key size fixed.
		}
		counts, ok := s.boardCounts.entries[key]
		if !ok {
			var err error
			counts, err = readBoardCounts(ctx, tx, scope)
			if err != nil {
				return err
			}
			s.boardCounts.put(key, counts)
		}
		var err error
		page, err = readBoardSnapshot(ctx, tx, scope, cursor.After, revision, counts)
		return err
	})
	if err != nil {
		if problem, ok := errors.AsType[*model.Error](err); ok {
			return boardPage{}, problem
		}
		return boardPage{}, storageError()
	}
	return page, nil
}

type boardSource struct {
	kind       string
	base       string
	search     string
	parentJoin string
}

const (
	// This status expression matches the Board lane indexes in storage.
	boardStatusFilter = ` WHERE CASE WHEN json_valid(source.body) THEN json_extract(source.body,'$.status') END=:status`
	boardParentTitle  = `CASE WHEN json_valid(parent.body) THEN parent.body->>'$.title' END`
	boardSelfMatch    = `instr(mass_board_lower(CASE WHEN json_valid(source.body) THEN source.body->>'$.title' END),:search)>0 OR instr(mass_board_lower(source.id),:search)>0`
)

var boardSources = [...]boardSource{
	{kind: "issue", base: " FROM issues source", search: boardSelfMatch},
	{
		kind: "ticket", base: " FROM tickets source",
		parentJoin: " LEFT JOIN issues parent ON parent.id=source.issue_id",
		search: boardSelfMatch + ` OR instr(mass_board_lower(` + boardParentTitle + `),:search)>0
 OR instr(mass_board_lower(source.issue_id),:search)>0`,
	},
}

func (source boardSource) matching(search string) string {
	if search == "" {
		return source.base + boardStatusFilter
	}
	return source.base + source.parentJoin + boardStatusFilter + " AND (" + source.search + ")"
}

func (source boardSource) keys(search string, after boardKey) string {
	query := "SELECT source.id,source.created_at,'" + source.kind + "' AS kind" + source.matching(search)
	if after.Type != "" {
		if source.kind > after.Type {
			query += " AND (source.created_at,source.id)<=(:afterAt,:afterID)"
		} else {
			query += " AND (source.created_at,source.id)<(:afterAt,:afterID)"
		}
	}
	return "SELECT * FROM (" + query + " ORDER BY source.created_at DESC,source.id DESC LIMIT :lookahead)"
}

const (
	boardOrder   = " ORDER BY created_at DESC,id DESC,kind ASC"
	boardPreview = `
 SELECT page.created_at,page.id,page.kind,
 coalesce(CASE WHEN json_valid(issue.body) THEN issue.body->>'$.title' END,
          CASE WHEN json_valid(ticket.body) THEN ticket.body->>'$.title' END,''),
 coalesce(issue.updated_at,ticket.updated_at,''),
 coalesce(ticket.issue_id,''),coalesce(nullif(` + boardParentTitle + `,''),ticket.issue_id,''),
 CASE WHEN page.kind='issue' THEN (SELECT count(*) FROM tickets WHERE issue_id=page.id) END,
 CASE WHEN page.kind='issue' THEN (SELECT count(*) FROM tickets WHERE issue_id=page.id
 AND CASE WHEN json_valid(body) THEN json_extract(body,'$.status') END='completed') END,
 (SELECT count(*)>:pageSize FROM ranked)
 FROM (SELECT * FROM ranked` + boardOrder + ` LIMIT :pageSize) page
 LEFT JOIN issues issue ON page.kind='issue' AND issue.id=page.id
 LEFT JOIN tickets ticket ON page.kind='ticket' AND ticket.id=page.id
 LEFT JOIN issues parent ON parent.id=ticket.issue_id
 ORDER BY page.created_at DESC,page.id DESC,page.kind ASC`
)

func readBoardCounts(ctx context.Context, tx *sql.Tx, scope boardScope) (boardCounts, error) {
	var counts boardCounts
	status := sql.Named("status", scope.Status)
	search := sql.Named("search", scope.Search)
	for _, source := range boardSources {
		if !scope.shows(source.kind) {
			continue
		}
		var count int
		if err := tx.QueryRowContext(ctx, "SELECT count(*)"+source.base+boardStatusFilter, status).Scan(&count); err != nil {
			return boardCounts{}, err
		}
		counts.baseTotal += count
		if scope.Kind != "all" && scope.Kind != source.kind {
			continue
		}
		if scope.Search != "" {
			if err := tx.QueryRowContext(ctx, "SELECT count(*)"+source.matching(scope.Search), status, search).Scan(&count); err != nil {
				return boardCounts{}, err
			}
		}
		counts.total += count
	}
	return counts, nil
}

func readBoardSnapshot(ctx context.Context, tx *sql.Tx, scope boardScope, after boardKey, revision string, counts boardCounts) (boardPage, error) {
	page := boardPage{Revision: revision, Items: []boardCard{}, Total: counts.total, BaseTotal: counts.baseTotal}
	var branches []string
	for _, source := range boardSources {
		if scope.shows(source.kind) && (scope.Kind == "all" || scope.Kind == source.kind) {
			branches = append(branches, source.keys(scope.Search, after))
		}
	}
	if len(branches) == 0 {
		return page, nil
	}

	query := "WITH ranked AS MATERIALIZED (" + strings.Join(branches, " UNION ALL ") + boardOrder + " LIMIT :lookahead)" + boardPreview
	rows, err := tx.QueryContext(ctx, query, sql.Named("status", scope.Status), sql.Named("search", scope.Search),
		sql.Named("afterAt", after.CreatedAt), sql.Named("afterID", after.ID),
		sql.Named("lookahead", boardPageSize+1), sql.Named("pageSize", boardPageSize))
	if err != nil {
		return boardPage{}, err
	}
	defer rows.Close()
	var hasMore bool
	for rows.Next() {
		var card boardCard
		card.Status = scope.Status
		if err := rows.Scan(&card.CreatedAt, &card.ID, &card.Type, &card.Title, &card.UpdatedAt, &card.IssueID, &card.IssueTitle,
			&card.TicketCount, &card.CompletedTickets, &hasMore); err != nil {
			return boardPage{}, err
		}
		page.Items = append(page.Items, card)
	}
	if err := rows.Err(); err != nil {
		return boardPage{}, err
	}
	if hasMore {
		cursor := boardCursor{Scope: scope, Revision: revision, After: page.Items[len(page.Items)-1].key()}
		page.NextCursor, err = cursor.encode()
		if err != nil {
			return boardPage{}, err
		}
	}
	return page, nil
}
