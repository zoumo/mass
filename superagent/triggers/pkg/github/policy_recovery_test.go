package github

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestGitHubTrackedCIRecoveryDoesNotWaitForDiscussion(t *testing.T) {
	fixture := newTrackedCIFixture(t)
	head := strings.Repeat("a", 40)
	recoveredHead, recoveredMerge := strings.Repeat("b", 40), strings.Repeat("c", 40)
	fixture.readNotice()
	fixture.deliver()
	fixture.poll("pull", head)

	fixture.update(func(state *trackedCIUpstream) { state.labels = []any{map[string]string{"name": githubLabelIgnore}} })
	fixture.poll("pull")
	require.False(t, fixture.tracked().Active)
	require.Equal(t, githubReasonIgnore, fixture.policy().Reason)
	fixture.update(func(state *trackedCIUpstream) {
		state.labels = nil
		state.discussionUnavailable = true
		state.suites[head] = []any{trackedCISuite("blocked-era", "test", "pull_request", 1, 1, "COMPLETED", "FAILURE", head)}
	})
	fixture.restart()
	fixture.poll()
	require.False(t, fixture.tracked().Active, "label-only changes cannot restart tracking")

	noticeScope := fixture.readNotice()
	require.Equal(t, githubPolicyRecovering, fixture.policy().State)
	require.True(t, fixture.tracked().Active, "the qualifying notice reactivates CI even if discussion fails")
	fixture.update(func(state *trackedCIUpstream) {
		state.push(recoveredHead, recoveredMerge)
		state.suites[recoveredMerge] = []any{trackedCISuite("current-baseline", "test", "pull_request", 2, 1, "COMPLETED", "SUCCESS", recoveredHead)}
	})
	fixture.poll("pull", recoveredHead, recoveredMerge)
	require.Equal(t, recoveredMerge, fixture.snapshot().Merge.SHA)
	require.Empty(t, fixture.pending(), "recovery baselines activity while ignored")
	insertLegacyPending(t, fixture.trigger.store, fixture.repo.Repository, "old-discussion", "pull", 42)
	fixture.deliver()
	discussionPending := fixture.pending()
	require.Len(t, discussionPending, 1, "recovery must not release queued discussion early")
	fixture.restart()
	fixture.update(func(state *trackedCIUpstream) {
		state.suites[recoveredMerge] = append(state.suites[recoveredMerge],
			trackedCISuite("after-recovery", "test", "pull_request", 3, 1, "COMPLETED", "SUCCESS", recoveredHead))
	})
	fixture.poll("pull", recoveredHead, recoveredMerge)
	require.Equal(t, githubPolicyRecovering, fixture.policy().State, "discussion is still pending")
	pending := fixture.pending()
	require.Len(t, pending, 2)
	require.Equal(t, "github:actions:run/after-recovery/1/success", policySubmissionMeta(t, pending[1])["sourceEventId"])
	fixture.deliver()
	delivery, err := fixture.trigger.store.delivery(fixture.repo.Repository)
	require.NoError(t, err)
	require.Empty(t, delivery.LastDeliveryError)
	require.Len(t, fixture.submitted(), 2)
	require.Equal(t, discussionPending, fixture.pending(), "only CI reaches Core without a discussion baseline")

	fixture.update(func(state *trackedCIUpstream) { state.discussionUnavailable = false })
	require.NoError(t, fixture.trigger.readBack(t.Context(), fixture.repo, noticeScope))
	notice, err := fixture.trigger.store.stream(fixture.repo.Repository, noticeScope)
	require.NoError(t, err)
	require.False(t, notice.Active, "discussion recovery completes on the notification, not a CI round")
	require.Equal(t, githubPolicyFollow, fixture.policy().State)
	require.Equal(t, discussionPending, fixture.pending())
	fixture.deliver()
	require.Empty(t, fixture.pending(), "discussion recovery must not replay historical activity")

	fixture.update(func(state *trackedCIUpstream) { state.state = "MERGED" })
	fixture.poll("pull")
	require.False(t, fixture.tracked().Active)
	require.Equal(t, githubReasonPullClosed, fixture.policy().Reason)
	fixture.restart()
	fixture.poll()

	fixture.update(func(state *trackedCIUpstream) {
		state.state = "OPEN"
		state.push(recoveredHead, recoveredMerge)
	})
	noticeScope = fixture.readNotice()
	notice, err = fixture.trigger.store.stream(fixture.repo.Repository, noticeScope)
	require.NoError(t, err)
	require.False(t, notice.Active, "discussion also completes before the first CI read")
	require.Equal(t, githubPolicyFollow, fixture.policy().State)
	fixture.poll("pull", recoveredHead, recoveredMerge)
	require.Empty(t, fixture.pending(), "resume must not replay previously queued completions")
}

func newPolicyPullServer(t *testing.T, repo string, updated time.Time) *httptest.Server {
	t.Helper()
	labels := map[string]any{"nodes": []any{}, "pageInfo": map[string]any{"hasNextPage": false}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query, variables := githubDiscussionQuery(t, r)
		switch {
		case strings.Contains(query, "checkSuites("):
			oid, _ := variables["oid"].(string)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"repository": map[string]any{
				"object": map[string]any{"oid": oid, "checkSuites": githubDiscussionPage([]any{}, "")},
			}}})
		case strings.Contains(query, "reviewThreads("):
			_ = json.NewEncoder(w).Encode(map[string]any{"data": githubDiscussionSubject("pullRequest",
				map[string]any{"reviewThreads": githubDiscussionPage([]any{}, "")})})
		case strings.Contains(query, "reviews("):
			_ = json.NewEncoder(w).Encode(map[string]any{"data": githubDiscussionSubject("pullRequest",
				map[string]any{"reviews": githubDiscussionPage([]any{}, "")})})
		case strings.Contains(query, "comments("):
			_ = json.NewEncoder(w).Encode(map[string]any{"data": githubDiscussionSubject("pullRequest",
				map[string]any{"comments": githubDiscussionPage([]any{}, "")})})
		case strings.Contains(query, "pullRequest("):
			if !strings.Contains(query, "updatedAt") {
				_ = json.NewEncoder(w).Encode(map[string]any{"data": githubDiscussionSubject("pullRequest", map[string]any{
					"state": "OPEN", "labels": labels,
				})})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": githubDiscussionSubject("pullRequest", map[string]any{
				"fullDatabaseId": "7042", "number": 42, "title": "Policy pull", "body": "Current body",
				"state": "OPEN", "isDraft": false, "createdAt": updated.Add(-time.Hour), "updatedAt": updated,
				"mergeable": "MERGEABLE", "potentialMergeCommit": nil,
				"baseRefOid": strings.Repeat("d", 40), "baseRefName": "main",
				"headRefOid": strings.Repeat("a", 40), "headRepository": map[string]any{"nameWithOwner": repo},
				"labels": labels,
			})})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return server
}
