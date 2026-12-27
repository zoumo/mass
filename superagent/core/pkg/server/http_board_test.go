package server

import (
	"cmp"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"modernc.org/sqlite"

	"github.com/zoumo/mass/superagent/core/pkg/storage"
)

func startBoardHTTP(t *testing.T, config Config) (*Store, string) {
	t.Helper()
	store, err := OpenStore(t.Context(), config, TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	server := &Server{store: store, config: config}
	httpServer := httptest.NewUnstartedServer(nil)
	server.listener = httpServer.Listener
	httpServer.Config.Handler = server.guardHTTP(server.newHTTPAPI().router)
	httpServer.Start()
	t.Cleanup(httpServer.Close)
	return store, httpServer.URL
}

func getBoardRevision(t *testing.T, endpoint string) string {
	t.Helper()
	status, _, body := resourceRequest(t, endpoint, http.MethodGet, boardRevisionPath)
	require.Equal(t, http.StatusOK, status, "%s", body)
	var revision boardRevision
	require.NoError(t, json.Unmarshal(body, &revision))
	require.NotEmpty(t, revision.Revision)
	return revision.Revision
}

func getBoardLane(t *testing.T, endpoint string, values url.Values) boardPage {
	t.Helper()
	status, _, body := resourceRequest(t, endpoint, http.MethodGet, boardLanePath+"?"+values.Encode())
	require.Equal(t, http.StatusOK, status, "%s", body)
	var page boardPage
	require.NoError(t, json.Unmarshal(body, &page))
	require.NotEmpty(t, page.Revision)
	require.NotNil(t, page.Items)
	return page
}

const boardTestTime = "2026-12-25T12:00:00.000000000Z"

func addBoardIssue(t *testing.T, tx *sql.Tx, key, title, status, at string) string {
	t.Helper()
	var id string
	err := tx.QueryRowContext(t.Context(), `INSERT INTO work_items(type,title,workspace,status,revision,creation_key,created_at,updated_at)
 VALUES('issue',?,'',?,1,?,?,?) RETURNING id`, title, status, key, at, at).Scan(&id)
	require.NoError(t, err)
	return id
}

func addBoardTicket(t *testing.T, tx *sql.Tx, parent string, number int, title, status, at string) string {
	t.Helper()
	var id string
	err := tx.QueryRowContext(t.Context(), `INSERT INTO work_items(type,parent_id,title,workspace,status,revision,creation_key,created_at,updated_at)
 VALUES('ticket',?,?,'',?,1,?,?,?) RETURNING id`,
		parent, title, status, parent+"/"+strconv.Itoa(number), at, at).Scan(&id)
	require.NoError(t, err)
	return id
}

func TestBoardHTTPPagination(t *testing.T) {
	for _, sample := range []struct {
		name   string
		issues int
		total  int
	}{
		{name: "empty"},
		{name: "49 Issues", issues: 49, total: 49},
		{name: "50 Tickets", total: 50},
		{name: "51 Tickets", total: 51},
		{name: "101 mixed", issues: 55, total: 101},
	} {
		t.Run(sample.name, func(t *testing.T) {
			store, endpoint := startBoardHTTP(t, testStoreConfig(t))
			tx, err := store.beginTx(t.Context(), nil)
			require.NoError(t, err)
			defer tx.Rollback()
			parent := addBoardIssue(t, tx, "parent", "Parent", "completed", boardTestTime)
			var expected []boardKey
			for index := range sample.total {
				when := boardTestTime
				if index%2 == 0 {
					when = "2026-12-25T13:00:00.000000000Z"
				}
				kind := "issue"
				var id string
				if index < sample.issues {
					id = addBoardIssue(t, tx, strconv.Itoa(index), "Issue", "active", when)
				} else {
					kind = "ticket"
					id = addBoardTicket(t, tx, parent, index+1, "Ticket", "active", when)
				}
				expected = append(expected, boardKey{Type: kind, ID: id, CreatedAt: when})
			}
			require.NoError(t, tx.Commit())
			slices.SortFunc(expected, func(left, right boardKey) int {
				return cmp.Or(cmp.Compare(right.CreatedAt, left.CreatedAt), cmp.Compare(right.ID, left.ID), cmp.Compare(left.Type, right.Type))
			})

			query := url.Values{"status": {"active"}}
			revision := getBoardRevision(t, endpoint)
			var actual []boardKey
			for offset := 0; ; offset += boardPageSize {
				page := getBoardLane(t, endpoint, query)
				require.Equal(t, revision, page.Revision)
				require.Equal(t, sample.total, page.Total)
				require.Equal(t, sample.total, page.BaseTotal)
				require.Len(t, page.Items, min(boardPageSize, sample.total-offset))
				for _, card := range page.Items {
					require.Equal(t, "active", card.Status)
					if card.Type == "issue" {
						require.NotNil(t, card.TicketCount)
						require.NotNil(t, card.CompletedTickets)
						require.Zero(t, *card.TicketCount)
						require.Zero(t, *card.CompletedTickets)
						require.Empty(t, card.IssueID)
					} else {
						require.Equal(t, parent, card.IssueID)
						require.Equal(t, "Parent", card.IssueTitle)
						require.Nil(t, card.TicketCount)
					}
					actual = append(actual, card.key())
				}
				if offset+boardPageSize >= sample.total {
					require.Empty(t, page.NextCursor)
					break
				}
				require.NotEmpty(t, page.NextCursor)
				query.Set("cursor", page.NextCursor)
			}
			require.Equal(t, expected, actual)
			require.Equal(t, revision, getBoardRevision(t, endpoint))
		})
	}
}

func TestBoardHTTPFiltersAndProgress(t *testing.T) {
	type cardIdentity struct {
		kind string
		id   string
	}

	store, endpoint := startBoardHTTP(t, testStoreConfig(t))
	tx, err := store.beginTx(t.Context(), nil)
	require.NoError(t, err)
	defer tx.Rollback()
	parent := addBoardIssue(t, tx, "parent", "ÄÉ 中 100%_ ΟΣ İ", "active", boardTestTime)
	activeIssues := []cardIdentity{{kind: "issue", id: parent}}
	var activeTickets []cardIdentity
	for number := 1; number <= 54; number++ {
		id := addBoardTicket(t, tx, parent, number, "Implementation", "active", boardTestTime)
		activeTickets = append(activeTickets, cardIdentity{kind: "ticket", id: id})
	}
	searchedTicket := activeTickets[len(activeTickets)-1]
	laneCards := map[string][]cardIdentity{"active": append(activeIssues, activeTickets...)}
	for index, status := range []string{"blocked", "completed", "canceled"} {
		issueID := addBoardIssue(t, tx, status, "Issue", status, boardTestTime)
		ticketID := addBoardTicket(t, tx, parent, 55+index, "Child", status, boardTestTime)
		laneCards[status] = []cardIdentity{{kind: "issue", id: issueID}, {kind: "ticket", id: ticketID}}
	}
	require.NoError(t, tx.Commit())

	const pageSize = 50
	revision := getBoardRevision(t, endpoint)
	for _, scenario := range []struct {
		status, filter, completed, kind, search string
		cards                                   []cardIdentity
		base                                    int
	}{
		{status: "active", cards: laneCards["active"], base: 55},
		{status: "blocked", cards: laneCards["blocked"], base: 2},
		{status: "completed", cards: laneCards["completed"], base: 2},
		{status: "canceled", cards: laneCards["canceled"], base: 2},
		{status: "completed", filter: "current", completed: "0"},
		{status: "canceled", filter: "current", completed: "0"},
		{status: "active", filter: "attention", cards: activeIssues, base: 1},
		{status: "active", filter: "attention", kind: "ticket", base: 1},
		{status: "blocked", filter: "attention", cards: laneCards["blocked"], base: 2},
		{status: "completed", filter: "attention"},
		{status: "canceled", filter: "attention"},
		{status: "completed", filter: "all", completed: "0", cards: laneCards["completed"], base: 2},
		{status: "canceled", filter: "all", completed: "0", cards: laneCards["canceled"], base: 2},
		{status: "active", kind: "ticket", cards: activeTickets, base: 55},
		{status: "active", kind: "ticket", search: " \uFEFFäé 中 100%_ ος i\u0307  ", cards: activeTickets, base: 55},
		{status: "active", search: "100__", base: 55},
		{status: "active", search: "Implementation " + parent, base: 55},
		{status: "active", search: strings.ToUpper(parent), cards: laneCards["active"], base: 55},
		{status: "active", search: searchedTicket.id, cards: []cardIdentity{searchedTicket}, base: 55},
	} {
		query := url.Values{"status": {scenario.status}, "filter": {scenario.filter}, "completed": {scenario.completed}, "kind": {scenario.kind}, "search": {scenario.search}}
		for name := range query {
			if query.Get(name) == "" {
				query.Del(name)
			}
		}
		t.Run(query.Encode(), func(t *testing.T) {
			matches := len(scenario.cards)
			var actual []cardIdentity
			for offset := 0; ; offset += pageSize {
				page := getBoardLane(t, endpoint, query)
				require.Equal(t, revision, page.Revision)
				require.Equal(t, matches, page.Total)
				require.Equal(t, scenario.base, page.BaseTotal)
				require.Len(t, page.Items, min(pageSize, matches-offset),
					"offset %d: card count (has next cursor: %t)", offset, page.NextCursor != "")
				for _, card := range page.Items {
					require.Equal(t, scenario.status, card.Status)
					actual = append(actual, cardIdentity{kind: card.Type, id: card.ID})
				}
				if offset+pageSize >= matches {
					require.Empty(t, page.NextCursor, "last page at offset %d", offset)
					break
				}
				require.NotEmpty(t, page.NextCursor, "page at offset %d", offset)
				query.Set("cursor", page.NextCursor)
			}
			require.ElementsMatch(t, scenario.cards, actual)
		})
	}

	first := getBoardLane(t, endpoint, url.Values{"status": {"active"}})
	require.NotEmpty(t, first.NextCursor)
	second := getBoardLane(t, endpoint, url.Values{"status": {"active"}, "cursor": {first.NextCursor}})
	require.Len(t, second.Items, 5)
	issue := second.Items[4]
	require.Equal(t, parent, issue.ID)
	require.Equal(t, 57, *issue.TicketCount)
	require.Equal(t, 1, *issue.CompletedTickets)

	filtered := getBoardLane(t, endpoint, url.Values{"status": {"active"}, "kind": {"issue"}, "search": {"%_"}})
	require.Len(t, filtered.Items, 1)
	require.Equal(t, *issue.TicketCount, *filtered.Items[0].TicketCount)
	require.Equal(t, *issue.CompletedTickets, *filtered.Items[0].CompletedTickets)
}

func TestBoardHTTPRevisionAndCursor(t *testing.T) {
	config := testStoreConfig(t)
	var before, nextCursor string
	t.Run("before restart", func(t *testing.T) {
		store, endpoint := startBoardHTTP(t, config)
		initial := getBoardRevision(t, endpoint)
		tx, err := store.beginTx(t.Context(), nil)
		require.NoError(t, err)
		defer tx.Rollback()
		parent := addBoardIssue(t, tx, "parent", "Old title", "completed", boardTestTime)
		var removed string
		for number := range 52 {
			removed = addBoardTicket(t, tx, parent, number+1, "Child", "active", boardTestTime)
		}
		require.NoError(t, tx.Commit())
		query := url.Values{"status": {"active"}, "search": {"OLD TITLE"}}
		first := getBoardLane(t, endpoint, query)
		require.NotEqual(t, initial, first.Revision)
		require.NotEmpty(t, first.NextCursor)

		for _, invalid := range []string{
			"", "status=finished", "status=active&filter=today", "status=active&completed=true",
			"status=active&kind=both", "status=active&limit=1", "status=active&cursor=malformed",
			"status=active&kind=", "status=active&status=blocked", "status=active&search=%zz",
			"status=blocked&search=Old+title&cursor=" + first.NextCursor,
			"status=active&search=Different&cursor=" + first.NextCursor,
			"status=active&search=Old+title&cursor=" + first.NextCursor + "A",
		} {
			status, _, body := resourceRequest(t, endpoint, http.MethodGet, boardLanePath+"?"+invalid)
			require.Equal(t, http.StatusBadRequest, status, "%s: %s", invalid, body)
			require.Contains(t, string(body), `"code":"invalid_argument"`)
		}
		query.Set("search", " old title ")
		query.Set("cursor", first.NextCursor)
		second := getBoardLane(t, endpoint, query)
		require.Len(t, second.Items, 2)

		dsn := url.URL{Scheme: "file", Path: filepath.Join(config.DataDir, "core.sqlite")}
		externalWriter, err := sql.Open("sqlite", dsn.String())
		require.NoError(t, err)
		defer externalWriter.Close()
		tx, err = externalWriter.BeginTx(t.Context(), nil)
		require.NoError(t, err)
		defer tx.Rollback()
		_, err = tx.ExecContext(t.Context(), `UPDATE work_items SET title='New title' WHERE id=?`, parent)
		require.NoError(t, err)
		_, err = tx.ExecContext(t.Context(), `UPDATE work_items SET status='blocked' WHERE id=?`, removed)
		require.NoError(t, err)
		require.Equal(t, first.Revision, getBoardRevision(t, endpoint))
		require.Equal(t, second, getBoardLane(t, endpoint, query))
		require.NoError(t, tx.Commit())
		status, _, body := resourceRequest(t, endpoint, http.MethodGet, boardLanePath+"?"+query.Encode())
		require.Equal(t, http.StatusConflict, status, "%s", body)
		require.Contains(t, string(body), `"code":"conflict"`)
		blocked := getBoardLane(t, endpoint, url.Values{"status": {"blocked"}, "search": {"new title"}})
		require.Len(t, blocked.Items, 1)
		require.Equal(t, "New title", blocked.Items[0].IssueTitle)
		require.NotEqual(t, first.Revision, blocked.Revision)

		_, err = store.database().ExecContext(t.Context(), `UPDATE work_items SET title='Renamed child' WHERE id=?`, removed)
		require.NoError(t, err)
		renamed := getBoardLane(t, endpoint, url.Values{"status": {"blocked"}, "search": {"renamed child"}})
		require.Len(t, renamed.Items, 1)
		require.Equal(t, blocked.Items[0].UpdatedAt, renamed.Items[0].UpdatedAt)
		require.NotEqual(t, blocked.Revision, renamed.Revision)

		_, err = store.database().ExecContext(t.Context(), `DELETE FROM work_items WHERE id=?`, removed)
		require.NoError(t, err)
		page := getBoardLane(t, endpoint, url.Values{"status": {"active"}, "search": {"new title"}})
		require.Equal(t, 51, page.Total)
		require.NotEqual(t, renamed.Revision, page.Revision)

		before, nextCursor = page.Revision, page.NextCursor
		require.NotEmpty(t, nextCursor)
		query.Set("search", "new title")
		query.Set("cursor", nextCursor)
		_, err = store.database().ExecContext(t.Context(), `UPDATE work_items SET meta='{"fixture":"Hidden field"}' WHERE id=?`, parent)
		require.NoError(t, err)
		require.Equal(t, before, getBoardRevision(t, endpoint))
		tx, err = store.beginTx(t.Context(), nil)
		require.NoError(t, err)
		defer tx.Rollback()
		_, err = tx.ExecContext(t.Context(), `UPDATE work_items SET title='Discarded title' WHERE id=?`, parent)
		require.NoError(t, err)
		require.NoError(t, tx.Rollback())
		require.Equal(t, before, getBoardRevision(t, endpoint))

		_, err = store.database().ExecContext(t.Context(), `INSERT INTO threads(id,source,native_id,created_at,last_message_at) VALUES('unrelated','fixture','unrelated',?,'')`, boardTestTime)
		require.NoError(t, err)
		continued := getBoardLane(t, endpoint, query)
		require.Len(t, continued.Items, 1)
		require.Equal(t, before, continued.Revision)
		require.Equal(t, before, getBoardRevision(t, endpoint))
	})
	t.Run("after restart", func(t *testing.T) {
		_, endpoint := startBoardHTTP(t, config)
		require.Equal(t, before, getBoardRevision(t, endpoint))
		query := url.Values{"status": {"active"}, "search": {"new title"}, "cursor": {nextCursor}}
		continued := getBoardLane(t, endpoint, query)
		require.Len(t, continued.Items, 1)
		require.Equal(t, before, continued.Revision)
	})
}

func TestBoardHTTPContinuesUnderUnrelatedWrites(t *testing.T) {
	config := testStoreConfig(t)
	store, endpoint := startBoardHTTP(t, config)
	tx, err := store.beginTx(t.Context(), nil)
	require.NoError(t, err)
	defer tx.Rollback()
	for index := range 51 {
		addBoardIssue(t, tx, strconv.Itoa(index), "Issue", "active", boardTestTime)
	}
	_, err = tx.ExecContext(t.Context(), `INSERT INTO threads(id,source,native_id,created_at,last_message_at) VALUES('unrelated','fixture','unrelated',?,'')`, boardTestTime)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())

	dsn := url.URL{Scheme: "file", Path: filepath.Join(config.DataDir, "core.sqlite")}
	externalWriter, err := sql.Open("sqlite", dsn.String())
	require.NoError(t, err)
	defer externalWriter.Close()
	query := url.Values{"status": {"active"}}
	first := getBoardLane(t, endpoint, query)
	require.NotEmpty(t, first.NextCursor)
	query.Set("cursor", first.NextCursor)
	for name, writer := range map[string]*sql.DB{"Core connection": store.database(), "other connection": externalWriter} {
		t.Run(name, func(t *testing.T) {
			stop := make(chan struct{})
			writerDone := make(chan error, 1)
			progress := make(chan int)
			go func() {
				for count := 1; ; count++ {
					select {
					case <-stop:
						writerDone <- nil
						return
					default:
					}
					_, err := writer.ExecContext(t.Context(), `UPDATE threads SET last_message_at=? WHERE id='unrelated'`, name+strconv.Itoa(count))
					if err != nil {
						writerDone <- err
						return
					}
					if count%25 == 0 {
						select {
						case progress <- count:
						default:
						}
					}
				}
			}()
			defer func() {
				close(stop)
				require.NoError(t, <-writerDone)
			}()
			deadline := time.After(5 * time.Second)
			start := time.Now()
			for range 8 {
				select {
				case count := <-progress:
					t.Logf("%d unrelated commits in %s", count, time.Since(start).Round(time.Millisecond))
				case err := <-writerDone:
					writerDone <- err
					t.Fatalf("unrelated writer stopped: %v", err)
				case <-deadline:
					t.Fatal("unrelated writer did not continue")
				}
				second := getBoardLane(t, endpoint, query)
				require.Len(t, second.Items, 1)
				require.Equal(t, first.Revision, second.Revision)
				require.Equal(t, 51, second.Total)
			}
		})
	}
}

type boardQueryRecorder struct {
	driver.Connector
	queries []string
}

func (recorder *boardQueryRecorder) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := recorder.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &recordedBoardConn{
		boardQueryConn: conn.(boardQueryConn),
		recorder:       recorder,
	}, nil
}

type boardQueryConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.QueryerContext
}

type recordedBoardConn struct {
	boardQueryConn
	recorder *boardQueryRecorder
}

func (conn *recordedBoardConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	conn.recorder.queries = append(conn.recorder.queries, query)
	return conn.boardQueryConn.QueryContext(ctx, query, args)
}

func (recorder *boardQueryRecorder) requireCountQueries(t *testing.T, want int) {
	t.Helper()
	var totalQueries int
	for _, query := range recorder.queries {
		if strings.HasPrefix(query, "SELECT count(*)") {
			totalQueries++
		}
	}
	require.Equal(t, want, totalQueries, "%v", recorder.queries)
}

func TestBoardContinuationReusesSQLCounts(t *testing.T) {
	connector, err := sqlite.NewConnector(":memory:")
	require.NoError(t, err)
	recorder := &boardQueryRecorder{Connector: connector}
	db := sql.OpenDB(recorder)
	defer db.Close()
	db.SetMaxOpenConns(1)
	_, err = db.ExecContext(t.Context(), storage.Schema+`
 WITH RECURSIVE numbers(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM numbers WHERE n<52)
 INSERT INTO work_items(type,title,workspace,status,revision,creation_key,created_at,updated_at)
 SELECT 'issue',CASE WHEN n=52 THEN 'Different' ELSE 'Needle' END,'','active',1,n,'created','created' FROM numbers;`)
	require.NoError(t, err)
	store := &Store{persistence: storage.FromDB(db)}
	read := func(search, cursor string, wantCounts int) boardPage {
		t.Helper()
		recorder.queries = nil
		scope, err := (&boardLaneInput{Status: "active", Search: search}).scope()
		require.NoError(t, err)
		page, err := store.boardLane(t.Context(), scope, cursor)
		require.NoError(t, err)
		recorder.requireCountQueries(t, wantCounts)
		return page
	}
	first := read("  NEEDLE  ", "", 4)
	require.Equal(t, 51, first.Total)
	require.Equal(t, 52, first.BaseTotal)
	require.NotEmpty(t, first.NextCursor)
	second := read("needle", first.NextCursor, 0)
	require.Equal(t, first.Total, second.Total)
	require.Equal(t, first.BaseTotal, second.BaseTotal)
	require.Len(t, second.Items, 1)

	for index := range boardCountCacheSize {
		read("different search "+strconv.Itoa(index), "", 4)
	}
	require.Len(t, store.boardCounts.entries, boardCountCacheSize)
	recorder.queries = nil
	scope, err := (&boardLaneInput{Status: "active", Search: "needle"}).scope()
	require.NoError(t, err)
	t.Run("concurrent continuation after eviction", func(t *testing.T) {
		for range 8 {
			t.Run("continuation", func(t *testing.T) {
				t.Parallel()
				page, err := store.boardLane(t.Context(), scope, first.NextCursor)
				require.NoError(t, err)
				require.Equal(t, second, page)
			})
		}
	})
	recorder.requireCountQueries(t, 4)
	require.Equal(t, second, read("needle", first.NextCursor, 0))

	_, err = db.ExecContext(t.Context(), `UPDATE work_items SET title='Needle' WHERE creation_key='52'`)
	require.NoError(t, err)
	updated := read("needle", "", 4)
	require.NotEqual(t, first.Revision, updated.Revision)
	require.Equal(t, 52, updated.Total)
	updatedSecond := read("needle", updated.NextCursor, 0)
	require.Equal(t, 52, updatedSecond.Total)
	require.Len(t, updatedSecond.Items, 2)
}

func TestBoardHTTPOnExistingWorkItemDatabase(t *testing.T) {
	config := testStoreConfig(t)
	require.NoError(t, os.MkdirAll(config.DataDir, 0o700))
	dsn := url.URL{Scheme: "file", Path: filepath.Join(config.DataDir, "core.sqlite")}
	db, err := sql.Open("sqlite", dsn.String())
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), storage.Schema+fmt.Sprintf(`
 PRAGMA application_id=%d;
 PRAGMA user_version=%d;
 INSERT INTO work_items(type,title,workspace,status,revision,creation_key,created_at,updated_at) VALUES
 ('issue','','','completed',1,'untitled-parent','created','created');
 INSERT INTO work_items(type,parent_id,title,workspace,status,revision,creation_key,created_at,updated_at) VALUES
 ('ticket','mass-i1','Good Ticket','','active',1,'good-ticket','created','created');
 INSERT INTO work_items(type,title,workspace,status,revision,creation_key,created_at,updated_at) VALUES
 ('issue','Good Issue','','active',1,'good-issue','created','created');
 INSERT INTO work_items(type,parent_id,title,workspace,status,revision,creation_key,created_at,updated_at) VALUES
 ('ticket','mass-i3','Done Ticket','','completed',1,'done-ticket','created','created');`, storage.ApplicationID, storage.SchemaVersion))
	require.NoError(t, err)
	require.NoError(t, db.Close())

	store, endpoint := startBoardHTTP(t, config)
	_, err = store.database().ExecContext(t.Context(), `UPDATE work_items SET status='invalid' WHERE id='mass-i3'`)
	require.ErrorContains(t, err, "CHECK constraint failed")
	active := getBoardLane(t, endpoint, url.Values{"status": {"active"}})
	require.Equal(t, getBoardRevision(t, endpoint), active.Revision)
	require.Equal(t, 2, active.Total)
	require.Equal(t, 2, active.BaseTotal)
	byParent := getBoardLane(t, endpoint, url.Values{"status": {"active"}, "search": {"MASS-I1"}})
	require.Len(t, byParent.Items, 1)
	require.Equal(t, "Good Ticket", byParent.Items[0].Title)
	require.Equal(t, "mass-i1-t2", byParent.Items[0].ID)
	require.Equal(t, "mass-i1", byParent.Items[0].IssueTitle)
	issue := getBoardLane(t, endpoint, url.Values{"status": {"active"}, "kind": {"issue"}, "search": {"good issue"}})
	require.Len(t, issue.Items, 1)
	require.Equal(t, 1, *issue.Items[0].TicketCount)
	require.Equal(t, 1, *issue.Items[0].CompletedTickets)

	_, err = store.database().ExecContext(t.Context(), `INSERT INTO work_items(type,parent_id,title,workspace,status,revision,creation_key,created_at,updated_at)
 VALUES('ticket','mass-i3','Pending','','pending',1,'pending-ticket','created','created'),
 ('ticket','mass-i1','Cross-parent follow-up','','completed',1,'follow-up','created','created')`)
	require.NoError(t, err)
	withPendingChild := getBoardLane(t, endpoint, url.Values{"status": {"active"}, "kind": {"issue"}})
	require.Len(t, withPendingChild.Items, 1)
	require.Equal(t, 2, *withPendingChild.Items[0].TicketCount)
	require.Equal(t, 1, *withPendingChild.Items[0].CompletedTickets)
	require.NotEqual(t, active.Revision, withPendingChild.Revision)

	status, _, body := resourceRequest(t, endpoint, http.MethodGet, coreResourcePrefix+"tickets?issueId=mass-i1&limit=1")
	require.Equal(t, http.StatusOK, status, "%s", body)
	var first, second struct {
		Items      []ticketReadProjection `json:"items"`
		NextCursor string                 `json:"nextCursor"`
	}
	require.NoError(t, json.Unmarshal(body, &first))
	require.NotEmpty(t, first.NextCursor)
	status, _, body = resourceRequest(t, endpoint, http.MethodGet, coreResourcePrefix+"tickets?issueId=mass-i1&limit=1&cursor="+url.QueryEscape(first.NextCursor))
	require.Equal(t, http.StatusOK, status, "%s", body)
	require.NoError(t, json.Unmarshal(body, &second))
	require.Len(t, first.Items, 1)
	require.Len(t, second.Items, 1)
	require.ElementsMatch(t, []string{"mass-i1-t2", "mass-i1-t6"}, []string{first.Items[0].ID, second.Items[0].ID})
	status, _, body = resourceRequest(t, endpoint, http.MethodGet, coreResourcePrefix+"tickets/mass-i1-t6")
	require.Equal(t, http.StatusOK, status, "%s", body)
	var detail ticketReadProjection
	require.NoError(t, json.Unmarshal(body, &detail))
	require.Equal(t, "mass-i1", detail.IssueID)
}

func TestBoardHTTPObserverBoundary(t *testing.T) {
	config := testStoreConfig(t)
	config.ReadAllowedHosts = []string{"board.test"}
	_, endpoint := startBoardHTTP(t, config)
	for _, path := range []string{boardRevisionPath, boardLanePath + "?status=active"} {
		for _, scenario := range []struct {
			host, origin, fetchSite string
			want                    int
		}{
			{host: "board.test", origin: "http://board.test", fetchSite: "same-origin", want: http.StatusOK},
			{host: "board.test", origin: "http://foreign.test", want: http.StatusForbidden},
			{host: "board.test", fetchSite: "cross-site", want: http.StatusForbidden},
			{host: "unlisted.test", want: http.StatusForbidden},
		} {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, endpoint+path, http.NoBody)
			require.NoError(t, err)
			req.Host = scenario.host
			req.Header.Set("Origin", scenario.origin)
			req.Header.Set("Sec-Fetch-Site", scenario.fetchSite)
			res, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			require.NoError(t, res.Body.Close())
			require.Equal(t, scenario.want, res.StatusCode)
			require.Equal(t, "no-store", res.Header.Get("Cache-Control"))
		}
	}
}

func TestBoardPageEqualKeys(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer db.Close()
	conn, err := db.Conn(t.Context())
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.ExecContext(t.Context(), `
 CREATE TABLE work_items(type TEXT, id TEXT, parent_id TEXT, updated_at TEXT, created_at TEXT, title TEXT, status TEXT, PRIMARY KEY(type,id));
 WITH RECURSIVE numbers(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM numbers WHERE n<49)
 INSERT INTO work_items SELECT 'issue','z'||n,NULL,'','later','','active' FROM numbers;
 INSERT INTO work_items VALUES('issue','same',NULL,'','earlier','','active');
 INSERT INTO work_items VALUES('ticket','same','missing-parent','','earlier','','active');
`)
	require.NoError(t, err)
	scope := boardScope{Status: "active", Filter: "current", Completed: true, Kind: "all"}
	tx, err := conn.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	defer tx.Rollback()
	counts, err := readBoardCounts(t.Context(), tx, scope)
	require.NoError(t, err)
	first, err := readBoardSnapshot(t.Context(), tx, scope, boardKey{}, "revision", counts)
	require.NoError(t, err)
	require.Len(t, first.Items, 50)
	require.Equal(t, boardKey{ID: "same", Type: "issue", CreatedAt: "earlier"}, first.Items[49].key())
	cursor, err := parseBoardCursor(first.NextCursor, scope)
	require.NoError(t, err)
	second, err := readBoardSnapshot(t.Context(), tx, scope, cursor.After, "revision", counts)
	require.NoError(t, err)
	require.Len(t, second.Items, 1)
	require.Equal(t, boardKey{ID: "same", Type: "ticket", CreatedAt: "earlier"}, second.Items[0].key())
	require.Equal(t, "missing-parent", second.Items[0].IssueID)
	require.Equal(t, "missing-parent", second.Items[0].IssueTitle)
}

func TestBoardLaneUsesStatusOrderIndexes(t *testing.T) {
	store, _ := startBoardHTTP(t, testStoreConfig(t))
	conn, err := store.database().Conn(t.Context())
	require.NoError(t, err)
	defer conn.Close()
	for _, source := range boardSources {
		for _, after := range []boardKey{{}, {CreatedAt: boardTestTime, ID: "mass-i1", Type: "issue"}} {
			rows, err := conn.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+source.keys("", after),
				sql.Named("status", "active"), sql.Named("lookahead", 51), sql.Named("afterAt", after.CreatedAt), sql.Named("afterID", after.ID))
			require.NoError(t, err)
			var plan []string
			for rows.Next() {
				var id, parent, unused int
				var detail string
				require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
				plan = append(plan, detail)
			}
			require.NoError(t, rows.Err())
			require.NoError(t, rows.Close())
			joined := strings.Join(plan, "\n")
			t.Logf("%s after %q: %s", source.kind, after.ID, joined)
			require.Contains(t, joined, "work_items_type_status_created")
			require.NotContains(t, joined, "TEMP B-TREE")
		}
	}
}

func TestBoardOpenAPI(t *testing.T) {
	api := OpenAPI()
	card := api.Components.Schemas.Map()["BoardCard"]
	require.NotNil(t, card)
	require.ElementsMatch(t, []string{"type", "id", "title", "status", "createdAt"}, card.Required)
	for _, path := range []string{boardLanePath, boardRevisionPath} {
		require.NotNil(t, api.Paths[path].Get.Responses["200"])
	}
	require.NotNil(t, api.Paths[boardLanePath].Get.Responses["409"])
}
