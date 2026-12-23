package github

import (
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/triggers/internal/coreclient"
	"github.com/zoumo/mass/superagent/triggers/internal/triggerdb"
)

func TestGitHubNotificationsOnlyRetiresLegacyDiscussionSchedule(t *testing.T) {
	const repo = "demo/project"
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	repository := githubRepository{Repository: repo, ReplyEnabled: new(false)}
	config := githubConfig{
		AccountID: "1", LabelFilterEnabled: true, DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"),
		Repositories: []githubRepository{repository},
	}
	store, closeStore, err := openGitHubStore(ctx, config)
	require.NoError(t, err)
	_, err = store.db.ExecContext(ctx, `INSERT INTO github_streams
		(account_id, repository, scope, kind, active, enabled_at) VALUES (?, ?, ?, 'parent', 1, ?)`,
		config.AccountID, repo, githubIssueScanScope, githubTimeValue(now.Add(-time.Hour)))
	require.NoError(t, err)
	for number := 1; number <= 42; number++ {
		object := githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: number}
		watch := githubStreamState{Active: true, NextAttemptAt: now.Add(-time.Minute)}
		policy := githubPolicyRecord{Kind: object.Kind, Number: object.Number, State: githubPolicyBlocked, Reason: githubReasonIssueClosed}
		if number == 42 {
			policy.State, policy.Reason = githubPolicyFollow, ""
			policy.Admitted, policy.EverFollowed = true, true
			policy.Labels = []string{githubLabelFollowUp}
		}
		require.NoError(t, store.commitGitHubObject(githubObjectCommit{
			Repository: repository, Object: object, Policy: policy, Watch: &watch, EnabledAt: now.Add(-time.Hour),
		}))
	}
	closeStore()

	issue := &policyIssueState{labels: []string{githubLabelFollowUp}, state: "OPEN", updated: now.Add(-time.Hour)}
	fixture := newPolicyRoundServer(t, issue)
	coreServer, recorder := newPolicyCoreServer(t)
	t.Cleanup(coreServer.Close)
	core, err := coreclient.New(coreServer.URL, time.Second, strings.Repeat("x", 32), githubSource, config.AccountID)
	require.NoError(t, err)
	reopen := func() (githubTrigger, func()) {
		t.Helper()
		store, closeStore, err := openGitHubStore(ctx, config)
		require.NoError(t, err)
		return githubTrigger{
			config: config, store: store, api: newGitHubAPI(fixture.server.URL, "fixture", time.Second),
			core: core, interval: time.Minute, log: json.NewEncoder(io.Discard), outboxNext: time.Now().Add(time.Hour),
		}, closeStore
	}
	trigger, stop := reopen()
	t.Cleanup(func() { stop() })
	stream, err := trigger.store.stream(repo, githubIssueScanScope)
	require.NoError(t, err)
	require.False(t, stream.Active)
	status, err := trigger.store.readStatus(ctx)
	require.NoError(t, err)
	require.Len(t, status.Repositories[repo].Objects, 42)
	for key, object := range status.Repositories[repo].Objects {
		require.Equal(t, "inactive", object.ReadbackState, key)
		require.Zero(t, object.NextAttemptAt, key)
	}
	require.NoError(t, trigger.round(ctx))
	issue.set([]string{githubLabelFollowUp, "another-label"}, "OPEN", false)
	resetPolicyInboxPoll(t, trigger.store)
	require.NoError(t, trigger.round(ctx))
	require.Equal(t, []string{"/notifications", "/notifications"}, fixture.requests())

	changed := now.Add(5 * time.Second)
	issue.addComment("@bot new notification", changed)
	fixture.notify(repo, 42, changed)
	resetPolicyInboxPoll(t, trigger.store)
	require.NoError(t, trigger.round(ctx))
	require.Equal(t, 1, policyPendingCount(t, trigger.store, repo, ""))
	stop()

	trigger, stop = reopen()
	resetPolicyInboxPoll(t, trigger.store)
	require.NoError(t, trigger.round(ctx))
	require.Len(t, recorder.submitted(), 1)
	require.Zero(t, policyPendingCount(t, trigger.store, repo, ""))
}

func TestGitHubRejectedPullNotificationStopsTrackedCI(t *testing.T) {
	for _, scenario := range []struct {
		name, state string
		filter      bool
		labels      []any
	}{
		{name: "closed without labels", state: "CLOSED"},
		{name: "merged", state: "MERGED", filter: true, labels: []any{}},
		{name: "ignored", state: "OPEN", filter: true, labels: []any{map[string]string{"name": githubLabelIgnore}}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			const repo = "demo/project"
			ctx := t.Context()
			now := time.Now().UTC().Truncate(time.Second)
			repository := githubRepository{Repository: repo}
			config := githubConfig{
				AccountID: "1", LabelFilterEnabled: scenario.filter, DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"),
				Repositories: []githubRepository{repository},
			}
			store, closeStore, err := openGitHubStore(ctx, config)
			require.NoError(t, err)
			t.Cleanup(closeStore)
			pull := githubPullRecord{Number: 42, UpdatedAt: now.Add(-time.Minute)}
			pull.ID, pull.State = 555, "open"
			require.NoError(t, triggerdb.Transaction(store.db, func(tx *sql.Tx) error {
				return store.trackGitHubPull(ctx, tx, repo, pull, now.Add(-time.Hour))
			}))
			var requests atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				requests.Add(1)
				query, _ := githubDiscussionQuery(t, request)
				if !strings.Contains(query, "pullRequest(number:") || !strings.Contains(query, "updatedAt") {
					t.Errorf("rejected PR triggered another read: %s", query)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				fields := githubDiscussionPullFixture(now)
				fields["state"] = scenario.state
				if scenario.filter {
					fields["labels"] = githubDiscussionPage(scenario.labels, "")
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": githubDiscussionSubject("pullRequest", fields)})
			}))
			t.Cleanup(upstream.Close)
			trigger := githubTrigger{
				config: config, store: store, api: newGitHubAPI(upstream.URL, "fixture", time.Second),
				interval: time.Minute, log: json.NewEncoder(io.Discard),
			}
			notice := githubNotice{ID: "7", Number: 42, Pull: true, Reason: "review_requested", UpdatedAt: now}
			scope := saveGitHubDiscussionTestNotice(t, ctx, store, repo, notice)
			require.NoError(t, trigger.pollReadbacks(ctx, "discussion", githubNoticePrefix))
			require.NoError(t, trigger.pollReadbacks(ctx, "ci", githubTrackedPrefix))
			require.EqualValues(t, 1, requests.Load())
			for _, key := range []string{scope, "tracked/42"} {
				stream, err := store.stream(repo, key)
				require.NoError(t, err)
				require.False(t, stream.Active, key)
			}
			require.Zero(t, policyPendingCount(t, store, repo, ""))
		})
	}
}
