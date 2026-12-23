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

func TestGitHubLegacyNotificationDeliversDistinctReopens(t *testing.T) {
	repo := githubRepository{Repository: "demo/project"}
	ctx := t.Context()
	started := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
	var step atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		query, _ := githubDiscussionQuery(t, request)
		current := step.Load()
		fields := githubDiscussionIssueFixture(started)
		fields["updatedAt"] = started.Add(time.Duration(current) * time.Second)
		if current%2 != 0 {
			fields["state"] = "CLOSED"
		}
		if strings.Contains(query, "comments(") {
			if current%2 != 0 {
				t.Error("closed Issue read discussion")
			}
			fields = map[string]any{"comments": githubDiscussionPage([]any{}, "")}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": githubDiscussionSubject("issue", fields)})
	}))
	t.Cleanup(upstream.Close)
	trigger := newGitHubDiscussionTestTrigger(t, upstream, repo)
	coreServer, recorder := newPolicyCoreServer(t)
	t.Cleanup(coreServer.Close)
	core, err := coreclient.New(coreServer.URL, time.Second, strings.Repeat("x", 32), githubSource, trigger.config.AccountID)
	require.NoError(t, err)
	trigger.core = core

	for index, observation := range []string{"opened", "", "reopened", "", "reopened"} {
		step.Store(int32(index))
		notice := githubNotice{ID: "7", Number: 42, UpdatedAt: started.Add(time.Duration(index) * time.Second)}
		scope := saveGitHubDiscussionTestNotice(t, ctx, trigger.store, repo.Repository, notice)
		require.NoError(t, trigger.readBack(ctx, repo, scope))
		stream, err := trigger.store.stream(repo.Repository, scope)
		require.NoError(t, err)
		require.False(t, stream.Active, "notification version should be consumed")
		delivery, err := trigger.store.delivery(repo.Repository)
		require.NoError(t, err)
		if observation == "" {
			require.Zero(t, delivery.Backlog, "closed Issue should not queue a Message")
			continue
		}
		require.Equal(t, 1, delivery.Backlog)
		item, err := trigger.store.pendingHead(repo.Repository)
		require.NoError(t, err)
		var submission coreclient.TriggerSubmission
		require.NoError(t, json.Unmarshal(item.payload, &submission))
		var meta struct{ Observation string }
		require.NoError(t, json.Unmarshal(submission.Message.Meta, &meta))
		require.Equal(t, observation, meta.Observation)
		require.NoError(t, trigger.deliver(ctx, repo.Repository, delivery))
	}
	ids := recorder.submitted()
	require.Len(t, ids, 3)
	require.NotEqual(t, ids[1], ids[2], "each reopen needs its own SourceMessageID")
}

func TestGitHubMigratedPendingIssueRetriesWithoutNotification(t *testing.T) {
	const repo = "demo/project"
	ctx := t.Context()
	config := githubConfig{
		AccountID: "1", DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"),
		Repositories: []githubRepository{{Repository: repo}},
	}
	store, closeStore, err := openGitHubStore(ctx, config)
	require.NoError(t, err)
	insertLegacyPending(t, store, repo, "first", "issues", 42)
	insertLegacyPending(t, store, repo, "second", "issues", 42)
	insertLegacyPending(t, store, repo, "blocked", "issues", 43)
	insertLegacyPending(t, store, repo, "temporary-failure", "issues", 44)
	closeStore()

	config.LabelFilterEnabled = true
	store, closeStore, err = openGitHubStore(ctx, config)
	require.NoError(t, err)
	t.Cleanup(func() {
		if closeStore != nil {
			closeStore()
		}
	})
	var unavailable atomic.Bool
	unavailable.Store(true)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method == http.MethodGet && request.URL.Path == "/notifications" {
			_, _ = io.WriteString(w, `[]`)
			return
		}
		query, variables := githubDiscussionQuery(t, request)
		number, _ := variables["number"].(float64)
		if !strings.Contains(query, "issue(number:") || number < 42 || number > 44 {
			t.Errorf("unexpected GitHub read without a notification: %s %v", query, variables)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if number == 44 && unavailable.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		labels := []any{map[string]string{"name": githubLabelFollowUp}}
		if number == 43 {
			labels = append(labels, map[string]string{"name": githubLabelIgnore})
		}
		fields := map[string]any{
			"state": "OPEN", "labels": githubDiscussionPage(labels, ""),
		}
		switch {
		case strings.Contains(query, "comments("):
			if number == 43 {
				t.Error("blocked Issue read discussion")
			}
			comment := githubDiscussionInlineFixture(501, time.Now().UTC().Add(-time.Hour))
			comment["url"] = githubObjectURL(repo, "issues", int(number)) + "#issuecomment-501"
			fields = map[string]any{"comments": githubDiscussionPage([]any{comment}, "")}
		case strings.Contains(query, "updatedAt"):
			fields = githubDiscussionIssueFixture(time.Now().UTC().Add(-time.Hour))
			fields["number"], fields["labels"] = number, githubDiscussionPage(labels, "")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": githubDiscussionSubject("issue", fields)})
	}))
	t.Cleanup(upstream.Close)
	coreServer, recorder := newPolicyCoreServer(t)
	t.Cleanup(coreServer.Close)
	core, err := coreclient.New(coreServer.URL, time.Second, strings.Repeat("x", 32), githubSource, "1")
	require.NoError(t, err)
	trigger := githubTrigger{
		config: config, store: store, core: core, api: newGitHubAPI(upstream.URL, "fixture", time.Second),
		interval: time.Second, log: json.NewEncoder(io.Discard), outboxNext: time.Now().Add(time.Hour),
	}
	require.NoError(t, trigger.round(ctx))
	require.Equal(t, []string{"first", "second"}, recorder.submitted(), "verified legacy items retain their original delivery identities and order")
	require.Equal(t, 1, policyPendingCount(t, store, repo, "github_ignore"))
	require.Equal(t, 1, policyPendingCount(t, store, repo, ""), "failed label reads retain pending work")
	allowed, err := store.loadGitHubObject(repo, githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: 42})
	require.NoError(t, err)
	require.False(t, allowed.Policy.BaselineNeeded)
	require.Contains(t, allowed.Items, "issue_comment/501", "pending recovery records its baseline without a new Message")
	require.False(t, allowed.Stream.Active, "pending recovery must not create a periodic readback")

	closeStore()
	store, closeStore, err = openGitHubStore(ctx, config)
	require.NoError(t, err)
	trigger.store = store
	unavailable.Store(false)
	_, err = store.db.ExecContext(ctx, `UPDATE github_streams SET next_attempt_at = 0
		WHERE account_id = '1' AND repository = ? AND scope = 'object/issue/44'`, repo)
	require.NoError(t, err)
	require.NoError(t, trigger.round(ctx))
	require.Equal(t, []string{"first", "second", "temporary-failure"}, recorder.submitted())
	require.Zero(t, policyPendingCount(t, store, repo, ""))
}
