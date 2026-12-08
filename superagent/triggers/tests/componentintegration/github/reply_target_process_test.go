package github_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/triggers/internal/coreclient"
	"github.com/zoumo/mass/superagent/triggers/internal/triggertest"
)

func TestGitHubThreadReplyTargetsAndEchoGateAtAdmission(t *testing.T) {
	t.Parallel()
	f := newGitHubCoreFixture(t)
	const issueRepo, pullRepo, inboundRepo = "demo/issues", "demo/pulls", "demo/inbound"
	const issueID = 9007199254740995
	const marker = "<!-- mass-superagent:outbox:v1:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa -->"
	old := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	fresh := old.Add(time.Hour + time.Minute)
	issueURL := githubObjectURL(issueRepo, "issues", 42)
	pullURL := githubObjectURL(pullRepo, "pull", 42)
	var phase atomic.Int32
	issueComment := func(id int, body, login string, authorID json.Number, at time.Time) map[string]any {
		comment := githubFixtureComment(id, fmt.Sprintf("%s#issuecomment-%d", issueURL, id), body, "User", at)
		author := map[string]any{"login": login, "__typename": "User"}
		if authorID != "" {
			author["databaseId"] = authorID
		}
		comment["author"] = author
		return comment
	}
	var selfLookup, externalLookup, unresolvedLookup atomic.Int32
	var unresolvedStatus, lastUnresolvedStatus atomic.Int32
	unresolvedStatus.Store(http.StatusServiceUnavailable)
	upstream := githubFixtureHandler(t, func(w http.ResponseWriter, _ *http.Request) {
		current := phase.Load()
		notices := []githubNotification{}
		if current > 0 {
			notices = append(notices,
				githubFixtureNotice(100, 42, "DEMO/ISSUES", "Issue", "comment", fresh.Add(time.Duration(current)*time.Second)),
				githubFixtureNotice(200, 42, pullRepo, "PullRequest", "review_requested", fresh),
				githubFixtureNotice(300, 42, inboundRepo, "Issue", "mention", fresh))
		}
		githubFixtureJSON(w, notices)
	}, func(w http.ResponseWriter, q githubFixtureQuery) {
		current := phase.Load()
		switch q.repository() {
		case issueRepo:
			if q.connection() == "" {
				issue := githubFixtureIssue(issueID, 42, fresh)
				updatedPhase := min(current, 3)
				issue["updatedAt"] = fresh.Add(time.Duration(updatedPhase) * time.Second)
				githubFixtureObject(w, q, issue)
				return
			}
			items := []map[string]any{
				issueComment(800, "historical sender text", "OldSenderName", githubFixtureAccount, old),
				issueComment(801, "historical external text", "reviewer", "444", old),
			}
			if current >= 2 {
				self := issueComment(802, "sender original text", "SENDER", githubFixtureAccount, fresh.Add(time.Second))
				if current >= 3 {
					self["body"] = "sender edited text"
					self["updatedAt"] = fresh.Add(2 * time.Second)
				}
				items = append(items, self)
			}
			if current >= 3 {
				items = append(items,
					issueComment(803, "sender confirmed through REST", "renamed-sender", "", fresh),
					issueComment(804, "external comment "+marker, "SENDER", "", fresh),
					issueComment(805, "external comment awaiting author confirmation", "other-reviewer", "", fresh))
			}
			githubFixtureObject(w, q, map[string]any{"comments": githubFixturePage(items, "")})
		case pullRepo, "/":
			switch q.connection() {
			case "":
				githubFixtureObject(w, q, githubFixturePull(pullRepo, 42, fresh))
			case "comments":
				if q.Variables.ID == "inline-thread" {
					inline := githubFixtureComment(901, pullURL+"#discussion_r901", "inline review", "User", fresh)
					githubFixtureRespond(w, map[string]any{"node": map[string]any{"comments": githubFixturePage([]any{inline}, "")}})
					return
				}
				comment := githubFixtureComment(900, pullURL+"#issuecomment-900", "PR main discussion", "User", fresh)
				githubFixtureObject(w, q, map[string]any{"comments": githubFixturePage([]any{comment}, "")})
			case "reviewThreads":
				githubFixtureObject(w, q, map[string]any{"reviewThreads": githubFixturePage([]any{map[string]string{"id": "inline-thread"}}, "")})
			default:
				githubFixtureEmpty(w, q)
			}
		case inboundRepo:
			if q.connection() == "" {
				githubFixtureObject(w, q, githubFixtureIssue(642, 42, old))
				return
			}
			githubFixtureEmpty(w, q)
		default:
			t.Errorf("unexpected GitHub query %s", q.Query)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := strings.CutPrefix(r.URL.Path, "/repos/"+issueRepo+"/issues/comments/")
		if !ok || r.Method != http.MethodGet {
			upstream.ServeHTTP(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+githubFixtureToken {
			t.Error("GitHub identity lookup did not use the adapter credential")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var authorID json.Number
		switch id {
		case "803":
			selfLookup.Add(1)
			authorID = githubFixtureAccount
		case "804":
			externalLookup.Add(1)
			authorID = "444"
		case "805":
			unresolvedLookup.Add(1)
			status := unresolvedStatus.Load()
			lastUnresolvedStatus.Store(status)
			if status != http.StatusOK {
				w.WriteHeader(int(status))
				return
			}
			authorID = "555"
		default:
			t.Errorf("unexpected GitHub identity lookup for %s", id)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		githubFixtureJSON(w, map[string]any{"id": json.Number(id), "user": map[string]any{"id": authorID}})
	}))
	t.Cleanup(fixture.Close)

	var captureMu sync.Mutex
	var captures []coreclient.TriggerSubmission
	proxy := f.Proxy(func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost && r.URL.Path == "/apis/core/v1/trigger-messages" {
			data, err := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(data))
			var submission coreclient.TriggerSubmission
			if err != nil || json.Unmarshal(data, &submission) != nil {
				t.Error("cannot decode GitHub admission")
			} else {
				captureMu.Lock()
				captures = append(captures, submission)
				captureMu.Unlock()
			}
		}
		return false
	}, nil)
	c := githubTestConfig(f)
	c.CoreEndpoint = proxy.URL
	c.Repositories = []githubRepository{
		{Repository: "Demo/Issues"}, {Repository: pullRepo, ReplyEnabled: new(true)}, {Repository: inboundRepo, ReplyEnabled: new(false)},
	}
	process, statusURL := startGitHubFixture(t, fixture.URL, c)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("GitHub Trigger log:\n%s", process.Text())
		}
	})
	triggertest.Wait(t, "Notifications baseline", func() bool { return readGitHubStatus(t, statusURL).Notifications.State == "ready" })

	previousReadbacks := 0
	waitForReadback := func(next int32, expectedIssueAdmissions uint64) {
		phase.Store(next)
		triggertest.Wait(t, fmt.Sprintf("issue notification version %d is consumed", next), func() bool {
			readbacks := 0
			for line := range strings.SplitSeq(process.Text(), "\n") {
				var event struct {
					Event, Repository, Scope string
				}
				if json.Unmarshal([]byte(line), &event) == nil && event.Event == "github_readback" &&
					event.Repository == issueRepo && event.Scope == "notification/100" {
					readbacks++
				}
			}
			if readbacks <= previousReadbacks {
				return false
			}
			repos := readGitHubStatus(t, statusURL).Repositories
			issue := repos[issueRepo]
			return issue.Accepted == expectedIssueAdmissions && repos[pullRepo].Accepted == 3 && repos[inboundRepo].Accepted == 1 &&
				issue.Backlog+repos[pullRepo].Backlog+repos[inboundRepo].Backlog == 0
		})
		previousReadbacks++
	}
	waitForReadback(1, 1)
	waitForReadback(2, 1)
	phase.Store(3)
	var lastAttempt time.Time
	for _, status := range []int32{http.StatusServiceUnavailable, http.StatusNotFound} {
		unresolvedStatus.Store(status)
		triggertest.Wait(t, "unconfirmed author keeps the notice pending", func() bool {
			repo := readGitHubStatus(t, statusURL).Repositories[issueRepo]
			readback := repo.Streams["notification/100"]
			if lastUnresolvedStatus.Load() != status || repo.PendingReadbacks != 1 ||
				readback.LastError != "github_comment_author_unconfirmed" || !readback.NextAttemptAt.After(lastAttempt) {
				return false
			}
			lastAttempt = readback.NextAttemptAt
			return true
		})
		require.Len(t, triggertest.ReadMessages(t, f.Endpoint), 5)
	}
	unresolvedStatus.Store(http.StatusOK)
	waitForReadback(3, 3)
	require.Positive(t, selfLookup.Load())
	require.Positive(t, externalLookup.Load())
	require.GreaterOrEqual(t, unresolvedLookup.Load(), int32(3))
	triggertest.Terminate(t, process)
	selfReads, externalReads, recoveredReads := selfLookup.Load(), externalLookup.Load(), unresolvedLookup.Load()
	process, statusURL = startGitHubFixture(t, fixture.URL, c)
	previousReadbacks = 0
	waitForReadback(4, 3)
	require.Equal(t, selfReads, selfLookup.Load())
	require.Equal(t, externalReads, externalLookup.Load())
	require.Equal(t, recoveredReads, unresolvedLookup.Load())

	captureMu.Lock()
	admissions := append([]coreclient.TriggerSubmission(nil), captures...)
	captureMu.Unlock()
	require.Len(t, admissions, 7)
	issueTarget := `{"version":1,"kind":"discussion_comment","repository":"demo/issues","subjectType":"issue","number":42,"subjectId":"9007199254740995"}`
	prTarget := `{"version":1,"kind":"discussion_comment","repository":"demo/pulls","subjectType":"pull_request","number":42,"subjectId":"742"}`
	targets := map[string]string{"9007199254740995": issueTarget, "804": issueTarget, "805": issueTarget, "742": prTarget, "900": prTarget, "901": "", "642": ""}
	threads := map[string]string{
		"9007199254740995": issueURL, "804": issueURL, "805": issueURL,
		"742": pullURL, "900": pullURL, "901": pullURL, "642": githubObjectURL(inboundRepo, "issues", 42),
	}
	for _, admission := range admissions {
		var meta map[string]any
		require.NoError(t, json.Unmarshal(admission.Message.Meta, &meta))
		id, ok := meta["objectId"].(string)
		require.True(t, ok)
		target, found := targets[id]
		require.True(t, found, "unexpected submission for %s", id)
		delete(targets, id)
		require.Equal(t, threads[id], admission.Message.ThreadID)
		if target == "" {
			require.Empty(t, admission.ReplyTarget)
		} else {
			require.JSONEq(t, target, string(admission.ReplyTarget))
		}
	}
	require.Empty(t, targets)
	messages := triggertest.ReadMessages(t, f.Endpoint)
	require.Len(t, messages, 7)
	opened := githubFixtureMessageText(t, githubMessage(t, f, issueRepo, "opened", "9007199254740995"))
	require.Contains(t, opened, "historical external text")
	require.NotContains(t, opened, "historical sender text")
	human := githubMessage(t, f, issueRepo, "comment_created", "804")
	require.Contains(t, githubFixtureMessageText(t, human), "external comment "+marker)
	require.Equal(t, "444", githubMessageMeta(human)["authorId"])
	recovered := githubMessage(t, f, issueRepo, "comment_created", "805")
	require.Contains(t, githubFixtureMessageText(t, recovered), "external comment awaiting author confirmation")
	require.Equal(t, "555", githubMessageMeta(recovered)["authorId"])
	require.NotNil(t, githubMessage(t, f, inboundRepo, "notification_received", "642"))
}
