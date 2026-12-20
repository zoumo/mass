package github_test

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
	"github.com/zoumo/mass/superagent/triggers/internal/triggerdb"
	"github.com/zoumo/mass/superagent/triggers/internal/triggertest"
)

const (
	replyNumber    = 42
	replyIssueID   = 9007199254740995
	replyCommentID = 815
)

type githubOutboxFixture struct {
	t                               *testing.T
	core                            *triggertest.CoreFixture
	config                          githubConfig
	upstream                        *httptest.Server
	process                         *triggertest.Process
	statusURL                       string
	repo, kind, parentID, objectURL string
	at                              time.Time
	alternateAccount                string
	alternate                       atomic.Bool
	phase                           atomic.Int32
	firstPages                      atomic.Int32
	posts, reads, secondPages       atomic.Int32
	lastBody, created               atomic.Pointer[string]
	paginate                        atomic.Bool
	hideCreated                     atomic.Bool
	failSecondPage                  atomic.Bool
	replaceParent                   atomic.Bool
	readCommentPage                 func(string)
	post                            func(http.ResponseWriter, *http.Request, string, int32)
}

func newGitHubOutboxFixture(t *testing.T, repo, kind string) *githubOutboxFixture {
	t.Helper()
	f := &githubOutboxFixture{
		alternateAccount: "18446744073709551615", t: t, core: triggertest.NewCoreFixture(t, true), repo: repo, kind: kind, parentID: "9007199254740995",
		at: time.Now().UTC().Truncate(time.Second).Add(10 * time.Second),
	}
	f.objectURL = githubObjectURL(repo, "issues", replyNumber)
	if kind == "PullRequest" {
		f.objectURL = githubObjectURL(repo, "pull", replyNumber)
		f.parentID = "742"
	}
	f.config = githubTestConfig(f.core)
	f.config.Repositories = []githubRepository{{Repository: repo}}
	return f
}

func (f *githubOutboxFixture) start() {
	f.t.Helper()
	if f.upstream == nil {
		inbound := githubFixtureHandler(f.t, f.notifications, f.graph)
		f.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if f.alternate.Load() && r.URL.Path == "/user" {
				githubFixtureJSON(w, map[string]any{"id": json.Number(f.alternateAccount)})
				return
			}
			if strings.HasPrefix(r.URL.Path, "/repos/") {
				f.rest(w, r)
				return
			}
			inbound.ServeHTTP(w, r)
		}))
		f.t.Cleanup(f.upstream.Close)
	}
	f.process, f.statusURL = startGitHubFixture(f.t, f.upstream.URL, f.config)
	process := f.process
	f.t.Cleanup(func() {
		if f.t.Failed() {
			f.t.Logf("GitHub Trigger log:\n%s", process.Text())
		}
	})
	triggertest.Wait(f.t, "notification scanner ready", func() bool { return f.status().Notifications.State == "ready" })
}

func (f *githubOutboxFixture) status() githubStatus {
	f.t.Helper()
	var status githubStatus
	require.Equal(f.t, http.StatusOK, triggertest.Request(f.t, http.MethodGet, f.statusURL, "/status", "", nil, &status))
	return status
}

func (f *githubOutboxFixture) notifications(w http.ResponseWriter, _ *http.Request) {
	notices := []githubNotification{}
	if phase := f.phase.Load(); phase > 0 {
		notices = append(notices, githubFixtureNotice(100, replyNumber, f.repo, f.kind, "comment", f.at.Add(time.Duration(phase)*time.Second)))
	}
	githubFixtureJSON(w, notices)
}

func (f *githubOutboxFixture) graph(w http.ResponseWriter, q githubFixtureQuery) {
	current := f.phase.Load()
	switch q.connection() {
	case "":
		item := githubFixtureIssue(replyIssueID, replyNumber, f.at)
		if f.kind == "PullRequest" {
			item = githubFixturePull(f.repo, replyNumber, f.at)
		}
		item["updatedAt"] = f.at.Add(time.Duration(current) * time.Second)
		githubFixtureObject(w, q, item)
	case "comments":
		var comments []map[string]any
		if body := f.created.Load(); current >= 2 && body != nil {
			comment := githubFixtureComment(replyCommentID, f.commentURL(replyCommentID), *body, "User", f.at.Add(2*time.Second))
			comment["author"] = map[string]any{"login": "fixture-sender", "__typename": "User", "databaseId": json.Number(githubFixtureAccount)}
			if current >= 3 {
				comment["body"] = *body + " edited"
				comment["updatedAt"] = f.at.Add(time.Duration(current) * time.Second)
			}
			comments = append(comments, comment)
			if current >= 3 {
				comments = append(comments, githubFixtureComment(816, f.commentURL(816), "real human reply", "User", f.at.Add(3*time.Second)))
			}
		}
		githubFixtureObject(w, q, map[string]any{"comments": githubFixturePage(comments, "")})
	default:
		githubFixtureEmpty(w, q)
	}
}

func (f *githubOutboxFixture) commentURL(id int) string {
	return fmt.Sprintf("%s#issuecomment-%d", f.objectURL, id)
}

func (f *githubOutboxFixture) rest(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+githubFixtureToken {
		f.t.Error("incorrect credential for GitHub discussion REST request")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	f.reads.Add(1)
	issue := fmt.Sprintf("/repos/%s/issues/%d", f.repo, replyNumber)
	parent := issue
	if f.kind == "PullRequest" {
		parent = fmt.Sprintf("/repos/%s/pulls/%d", f.repo, replyNumber)
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == parent:
		id := f.parentID
		if f.replaceParent.Load() {
			id = "123"
		}
		githubFixtureJSON(w, map[string]any{"id": json.Number(id), "number": replyNumber})
	case r.Method == http.MethodGet && r.URL.Path == issue+"/comments":
		f.commentPage(w, r, issue+"/comments")
	case r.Method == http.MethodPost && r.URL.Path == issue+"/comments":
		var payload struct{ Body string }
		if json.NewDecoder(r.Body).Decode(&payload) != nil || payload.Body == "" {
			f.t.Error("missing GitHub Markdown body")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		attempt := f.posts.Add(1)
		f.lastBody.Store(&payload.Body)
		if f.post != nil {
			f.post(w, r, payload.Body, attempt)
		} else {
			f.create(w, payload.Body)
		}
	default:
		f.t.Errorf("unexpected GitHub discussion request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *githubOutboxFixture) commentPage(w http.ResponseWriter, r *http.Request, path string) {
	items := []map[string]any{}
	page := r.URL.Query().Get("page")
	if page == "1" {
		f.firstPages.Add(1)
	}
	if f.readCommentPage != nil {
		f.readCommentPage(page)
	}
	if page == "2" {
		f.secondPages.Add(1)
		if f.failSecondPage.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
	}
	if f.paginate.Load() && page == "1" {
		w.Header().Set("Link", fmt.Sprintf("<http://%s%s?per_page=100&page=2>; rel=\"next\"", r.Host, path))
		if body := f.lastBody.Load(); body != nil {
			items = append(items, f.restComment(900, "444", *body),
				f.restComment(901, githubFixtureAccount, strings.TrimSuffix(*body, " -->")+"x -->"))
		}
	} else if body := f.created.Load(); body != nil && !f.hideCreated.Load() {
		items = append(items, f.restComment(replyCommentID, githubFixtureAccount, *body))
	}
	githubFixtureJSON(w, items)
}

func (f *githubOutboxFixture) restComment(id int, author, body string) map[string]any {
	return map[string]any{"id": id, "html_url": f.commentURL(id), "body": body, "user": map[string]any{"id": json.Number(author)}}
}

func (f *githubOutboxFixture) create(w http.ResponseWriter, body string) {
	f.created.Store(&body)
	w.WriteHeader(http.StatusCreated)
	owner := githubFixtureAccount
	if f.alternate.Load() {
		owner = f.alternateAccount
	}
	githubFixtureJSON(w, f.restComment(replyCommentID, owner, body))
}

func (f *githubOutboxFixture) origin() map[string]any {
	f.t.Helper()
	f.phase.Store(1)
	var message map[string]any
	triggertest.Wait(f.t, "replyable GitHub Message", func() bool {
		message = githubMessage(f.t, f.core, f.repo, "opened", f.parentID)
		return message != nil
	})
	return message
}

func (f *githubOutboxFixture) reply(role, token string, message map[string]any, op, text string) delivery.OutboxItem {
	f.t.Helper()
	return triggertest.CallRoleTool[delivery.OutboxItem](f.t, f.core.Endpoint+"/apis/mcp/"+role, token, "reply_trigger_message", delivery.ReplyRequest{
		OperationID: op, MessageID: message["id"].(string), Content: corefixture.MarkdownReply(text),
	})
}

func (f *githubOutboxFixture) outbox(id string) delivery.OutboxItem {
	f.t.Helper()
	var item delivery.OutboxItem
	require.Equal(f.t, http.StatusOK, triggertest.Request(f.t, http.MethodGet, f.core.Endpoint, "/apis/core/v1/outbox-messages/"+id, "", nil, &item))
	return item
}

func (f *githubOutboxFixture) await(id, status, code string) delivery.OutboxItem {
	f.t.Helper()
	var item delivery.OutboxItem
	triggertest.Wait(f.t, status+" "+code+" for "+id, func() bool {
		item = f.outbox(id)
		actual := ""
		if item.Receipt != nil {
			actual = item.Receipt.ErrorCode
		}
		return item.Status == status && actual == code
	})
	return item
}

func (f *githubOutboxFixture) evidenceDB() *sql.DB {
	f.t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(f.config.Dir, "trigger-state", "github.sqlite"))
	require.NoError(f.t, err)
	f.t.Cleanup(func() { require.NoError(f.t, db.Close()) })
	return db
}

func (f *githubOutboxFixture) countReadbacks() int {
	count := 0
	for line := range strings.SplitSeq(f.process.Text(), "\n") {
		var log struct{ Event, Scope string }
		if json.Unmarshal([]byte(line), &log) == nil && log.Event == "github_readback" && log.Scope == "notification/100" {
			count++
		}
	}
	return count
}

func (f *githubOutboxFixture) waitForEchoPhase(phase int32, accepted uint64) {
	f.t.Helper()
	previous := f.countReadbacks()
	f.phase.Store(phase)
	triggertest.Wait(f.t, fmt.Sprintf("notification phase %d", phase), func() bool {
		status := f.status().Repositories[f.repo]
		return f.countReadbacks() > previous && status.Accepted == accepted && status.Backlog == 0
	})
	require.Len(f.t, triggertest.ReadMessages(f.t, f.core.Endpoint), int(accepted))
}

func TestGitHubThreadDiscussionReplyRoundTrip(t *testing.T) {
	for _, kind := range []string{"Issue", "PullRequest"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newGitHubOutboxFixture(t, "demo/"+strings.ToLower(kind), kind)
			f.start()
			message := f.origin()
			require.Equal(t, f.objectURL, message["threadId"])
			issueID := githubCreateIssue(t, f.core, message)
			token := f.core.WaitRoleToken("issue", issueID)
			if kind == "Issue" {
				assertTicketReplyDoesNotSend(t, f, token)
			}
			item := f.reply("issue", token, message, "discussion-reply", "**Public reply**")
			require.Equal(t, "pending", item.Status)
			require.Equal(t, item.ID, f.reply("issue", token, message, "discussion-reply", "**Public reply**").ID)
			f.await(item.ID, "sent", "")
			require.EqualValues(t, 1, f.posts.Load())
			require.Equal(t, fmt.Sprintf("**Public reply**\n\n<!-- mass-superagent:outbox:v1:%x -->", sha256.Sum256([]byte(item.ID))), *f.created.Load())
			require.Equal(t, 1, f.status().Outbox.Confirmed)
			var nativeID int
			var nativeURL string
			err := f.evidenceDB().QueryRowContext(t.Context(), `SELECT comment_id, comment_url FROM github_outbox_evidence WHERE outbox_id = ?`, item.ID).Scan(&nativeID, &nativeURL)
			require.NoError(t, err)
			require.Equal(t, replyCommentID, nativeID)
			require.Equal(t, f.commentURL(replyCommentID), nativeURL)

			f.waitForEchoPhase(2, 1)
			triggertest.Terminate(t, f.process)
			f.config.Repositories[0].ReplyEnabled = new(false)
			disabled := f.reply("issue", token, message, "disabled-reply", "Do not send")
			f.start()
			f.await(disabled.ID, "failed", "github_reply_disabled")
			f.waitForEchoPhase(3, 2)
			f.waitForEchoPhase(4, 2)
			human := githubMessage(t, f.core, f.repo, "comment_created", "816")
			require.Contains(t, githubFixtureMessageText(t, human), "real human reply")
			require.Equal(t, message["threadId"], human["threadId"])
			if kind == "Issue" {
				githubAssertMessageLinks(t, human, f.commentURL(816))
			} else {
				githubAssertMessageLinks(t, human, f.objectURL, f.commentURL(816))
			}
			require.Nil(t, githubMessage(t, f.core, f.repo, "comment_created", "815"))
			require.Nil(t, githubMessage(t, f.core, f.repo, "notification_received", f.parentID))
			require.EqualValues(t, 1, f.posts.Load())
			t.Logf("Core readback shares thread %s for object and comment; sent reply confirmed at %s", human["threadId"], nativeURL)
		})
	}
}

func TestGitHubOutboxDefiniteNonDeliveryRestoresFallbackWhenDisabled(t *testing.T) {
	for _, scenario := range []struct {
		kind, code string
		status     int
	}{
		{kind: "Issue", code: "github_http_403", status: http.StatusForbidden},
		{kind: "PullRequest", code: "github_rate_limited", status: http.StatusTooManyRequests},
	} {
		t.Run(scenario.kind, func(t *testing.T) {
			t.Parallel()
			f := newGitHubOutboxFixture(t, "demo/"+strings.ToLower(scenario.kind)+"-fallback", scenario.kind)
			f.post = func(w http.ResponseWriter, _ *http.Request, _ string, _ int32) {
				if scenario.status == http.StatusTooManyRequests {
					w.Header().Set("Retry-After", "1")
				}
				w.WriteHeader(scenario.status)
			}
			f.start()
			item := f.reply("router", f.core.RoleToken, f.origin(), "definite-non-delivery", "GitHub rejects this reply")
			require.False(t, f.await(item.ID, "failed", scenario.code).Receipt.Uncertain)
			triggertest.Terminate(t, f.process)

			f.config.Repositories[0].ReplyEnabled = new(false)
			f.start()
			f.waitForEchoPhase(2, 2)
			require.NotNil(t, githubMessage(t, f.core, f.repo, "notification_received", f.parentID))
			require.EqualValues(t, 1, f.posts.Load())
		})
	}
}

func assertTicketReplyDoesNotSend(t *testing.T, f *githubOutboxFixture, token string) {
	t.Helper()
	create := corefixture.TicketInput(f.core.Dir, "ticket-reply-only")
	create.Content = corefixture.WorkContent("Review")
	ticket := triggertest.CallRoleTool[ticketpkg.WorkReceipt](t, f.core.Endpoint+"/apis/mcp/issue", token, "create_ticket", create).Ticket
	author := f.core.WaitRoleToken("ticket", ticket.ID)
	reply := triggertest.CallRoleTool[ticketpkg.ReplyReceipt](t, f.core.Endpoint+"/apis/mcp/ticket", author, "reply_issue", ticketpkg.ReplyIssueRequest{OperationID: "private", Content: corefixture.MarkdownReply("Internal detail")})
	require.NotEmpty(t, reply.EventID)
	var result struct{ Items []delivery.OutboxItem }
	require.Equal(t, http.StatusOK, triggertest.Request(t, http.MethodGet, f.core.Endpoint, "/apis/core/v1/outbox-messages", "", nil, &result))
	require.Empty(t, result.Items)
	require.Zero(t, f.posts.Load())
}

func TestGitHubOutboxYieldsBetweenPagesAndRechecksParentBeforePost(t *testing.T) {
	t.Parallel()
	f := newGitHubOutboxFixture(t, "demo/replaced", "Issue")
	f.paginate.Store(true)
	pages := make(chan string, 16)
	f.readCommentPage = func(page string) {
		select {
		case pages <- page:
		default:
			t.Error("unexpected additional comment page")
		}
		if page == "2" {
			f.replaceParent.Store(true)
		}
	}
	f.start()
	origin := f.origin()
	triggertest.Terminate(t, f.process)
	first := f.reply("router", f.core.RoleToken, origin, "earlier-reply", "Earlier reply")
	second := f.reply("router", f.core.RoleToken, origin, "later-reply", "Later reply")
	f.start()

	f.await(first.ID, "failed", "github_reply_target_changed")
	f.await(second.ID, "failed", "github_reply_target_changed")
	require.Len(t, pages, 3)
	require.Equal(t, []string{"1", "1", "2"}, []string{<-pages, <-pages, <-pages})
	require.Zero(t, f.posts.Load())
	var evidence int
	require.NoError(t, f.evidenceDB().QueryRowContext(t.Context(), `SELECT count(*) FROM github_outbox_evidence`).Scan(&evidence))
	require.Zero(t, evidence)
}

func TestGitHubOutboxLostCreateReconcilesOnlyTheSenderAcrossPages(t *testing.T) {
	t.Parallel()
	f := newGitHubOutboxFixture(t, "demo/lost", "Issue")
	f.paginate.Store(true)
	f.hideCreated.Store(true)
	f.post = func(w http.ResponseWriter, _ *http.Request, body string, _ int32) {
		f.created.Store(&body)
		dropGitHubOutboxResponse(t, w)
	}
	f.start()
	item := f.reply("router", f.core.RoleToken, f.origin(), "lost-create", "Public result")
	unknown := f.await(item.ID, "failed", "github_comment_outcome_unknown")
	require.True(t, unknown.Receipt.Uncertain)
	before := f.secondPages.Load()
	firstBefore := f.firstPages.Load()
	f.core.Advance(61)
	triggertest.Wait(t, "pagination with forged marker did not settle", func() bool {
		current := f.outbox(item.ID)
		return f.secondPages.Load() > before && current.Receipt != nil && current.Receipt.RetryAt != unknown.Receipt.RetryAt
	})
	require.Greater(t, f.firstPages.Load(), firstBefore)
	require.True(t, f.outbox(item.ID).Receipt.Uncertain)
	require.EqualValues(t, 1, f.posts.Load())
	previous := f.outbox(item.ID).Receipt.RetryAt
	before = f.secondPages.Load()
	firstBefore = f.firstPages.Load()
	f.failSecondPage.Store(true)
	f.core.Advance(122)
	triggertest.Wait(t, "a failed comment page keeps the original attempt uncertain", func() bool {
		current := f.outbox(item.ID)
		return f.secondPages.Load() > before && current.Receipt != nil && current.Receipt.Uncertain && current.Receipt.RetryAt != previous
	})
	require.Greater(t, f.firstPages.Load(), firstBefore)
	require.EqualValues(t, 1, f.posts.Load())
	triggertest.Terminate(t, f.process)
	f.config.Repositories[0].ReplyEnabled = new(false)
	f.failSecondPage.Store(false)
	f.hideCreated.Store(false)
	f.core.Advance(300)
	f.start()
	sent := f.await(item.ID, "sent", "")
	require.True(t, sent.Receipt.Uncertain)
	require.EqualValues(t, 1, f.posts.Load())
}

func (f *githubOutboxFixture) seedLegacyEvidence() {
	f.t.Helper()
	ctx := f.t.Context()
	schema, err := os.ReadFile("../../../pkg/github/schema/v7.sql")
	require.NoError(f.t, err)
	previous := filepath.Join(f.config.Dir, "trigger-state", "github.sqlite")
	f.config.Dir = f.t.TempDir()
	path := filepath.Join(f.config.Dir, "trigger-state", "github.sqlite")
	db, closeDB, err := triggerdb.Open(ctx, path, triggerdb.Identity{ApplicationID: 0x47485452, Version: 7, Source: "github", AccountID: githubFixtureAccount}, string(schema))
	require.NoError(f.t, err)
	defer closeDB()
	_, err = db.ExecContext(ctx, "ATTACH DATABASE ? AS previous", previous)
	require.NoError(f.t, err)
	result, err := db.ExecContext(ctx, `INSERT INTO github_outbox_evidence SELECT outbox_id,repository,subject_type,number,subject_id,phase,started_at,comment_id,comment_url,error_code,retry_from FROM previous.github_outbox_evidence WHERE account_id=?`, githubFixtureAccount)
	require.NoError(f.t, err)
	count, err := result.RowsAffected()
	require.NoError(f.t, err)
	require.EqualValues(f.t, 1, count)
}

func (f *githubOutboxFixture) visitOtherAccount(id string) {
	f.t.Helper()
	beforeReads, beforePosts := f.reads.Load(), f.posts.Load()
	original := f.config.CoreEndpoint
	previous := f.alternate.Load()
	phase := f.phase.Swap(0)
	defer func() {
		f.config.CoreEndpoint = original
		f.alternate.Store(previous)
		f.phase.Store(phase)
	}()
	f.alternate.Store(!previous)
	account := f.alternateAccount
	if previous {
		account = githubFixtureAccount
	}
	var polls, unexpected atomic.Int32
	deliveryList := func(r *http.Request) bool {
		return r.Method == http.MethodGet && r.URL.Path == "/apis/core/v1/outbox-messages" &&
			r.URL.Query().Get("view") == "delivery" && r.Header.Get("X-Superagent-Account-Id") == account
	}
	f.config.CoreEndpoint = f.core.Proxy(func(_ http.ResponseWriter, r *http.Request) bool {
		if !deliveryList(r) {
			unexpected.Add(1)
		}
		return false
	}, func(response *http.Response) error {
		req := response.Request
		if response.StatusCode == http.StatusOK && deliveryList(req) && req.URL.Query().Get("cursor") == "" {
			polls.Add(1)
		}
		return nil
	}).URL
	f.start()
	triggertest.Wait(f.t, "next successful delivery poll for "+account, func() bool { return polls.Load() >= 2 })
	require.Equal(f.t, account, f.status().AccountID)
	require.Zero(f.t, f.status().Outbox)
	triggertest.Terminate(f.t, f.process)
	require.Equal(f.t, "pending", f.outbox(id).Status)
	require.Zero(f.t, unexpected.Load())
	require.Equal(f.t, beforeReads, f.reads.Load())
	require.Equal(f.t, beforePosts, f.posts.Load())
}

func TestGitHubOutboxRestartWithOpenIntentExpiresWithoutResending(t *testing.T) {
	t.Parallel()
	f := newGitHubOutboxFixture(t, "demo/interrupted", "Issue")
	f.post = func(_ http.ResponseWriter, r *http.Request, _ string, _ int32) { <-r.Context().Done() }
	f.start()
	message := f.origin()
	item := f.reply("router", f.core.RoleToken, message, "unsettled-intent", "Could have been sent")
	triggertest.Wait(t, "POST arrived but was not settled", func() bool { return f.posts.Load() == 1 })
	require.NoError(t, f.process.Kill())
	select {
	case err := <-f.process.Done:
		require.Error(t, err)
		f.process.Done <- err
	case <-time.After(5 * time.Second):
		t.Fatal("GitHub Trigger did not exit")
	}
	require.Equal(t, "pending", f.outbox(item.ID).Status)
	f.seedLegacyEvidence()
	f.visitOtherAccount(item.ID)
	f.start()
	require.True(t, f.await(item.ID, "failed", "github_comment_outcome_unknown").Receipt.Uncertain)
	require.EqualValues(t, 1, f.posts.Load())
	triggertest.Terminate(t, f.process)

	_, err := f.evidenceDB().ExecContext(t.Context(), `UPDATE github_outbox_evidence SET started_at = ? WHERE outbox_id = ?`,
		time.Now().Add(-25*time.Hour).UnixNano(), item.ID)
	require.NoError(t, err)
	f.core.Advance(61)
	before := f.reads.Load()
	f.start()
	expired := f.await(item.ID, "failed", "github_reconciliation_expired")
	require.True(t, expired.Receipt.Uncertain)
	require.Empty(t, expired.Receipt.RetryAt)
	require.Equal(t, 1, f.status().Outbox.Uncertain)
	require.Equal(t, before, f.reads.Load())
	require.EqualValues(t, 1, f.posts.Load())
	var events struct{ Items []corefixture.InternalEvent }
	require.Equal(t, http.StatusOK, triggertest.Request(t, http.MethodGet, f.core.Endpoint, "/apis/core/v1/internal-events?limit=200", "", nil, &events))
	failures := 0
	for _, event := range events.Items {
		if event.Kind != "outbox_failed" {
			continue
		}
		failures++
		require.Equal(t, "router", event.Recipient.Kind)
		require.Equal(t, "github_reconciliation_expired", expired.Receipt.ErrorCode)
		require.NotEmpty(t, event.Refs)
		require.Contains(t, string(event.Refs[0]), item.ID)
	}
	require.Equal(t, 1, failures)
}

func TestGitHubOutboxRetryWaitsForCoreAndGitHubRateLimit(t *testing.T) {
	t.Parallel()
	f := newGitHubOutboxFixture(t, "demo/limited", "Issue")
	var retriedAt atomic.Int64
	f.post = func(w http.ResponseWriter, _ *http.Request, body string, attempt int32) {
		if attempt == 1 {
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		retriedAt.Store(time.Now().UnixNano())
		f.create(w, body)
	}
	f.start()
	item := f.reply("router", f.core.RoleToken, f.origin(), "rate-limited", "Try again when both providers are ready")
	failed := f.await(item.ID, "failed", "github_rate_limited")
	require.False(t, failed.Receipt.Uncertain)
	require.NotEmpty(t, failed.Receipt.RetryAt)
	pause := f.status().RateLimitedUntil
	require.True(t, pause.After(time.Now()))
	triggertest.Terminate(t, f.process)
	f.start()
	require.Equal(t, pause, f.status().RateLimitedUntil)
	require.EqualValues(t, 1, f.posts.Load())
	f.core.Advance(61)
	require.EqualValues(t, 1, f.posts.Load())
	f.await(item.ID, "sent", "")
	require.GreaterOrEqual(t, retriedAt.Load(), pause.UnixNano())
	require.EqualValues(t, 2, f.posts.Load())
}

func TestGitHubOutboxConfirmedEvidenceSurvivesCorePatchTimeoutAndConflict(t *testing.T) {
	t.Parallel()
	f := newGitHubOutboxFixture(t, "demo/core-fault", "Issue")
	var patches, conflictReads atomic.Int32
	var allow atomic.Bool
	commands := make(chan string, 16)
	f.config.CoreEndpoint = f.core.Proxy(func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasPrefix(r.URL.Path, "/apis/core/v1/outbox-messages/") {
			return false
		}
		if r.Method == http.MethodGet {
			conflictReads.Add(1)
			return false
		}
		if r.Method != http.MethodPatch {
			return false
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error("read Core settlement request")
		}
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		select {
		case commands <- string(body):
		default:
			t.Error("too many Core settlement attempts")
		}
		attempt := patches.Add(1)
		if attempt == 1 {
			<-r.Context().Done()
			return true
		}
		if !allow.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return true
		}
		if conflictReads.Load() == 0 {
			w.WriteHeader(http.StatusConflict)
			githubFixtureJSON(w, map[string]any{"error": map[string]any{"code": "conflict", "retryable": false}})
			return true
		}
		return false
	}, nil).URL
	f.start()
	item := f.reply("router", f.core.RoleToken, f.origin(), "core-patch-timeout", "Send once")
	triggertest.Wait(t, "Core timeout observed", func() bool {
		return strings.Contains(f.process.Text(), `"event":"github_outbox_receipt_unconfirmed"`)
	})
	require.Equal(t, 1, f.status().Outbox.Confirmed)
	require.Equal(t, "pending", f.outbox(item.ID).Status)
	triggertest.Terminate(t, f.process)
	f.config.Repositories[0].ReplyEnabled = new(false)
	prior := patches.Load()
	f.seedLegacyEvidence()
	f.visitOtherAccount(item.ID)
	require.Equal(t, prior, patches.Load())
	allow.Store(true)
	before := f.reads.Load()
	f.start()
	f.await(item.ID, "sent", "")
	require.EqualValues(t, 1, conflictReads.Load())
	require.Equal(t, before, f.reads.Load())
	require.EqualValues(t, 1, f.posts.Load())
	require.GreaterOrEqual(t, len(commands), 3)
	first := <-commands
	for len(commands) > 0 {
		require.JSONEq(t, first, <-commands)
	}
}

func dropGitHubOutboxResponse(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	conn, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		t.Error(err)
		return
	}
	_ = conn.Close()
}

func TestGitHubSameObservationAcrossAccounts(t *testing.T) {
	for _, account := range []string{"9223372036854775807", "9223372036854775808", "18446744073709551615"} {
		t.Run(account, func(t *testing.T) {
			t.Parallel()
			testAccountSwitch(t, account)
		})
	}
}

func testAccountSwitch(t *testing.T, account string) {
	f := newGitHubOutboxFixture(t, "demo/accounts", "Issue")
	f.alternateAccount = account
	var conflict, readback atomic.Bool
	f.config.CoreEndpoint = f.core.Proxy(func(w http.ResponseWriter, r *http.Request) bool {
		expected := githubFixtureAccount
		if f.alternate.Load() {
			expected = account
		}
		if got := r.Header.Get("X-Superagent-Account-Id"); got != expected {
			t.Errorf("account header for %s %s = %q, want %q", r.Method, r.URL.Path, got, expected)
		}
		if expected == account && strings.HasPrefix(r.URL.Path, "/apis/core/v1/outbox-messages/") {
			if r.Method == http.MethodPatch && conflict.CompareAndSwap(false, true) {
				w.WriteHeader(http.StatusConflict)
				githubFixtureJSON(w, map[string]any{"error": map[string]any{"code": "conflict", "retryable": false}})
				return true
			}
			if r.Method == http.MethodGet && conflict.Load() {
				readback.Store(true)
			}
		}
		return false
	}, nil).URL
	f.start()
	first := f.origin()
	triggertest.Terminate(t, f.process)
	f.alternate.Store(true)
	f.start()
	var second map[string]any
	triggertest.Wait(t, "same observation delivered for second account", func() bool {
		for _, message := range triggertest.ReadMessages(t, f.core.Endpoint) {
			if message["id"] != first["id"] && githubMessageMeta(message)["observation"] == "opened" {
				second = message
				return true
			}
		}
		return false
	})
	require.NotEmpty(t, first["sourceMessageId"])
	require.Equal(t, first["sourceMessageId"], second["sourceMessageId"])
	triggertest.Terminate(t, f.process)
	item := f.reply("router", f.core.RoleToken, second, "alternate-reply", "Second account")
	f.visitOtherAccount(item.ID)
	f.start()
	f.await(item.ID, "sent", "")
	require.True(t, readback.Load())
	require.EqualValues(t, 1, f.posts.Load())
	triggertest.Terminate(t, f.process)
	f.alternate.Store(false)
	f.start()
	require.Zero(t, f.status().Outbox)
	require.Len(t, triggertest.ReadMessages(t, f.core.Endpoint), 2)
	require.EqualValues(t, 1, f.status().Repositories[f.repo].Accepted)
}
