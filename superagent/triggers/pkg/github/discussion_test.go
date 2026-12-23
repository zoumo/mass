package github

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shurcooL/githubv4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/triggers/internal/coreclient"
	"github.com/zoumo/mass/superagent/triggers/internal/triggerdb"
)

func TestGitHubDiscussionReadbackJoinsInlineComments(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	repo := githubRepository{Repository: "demo/project"}
	var inlineCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query, variables := githubDiscussionQuery(t, r)
		var data map[string]any
		switch {
		case strings.Contains(query, "reviewThreads("):
			inlineCalls.Add(1)
			start := 0
			if cursor, ok := variables["cursor"].(string); ok {
				start, _ = strconv.Atoi(cursor)
			}
			pageSize := 100
			if strings.Contains(query, "reviewThreads(first:50") {
				pageSize = 50
			}
			end := min(start+pageSize, 200)
			nodes := make([]any, 0, end-start)
			for id := start + 1; id <= end; id++ {
				node := map[string]any{"id": strconv.Itoa(id)}
				if strings.Contains(query, "comments(first:") {
					node["comments"] = githubDiscussionPage([]any{githubDiscussionInlineFixture(id, now)}, "")
				}
				nodes = append(nodes, node)
			}
			cursor := ""
			if end < 200 {
				cursor = strconv.Itoa(end)
			}
			data = githubDiscussionSubject("pullRequest", map[string]any{"reviewThreads": githubDiscussionPage(nodes, cursor)})
		case strings.Contains(query, "node(id:"):
			inlineCalls.Add(1)
			id, _ := strconv.Atoi(fmt.Sprint(variables["id"]))
			data = map[string]any{"node": map[string]any{"comments": githubDiscussionPage([]any{githubDiscussionInlineFixture(id, now)}, "")}}
		case strings.Contains(query, "comments("):
			data = githubDiscussionSubject("pullRequest", map[string]any{"comments": githubDiscussionPage([]any{}, "")})
		case strings.Contains(query, "reviews("):
			data = githubDiscussionSubject("pullRequest", map[string]any{"reviews": githubDiscussionPage([]any{}, "")})
		default:
			data = githubDiscussionSubject("pullRequest", githubDiscussionPullFixture(now))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(server.Close)
	adapter := newGitHubDiscussionTestTrigger(t, server, repo)
	scope := saveGitHubDiscussionTestNotice(t, t.Context(), adapter.store, repo.Repository, githubNotice{ID: "10", Number: 42, Pull: true, UpdatedAt: now})
	require.NoError(t, adapter.readBack(t.Context(), repo, scope))
	items, err := adapter.store.scopeItems(repo.Repository, scope)
	require.NoError(t, err)
	require.Len(t, items, 202)
	t.Logf("inline GraphQL requests for 200 single-comment threads: %d", inlineCalls.Load())
	require.EqualValues(t, 4, inlineCalls.Load())
}

func TestGitHubDiscussionReadbackYieldsAndResumesWithoutPartialPublication(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	big := githubRepository{Repository: "demo/project", ReplyEnabled: new(true)}
	side := githubRepository{Repository: "demo/side", ReplyEnabled: new(true)}
	var bigCalls, continuationCalls, written atomic.Int32
	var newer atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/graphql" {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/notifications":
				_, _ = io.WriteString(w, `[]`)
			case r.Method == http.MethodGet && r.URL.Path == "/repos/demo/side/issues/42":
				_, _ = io.WriteString(w, `{"id":555,"number":42}`)
			case r.Method == http.MethodGet && r.URL.Path == "/repos/demo/side/issues/42/comments":
				_, _ = io.WriteString(w, `[]`)
			case r.Method == http.MethodPost && r.URL.Path == "/repos/demo/side/issues/42/comments":
				var submitted struct{ Body string }
				if json.NewDecoder(r.Body).Decode(&submitted) != nil || !strings.Contains(submitted.Body, githubOutboxMarker("reply")) {
					t.Error("invalid outbound comment")
				}
				written.Add(1)
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": 901, "html_url": "https://github.com/demo/side/issues/42#issuecomment-901", "body": submitted.Body, "user": map[string]any{"id": 1},
				})
			default:
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
			return
		}
		query, variables := githubDiscussionQuery(t, r)
		if variables["name"] == "side" {
			if count := bigCalls.Load(); count != githubDiscussionRequestsPerRound {
				t.Errorf("side repository did not run after bounded big readback: %d", count)
			}
			fields := githubDiscussionIssueFixture(now)
			if strings.Contains(query, "comments(") {
				fields = map[string]any{"comments": githubDiscussionPage([]any{}, "")}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": githubDiscussionSubject("issue", fields)})
			return
		}
		bigCalls.Add(1)
		cursor, _ := variables["cursor"].(string)
		var data map[string]any
		switch {
		case strings.Contains(query, "checkSuites("):
			assert.Equal(t, strings.Repeat("b", 40), variables["oid"])
			data = map[string]any{"repository": map[string]any{
				"object": map[string]any{"oid": variables["oid"], "checkSuites": githubDiscussionPage([]any{}, "")},
			}}
		case strings.Contains(query, "node(id:"):
			attempt := continuationCalls.Add(1)
			if variables["id"] != "long-thread" || (cursor != "inline-first" && cursor != "inline-next") {
				t.Errorf("unexpected thread continuation %v", variables)
			}
			if attempt == 1 {
				w.Header().Set("Retry-After", "90")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			nextCursor := ""
			comms := []any{githubDiscussionInlineFixture(53, now.Add(3*time.Second))}
			if cursor == "inline-first" {
				nextCursor = "inline-next"
				reply := githubDiscussionInlineFixture(52, now.Add(2*time.Second))
				reply["replyTo"] = map[string]string{"fullDatabaseId": "51"}
				reply["pullRequestReview"] = map[string]string{"fullDatabaseId": "61"}
				reply["commit"] = map[string]string{"oid": "head"}
				reply["path"], reply["line"] = "hello.go", 7
				comms = []any{githubDiscussionInlineFixture(51, now.Add(time.Second)), reply}
				if attempt == 2 {
					nextCursor = cursor
				}
			}
			data = map[string]any{"node": map[string]any{"comments": githubDiscussionPage(comms, nextCursor)}}
		case strings.Contains(query, "reviewThreads("):
			inline := githubDiscussionInlineFixture(51, now.Add(time.Second))
			thread := map[string]any{"id": "long-thread", "comments": githubDiscussionPage([]any{inline}, "inline-first")}
			data = githubDiscussionSubject("pullRequest", map[string]any{"reviewThreads": githubDiscussionPage([]any{thread, thread}, "")})
		case strings.Contains(query, "reviews("):
			review := map[string]any{
				"fullDatabaseId": "61", "state": "APPROVED", "submittedAt": now,
				"url": "https://github.com/demo/project/pull/42#pullrequestreview-61",
			}
			data = githubDiscussionSubject("pullRequest", map[string]any{"reviews": githubDiscussionPage([]any{review}, "")})
		case strings.Contains(query, "comments("):
			page, _ := strconv.Atoi(cursor)
			main := func(id int, at time.Time) map[string]any {
				comment := githubDiscussionInlineFixture(id, at)
				comment["url"] = fmt.Sprintf("https://github.com/demo/project/pull/42#issuecomment-%d", id)
				return comment
			}
			nodes := []any{main(page+11, now)}
			if newer.Load() && page == 0 {
				nodes = append(nodes, main(99, now.Add(4*time.Second)))
			}
			nextCursor := ""
			if page < 4 {
				nextCursor = strconv.Itoa(page + 1)
			}
			data = githubDiscussionSubject("pullRequest", map[string]any{"comments": githubDiscussionPage(nodes, nextCursor)})
		default:
			data = githubDiscussionSubject("pullRequest", githubDiscussionPullFixture(now.Add(-2*time.Hour)))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(upstream.Close)

	settled := make(chan githubOutboxResult, 1)
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == coreclient.OutboxMessagesPath:
			_, _ = io.WriteString(w, `{"items":[{"id":"reply","source":"github","accountId":"1","status":"pending",`+
				`"replyTarget":{"version":1,"kind":"discussion_comment","repository":"demo/side","subjectType":"issue","number":42,"subjectId":"555"},`+
				`"content":{"type":"markdown","data":{"text":"Reply"}}}]}`)
		case r.Method == http.MethodPatch && r.URL.Path == coreclient.OutboxMessagesPath+"/reply":
			var result githubOutboxResult
			if json.NewDecoder(r.Body).Decode(&result) != nil {
				t.Error("invalid Outbox result")
			}
			settled <- result
			_, _ = io.WriteString(w, `{"id":"reply","status":"sent"}`)
		default:
			t.Errorf("unexpected Core request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(core.Close)
	adapter := newGitHubDiscussionTestTrigger(t, upstream, big, side)
	client, err := coreclient.New(core.URL, time.Second, strings.Repeat("x", 32), githubSource, "1")
	require.NoError(t, err)
	adapter.core = client
	notice := githubNotice{ID: "10", Number: 42, Pull: true, UpdatedAt: now}
	bigScope := saveGitHubDiscussionTestNotice(t, t.Context(), adapter.store, big.Repository, notice)
	sideScope := saveGitHubDiscussionTestNotice(t, t.Context(), adapter.store, side.Repository, githubNotice{ID: "10", Number: 42, UpdatedAt: now})
	assertPartial := func() {
		t.Helper()
		items, err := adapter.store.scopeItems(big.Repository, bigScope)
		require.NoError(t, err)
		require.Len(t, items, 1)
		require.Empty(t, githubDiscussionQueued(t, adapter.store, big.Repository))
		state, err := adapter.store.stream(big.Repository, bigScope)
		require.NoError(t, err)
		require.True(t, state.Active)
		require.True(t, state.LastSuccessAt.IsZero())
	}

	require.NoError(t, adapter.round(ctx))
	const ciRequests int32 = 2
	require.EqualValues(t, githubDiscussionRequestsPerRound, bigCalls.Load()-ciRequests)
	tracked, err := adapter.store.stream(big.Repository, "tracked/42")
	require.NoError(t, err)
	require.False(t, tracked.LastSuccessAt.IsZero(), "CI already baselines while discussion is incomplete")
	require.Empty(t, tracked.LastError)
	require.Zero(t, continuationCalls.Load())
	assertPartial()
	state, err := adapter.store.stream(side.Repository, sideScope)
	require.NoError(t, err)
	require.False(t, state.Active)
	require.Len(t, githubDiscussionQueued(t, adapter.store, side.Repository), 1)
	require.EqualValues(t, 1, written.Load())
	require.Len(t, settled, 1)
	require.Equal(t, "sent", (<-settled).Outcome)
	evidence, err := adapter.store.outboxEvidence("reply")
	require.NoError(t, err)
	require.Equal(t, githubOutboxSent, evidence.Phase)
	require.EqualValues(t, 901, evidence.CommentID)

	newer.Store(true)
	notice.UpdatedAt = now.Add(time.Minute)
	saveGitHubDiscussionTestNotice(t, t.Context(), adapter.store, big.Repository, notice)

	poll := func() {
		t.Helper()
		require.NoError(t, adapter.pollReadbacks(ctx, "discussion", githubNoticePrefix))
	}
	poll()
	require.EqualValues(t, 9, bigCalls.Load()-ciRequests)
	assertPartial()
	state, err = adapter.store.stream(big.Repository, bigScope)
	require.NoError(t, err)
	require.Equal(t, "github_http_429", state.LastError)
	pause, err := adapter.store.rateLimit()
	require.NoError(t, err)
	require.True(t, pause.After(time.Now().Add(time.Minute)))
	poll()
	require.EqualValues(t, 9, bigCalls.Load()-ciRequests)

	adapter.api.pauseUntil, state.NextAttemptAt = time.Time{}, time.Time{}
	require.NoError(t, adapter.store.savePoll(big.Repository, bigScope, state, time.Time{}))
	poll()
	require.EqualValues(t, 10, bigCalls.Load()-ciRequests)
	assertPartial()
	state, err = adapter.store.stream(big.Repository, bigScope)
	require.NoError(t, err)
	require.Equal(t, "github_invalid_pagination_cursor", state.LastError)

	state.NextAttemptAt = time.Time{}
	require.NoError(t, adapter.store.savePoll(big.Repository, bigScope, state, time.Time{}))
	poll()
	require.EqualValues(t, 12, bigCalls.Load()-ciRequests)
	require.EqualValues(t, 4, continuationCalls.Load())
	first := githubDiscussionQueued(t, adapter.store, big.Repository)
	require.Len(t, first, 9)
	require.Equal(t, "51", first[6]["objectId"])
	require.Equal(t, "52", first[7]["objectId"])
	require.Equal(t, "https://github.com/demo/project/pull/42#discussion_r51", first[7]["inReplyToURL"])
	require.Equal(t, "61", first[7]["reviewId"])
	require.Equal(t, "head", first[7]["commitSha"])
	require.Equal(t, "hello.go", first[7]["path"])
	require.EqualValues(t, 7, first[7]["line"])
	require.Equal(t, "53", first[8]["objectId"])
	state, err = adapter.store.stream(big.Repository, bigScope)
	require.NoError(t, err)
	require.True(t, state.Active, "completing the older scan must not consume the newer notice")
	require.Empty(t, state.LastError)

	poll()
	require.EqualValues(t, 20, bigCalls.Load()-ciRequests)
	require.Equal(t, first, githubDiscussionQueued(t, adapter.store, big.Repository))
	poll()
	require.EqualValues(t, 22, bigCalls.Load()-ciRequests)
	complete := githubDiscussionQueued(t, adapter.store, big.Repository)
	require.Len(t, complete, len(first)+1)
	require.Equal(t, first, complete[:len(first)])
	require.Equal(t, "99", complete[len(first)]["objectId"])
	require.Equal(t, notice.UpdatedAt.Format(time.RFC3339), complete[len(first)]["notificationUpdatedAt"])
	poll()
	require.EqualValues(t, 22, bigCalls.Load()-ciRequests)
}

func TestGitHubDiscussionReadbackBoundsAuthorLookups(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	repo := githubRepository{Repository: "demo/project", ReplyEnabled: new(true)}
	var calls atomic.Int32
	var lookups [9]atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method == http.MethodGet {
			rawID, ok := strings.CutPrefix(r.URL.Path, "/repos/demo/project/issues/comments/")
			id, err := strconv.Atoi(rawID)
			if !ok || err != nil || id < 1 || id > len(lookups) {
				t.Errorf("unexpected author lookup %s", r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
				return
			}
			lookups[id-1].Add(1)
			account := 2
			if id == 1 {
				account = 1
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "user": map[string]any{"id": account}})
			return
		}
		query, _ := githubDiscussionQuery(t, r)
		fields := githubDiscussionIssueFixture(now.Add(-2 * time.Hour))
		if strings.Contains(query, "comments(") {
			comments := make([]any, 0, len(lookups))
			for id := 1; id <= len(lookups); id++ {
				comment := githubDiscussionInlineFixture(id, now)
				comment["url"] = fmt.Sprintf("https://github.com/demo/project/issues/42#issuecomment-%d", id)
				comment["author"] = map[string]any{"login": "reader", "__typename": "User"}
				comments = append(comments, comment)
			}
			fields = map[string]any{"comments": githubDiscussionPage(comments, "")}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": githubDiscussionSubject("issue", fields)})
	}))
	t.Cleanup(server.Close)
	adapter := newGitHubDiscussionTestTrigger(t, server, repo)
	scope := saveGitHubDiscussionTestNotice(t, t.Context(), adapter.store, repo.Repository, githubNotice{ID: "77", Number: 42, UpdatedAt: now})

	require.NoError(t, adapter.readBack(t.Context(), repo, scope))
	require.EqualValues(t, githubDiscussionRequestsPerRound, calls.Load())
	require.Empty(t, githubDiscussionQueued(t, adapter.store, repo.Repository))
	require.NoError(t, adapter.readBack(t.Context(), repo, scope))
	require.EqualValues(t, 2+len(lookups), calls.Load())
	for index := range lookups {
		require.EqualValues(t, 1, lookups[index].Load())
	}
	items := githubDiscussionQueued(t, adapter.store, repo.Repository)
	require.Len(t, items, len(lookups)-1)
	for _, item := range items {
		require.NotEqual(t, "1", item["objectId"])
		require.Equal(t, "2", item["authorId"])
	}
	snapshots, err := adapter.store.scopeItems(repo.Repository, scope)
	require.NoError(t, err)
	require.Contains(t, snapshots, "issue_comment/1")
}

func TestGitHubDiscussionRescansIfContinuedThreadDisappears(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var listCalls, threadCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query, _ := githubDiscussionQuery(t, r)
		if strings.Contains(query, "node(id:") {
			threadCalls.Add(1)
			_, _ = io.WriteString(w, `{"data":{"node":null}}`)
			return
		}
		threads := []any{map[string]any{"id": "kept", "comments": githubDiscussionPage([]any{githubDiscussionInlineFixture(2, now)}, "")}}
		if listCalls.Add(1) == 1 {
			threads = append(threads, map[string]any{"id": "deleted", "comments": githubDiscussionPage([]any{githubDiscussionInlineFixture(1, now)}, "gone")})
		}
		data := githubDiscussionSubject("pullRequest", map[string]any{"reviewThreads": githubDiscussionPage(threads, "")})
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(server.Close)
	var scan githubInlineScan
	api := newGitHubAPI(server.URL, "fixture", time.Second)
	variables := githubRepositoryVariables("demo/project")
	variables["number"] = githubv4.Int(42)
	budget := githubDiscussionBudget(githubDiscussionRequestsPerRound)
	require.EqualError(t, scan.read(t.Context(), &budget, api, variables), "github_invalid_collection")
	budget = githubDiscussionBudget(githubDiscussionRequestsPerRound)
	require.NoError(t, scan.read(t.Context(), &budget, api, variables))
	require.Len(t, scan.comments, 1)
	require.EqualValues(t, 2, scan.comments[0].ID)
	require.EqualValues(t, 2, listCalls.Load())
	require.EqualValues(t, 1, threadCalls.Load())
}

func githubDiscussionQueued(t *testing.T, store githubStore, repo string) []map[string]any {
	t.Helper()
	rows, err := store.db.QueryContext(t.Context(), `SELECT payload FROM github_pending WHERE repository = ? ORDER BY sequence`, repo)
	require.NoError(t, err)
	defer rows.Close()
	var items []map[string]any
	for rows.Next() {
		var raw json.RawMessage
		require.NoError(t, rows.Scan(&raw))
		var submission coreclient.TriggerSubmission
		require.NoError(t, json.Unmarshal(raw, &submission))
		require.Equal(t, "direct", submission.Message.RoutingPolicy)
		var meta map[string]any
		require.NoError(t, json.Unmarshal(submission.Message.Meta, &meta))
		items = append(items, meta)
	}
	require.NoError(t, rows.Err())
	return items
}

func githubDiscussionQuery(t *testing.T, request *http.Request) (string, map[string]any) {
	t.Helper()
	var payload struct {
		Query     string
		Variables map[string]any
	}
	if request.Method != http.MethodPost || request.URL.Path != "/graphql" || json.NewDecoder(request.Body).Decode(&payload) != nil {
		t.Errorf("unexpected discussion request %s %s", request.Method, request.URL.Path)
	}
	return payload.Query, payload.Variables
}

func githubDiscussionPage(nodes []any, cursor string) map[string]any {
	return map[string]any{"nodes": nodes, "pageInfo": map[string]any{"hasNextPage": cursor != "", "endCursor": cursor}}
}

func githubDiscussionSubject(kind string, fields map[string]any) map[string]any {
	return map[string]any{"repository": map[string]any{kind: fields}}
}

func githubDiscussionInlineFixture(id int, at time.Time) map[string]any {
	return map[string]any{
		"fullDatabaseId": strconv.Itoa(id), "body": fmt.Sprintf("Comment %d", id), "url": fmt.Sprintf("https://github.com/demo/project/pull/42#discussion_r%d", id),
		"createdAt": at, "updatedAt": at, "author": map[string]any{"login": "reader", "__typename": "User", "databaseId": 2},
	}
}

func githubDiscussionIssueFixture(at time.Time) map[string]any {
	return map[string]any{
		"fullDatabaseId": "555", "number": 42, "state": "OPEN", "createdAt": at, "updatedAt": at, "title": "Fixture",
	}
}

func githubDiscussionPullFixture(at time.Time) map[string]any {
	fields := githubDiscussionIssueFixture(at)
	fields["baseRefOid"] = strings.Repeat("a", 40)
	fields["headRefOid"] = strings.Repeat("b", 40)
	return fields
}

func newGitHubDiscussionTestTrigger(t *testing.T, server *httptest.Server, repositories ...githubRepository) githubTrigger {
	t.Helper()
	config := githubConfig{AccountID: "1", DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"), Repositories: repositories}
	store, closeDB, err := openGitHubStore(t.Context(), config)
	require.NoError(t, err)
	t.Cleanup(closeDB)
	return githubTrigger{config: config, api: newGitHubAPI(server.URL, "fixture", time.Second), store: store, interval: time.Minute, log: json.NewEncoder(io.Discard)}
}

func saveGitHubDiscussionTestNotice(t *testing.T, ctx context.Context, store githubStore, repository string, notice githubNotice) string {
	t.Helper()
	require.NoError(t, triggerdb.Transaction(store.db, func(tx *sql.Tx) error {
		return store.saveGitHubNotice(ctx, tx, repository, notice.UpdatedAt.Add(-time.Hour), notice)
	}))
	return githubNoticePrefix + notice.ID
}

func TestGitHubDiscussionThreadUsesCanonicalObjectURL(t *testing.T) {
	const repo = "demo/project"
	number, thread, err := githubDiscussionThreadID("https://github.com/Demo/Project/pull/42#discussion_r123", repo, "review_comment", 123)
	require.NoError(t, err)
	require.Equal(t, 42, number)
	require.Equal(t, "https://github.com/demo/project/pull/42", thread)

	number, thread, err = githubDiscussionThreadID("https://github.com/Demo/Project/issues/42?notification_referrer_id=456#issuecomment-123", repo, "issue_comment", 123)
	require.NoError(t, err)
	require.Equal(t, 42, number)
	require.Equal(t, "https://github.com/demo/project/issues/42", thread)
}
