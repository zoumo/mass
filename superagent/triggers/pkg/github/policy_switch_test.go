package github

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/triggers/internal/coreclient"
)

func TestGitHubLabelFilterSwitchTransitions(t *testing.T) {
	const repo = "demo/project"
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "github.sqlite")
	off := githubConfig{
		AccountID: "1", DatabasePath: path,
		Repositories: []githubRepository{{Repository: repo}},
	}
	on := off
	on.LabelFilterEnabled = true

	store, closeStore, err := openGitHubStore(ctx, off)
	require.NoError(t, err)
	now := time.Now().UTC().Truncate(time.Second)
	_, err = store.db.ExecContext(ctx, `INSERT INTO github_streams
		(account_id, repository, scope, kind, active, enabled_at)
		VALUES ('1', ?, 'notification/7', 'discussion', 1, ?)`, repo, githubTimeValue(now.Add(-2*time.Hour)))
	require.NoError(t, err)
	_, err = store.db.ExecContext(ctx, `INSERT INTO github_snapshots
		(account_id, repository, scope, object_key, version, updated_at, data)
		VALUES ('1', ?, 'notification/7', ?, 0, ?, ?)`,
		repo, githubNoticeKey, githubTimeValue(now.Add(-time.Hour)),
		[]byte(`{"id":"7","updatedAt":"2026-12-20T00:00:00Z","number":42}`))
	require.NoError(t, err)
	_, err = store.db.ExecContext(ctx, `INSERT INTO github_snapshots
		(account_id, repository, scope, object_key, version, updated_at, data)
		VALUES ('1', ?, 'notification/7', ?, 0, ?, ?)`,
		repo, githubObjectKey, githubTimeValue(now.Add(-time.Hour)),
		[]byte(`{"id":4242,"state":"open","contentSHA":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}`))
	require.NoError(t, err)
	insertLegacyPending(t, store, repo, "legacy-42", "issues", 42)
	insertLegacyPending(t, store, repo, "legacy-99", "issues", 99)
	tablesBefore := policySQLiteTables(t, store.db)
	closeStore()

	store, closeStore, err = openGitHubStore(ctx, off)
	require.NoError(t, err)
	require.False(t, policyMarkerPresent(t, store))
	require.Zero(t, countObjectStreams(t, store))
	require.Equal(t, 2, policyPendingCount(t, store, repo, ""))
	closeStore()

	store, closeStore, err = openGitHubStore(ctx, on)
	require.NoError(t, err)
	marker, markerVersion := readPolicyMarker(t, store)
	require.True(t, marker.Legacy)
	require.Equal(t, githubPolicySwitchEnabled, marker.Mode)
	require.NotZero(t, markerVersion)

	object42 := githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: 42}
	object99 := githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: 99}
	state42, err := store.loadGitHubObject(repo, object42)
	require.NoError(t, err)
	require.True(t, state42.PolicyPresent)
	require.True(t, state42.Policy.Legacy)
	require.True(t, state42.Policy.Admitted)
	require.True(t, state42.Policy.EverFollowed)
	require.False(t, state42.Policy.BaselineNeeded)
	state99, err := store.loadGitHubObject(repo, object99)
	require.NoError(t, err)
	require.True(t, state99.Policy.BaselineNeeded)
	scan, err := store.stream(repo, githubIssueScanScope)
	require.NoError(t, err)
	require.True(t, scan.Active)
	require.Zero(t, scan.NextAttemptAt)
	require.Equal(t, 2, policyPendingCount(t, store, repo, ""))

	policy := state42.Policy
	policy.State = githubPolicyFollow
	policy.Reason = ""
	policy.CheckedAt = now
	watch := state42.Stream
	watch.Active = true
	err = store.commitGitHubObject(githubObjectCommit{
		Repository: githubRepository{Repository: repo}, Object: object42,
		ExpectedPolicy: state42.Policy.Revision, Policy: policy, Watch: &watch,
		EnabledAt: now.Add(-time.Hour),
	})
	require.NoError(t, err)
	followed, err := store.loadGitHubObject(repo, object42)
	require.NoError(t, err)
	require.Equal(t, githubPolicyFollow, followed.Policy.State)
	followedRevision := followed.Policy.Revision
	closeStore()

	store, closeStore, err = openGitHubStore(ctx, on)
	require.NoError(t, err)
	reopened, err := store.loadGitHubObject(repo, object42)
	require.NoError(t, err)
	require.Equal(t, githubPolicyFollow, reopened.Policy.State)
	require.Equal(t, followedRevision, reopened.Policy.Revision)
	_, reopenedMarkerVersion := readPolicyMarker(t, store)
	require.Equal(t, markerVersion, reopenedMarkerVersion)
	status, err := store.readStatus(ctx)
	require.NoError(t, err)
	require.Equal(t, githubPolicyFollow, status.Repositories[repo].Objects["issue/42"].State)
	closeStore()

	store, closeStore, err = openGitHubStore(ctx, off)
	require.NoError(t, err)
	marker, _ = readPolicyMarker(t, store)
	require.Equal(t, githubPolicySwitchDisabled, marker.Mode)
	dormant, err := store.loadGitHubObject(repo, object42)
	require.NoError(t, err)
	require.Equal(t, githubPolicyFollow, dormant.Policy.State)
	require.Equal(t, followedRevision, dormant.Policy.Revision)
	status, err = store.readStatus(ctx)
	require.NoError(t, err)
	require.Empty(t, status.Repositories[repo].Objects)
	closeStore()

	store, closeStore, err = openGitHubStore(ctx, on)
	require.NoError(t, err)
	defer closeStore()
	reenabled, err := store.loadGitHubObject(repo, object42)
	require.NoError(t, err)
	require.Equal(t, githubPolicyUnverified, reenabled.Policy.State)
	require.Equal(t, githubReasonLegacyRecheck, reenabled.Policy.Reason)
	require.Nil(t, reenabled.Policy.Labels)
	require.Nil(t, reenabled.Policy.Recovery)
	require.True(t, reenabled.Policy.Suspended)
	require.Equal(t, followedRevision+1, reenabled.Policy.Revision)
	require.True(t, reenabled.Stream.Active)
	require.Zero(t, reenabled.Stream.NextAttemptAt)
	scan, err = store.stream(repo, githubIssueScanScope)
	require.NoError(t, err)
	require.True(t, scan.Active)
	require.Zero(t, scan.NextAttemptAt)
	require.Equal(t, tablesBefore, policySQLiteTables(t, store.db))
}

func TestGitHubLabelFilterDisabledUsesLegacyBehavior(t *testing.T) {
	const repo = "demo/project"
	ctx := t.Context()
	config := githubConfig{
		AccountID: "1", DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"),
		Repositories: []githubRepository{{Repository: repo}},
	}
	store, closeStore, err := openGitHubStore(ctx, config)
	require.NoError(t, err)
	t.Cleanup(closeStore)
	insertLegacyPending(t, store, repo, "legacy-issue", "issues", 42)
	insertLegacyPending(t, store, repo, "legacy-pr", "pull", 43)

	coreServer, recorder := newPolicyCoreServer(t)
	t.Cleanup(coreServer.Close)
	core, err := coreclient.New(coreServer.URL, time.Second, strings.Repeat("x", 32), githubSource, "1")
	require.NoError(t, err)
	var unexpected atomic.Int32
	githubServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/notifications" {
			_, _ = io.WriteString(w, `[]`)
			return
		}
		unexpected.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(githubServer.Close)

	trigger := githubTrigger{
		config: config, store: store, core: core, api: newGitHubAPI(githubServer.URL, "fixture", time.Second),
		interval: time.Minute, log: json.NewEncoder(io.Discard), outboxNext: time.Now().Add(time.Hour),
	}
	delivery, err := store.delivery(repo)
	require.NoError(t, err)
	require.NoError(t, trigger.deliver(ctx, repo, delivery))
	require.ElementsMatch(t, []string{"legacy-issue", "legacy-pr"}, recorder.submitted())
	require.NoError(t, trigger.round(ctx))
	require.Zero(t, unexpected.Load(), "label filter off path made a GitHub label or scan request")
	require.Zero(t, countObjectStreams(t, store))
}

func TestGitHubLabelFilterDisableRestoresLegacyDelivery(t *testing.T) {
	const repo = "demo/project"
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "github.sqlite")
	on := githubConfig{
		AccountID: "1", LabelFilterEnabled: true, DatabasePath: path,
		Repositories: []githubRepository{{Repository: repo}},
	}
	off := on
	off.LabelFilterEnabled = false
	store, closeStore, err := openGitHubStore(ctx, on)
	require.NoError(t, err)
	blocked := githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: 42}
	unverified := githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: 43}
	watch := githubStreamState{Active: true}
	err = store.commitGitHubObject(githubObjectCommit{
		Repository: githubRepository{Repository: repo}, Object: blocked,
		Policy: githubPolicyRecord{
			Kind: blocked.Kind, Number: blocked.Number, State: githubPolicyBlocked,
			Reason: githubReasonIgnore, Labels: []string{githubLabelIgnore}, Admitted: true, EverFollowed: true,
		},
		Watch: &watch, EnabledAt: time.Now().UTC().Add(-time.Hour),
	})
	require.NoError(t, err)
	err = store.commitGitHubObject(githubObjectCommit{
		Repository: githubRepository{Repository: repo}, Object: unverified,
		Policy: githubPolicyRecord{
			Kind: unverified.Kind, Number: unverified.Number, State: githubPolicyUnverified,
			Reason: githubReasonLabelReadFailed,
		},
		Watch: &watch, EnabledAt: time.Now().UTC().Add(-time.Hour),
	})
	require.NoError(t, err)
	insertLegacyPending(t, store, repo, "settled-42", "issues", 42)
	_, err = store.db.ExecContext(ctx, `UPDATE github_pending SET rejection_code = 'github_ignore'
		WHERE account_id = '1' AND repository = ? AND message_id = 'settled-42'`, repo)
	require.NoError(t, err)
	insertLegacyPending(t, store, repo, "unverified-43", "issues", 43)
	closeStore()

	store, closeStore, err = openGitHubStore(ctx, off)
	require.NoError(t, err)
	t.Cleanup(closeStore)
	insertLegacyPending(t, store, repo, "new-42", "issues", 42)
	coreServer, recorder := newPolicyCoreServer(t)
	t.Cleanup(coreServer.Close)
	core, err := coreclient.New(coreServer.URL, time.Second, strings.Repeat("x", 32), githubSource, "1")
	require.NoError(t, err)
	trigger := githubTrigger{config: off, store: store, core: core, log: json.NewEncoder(io.Discard)}
	delivery, err := store.delivery(repo)
	require.NoError(t, err)
	require.Equal(t, 2, delivery.Backlog)
	require.NoError(t, trigger.deliver(ctx, repo, delivery))
	require.ElementsMatch(t, []string{"unverified-43", "new-42"}, recorder.submitted())
	require.Equal(t, 1, policyPendingCount(t, store, repo, "github_ignore"))
	dormant, err := store.loadGitHubObject(repo, blocked)
	require.NoError(t, err)
	require.Equal(t, githubPolicyBlocked, dormant.Policy.State)
}

func TestGitHubLabelFilterDisableInheritsObjectDiscussionProgress(t *testing.T) {
	const repo = "demo/project"
	for _, tc := range []struct {
		name         string
		noticeBefore bool
	}{
		{name: "existing notification stream", noticeBefore: true},
		{name: "new notification stream after disable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "github.sqlite")
			repository := githubRepository{Repository: repo, ReplyEnabled: new(true)}
			on := githubConfig{
				AccountID: "1", LabelFilterEnabled: true, DatabasePath: path,
				Repositories: []githubRepository{repository},
			}
			off := on
			off.LabelFilterEnabled = false
			now := time.Now().UTC().Truncate(time.Second)
			issue := &policyIssueState{
				labels: []string{githubLabelFollowUp}, state: "OPEN", updated: now.Add(-time.Hour),
			}
			server := newPolicyIssueServer(t, issue)
			store, closeStore, err := openGitHubStore(ctx, on)
			require.NoError(t, err)
			object := githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: 42}
			watch := githubStreamState{Active: true}
			err = store.commitGitHubObject(githubObjectCommit{
				Repository: repository, Object: object,
				Policy: githubPolicyRecord{
					Kind: object.Kind, Number: object.Number, State: githubPolicyFollow,
					Admitted: true, EverFollowed: true, Labels: []string{githubLabelFollowUp},
				},
				Watch: &watch, EnabledAt: now.Add(-90 * time.Minute),
			})
			require.NoError(t, err)
			trigger := githubTrigger{
				config: on, store: store, api: newGitHubAPI(server.URL, "fixture", time.Second),
				interval: time.Minute, log: json.NewEncoder(io.Discard),
			}
			require.NoError(t, trigger.readBackObject(ctx, repository, object.scope(), githubStreamState{}))
			require.Zero(t, policyPendingCount(t, store, repo, ""))
			notice := githubNotice{ID: "7", Number: 42, UpdatedAt: now.Add(-10 * time.Minute)}
			if tc.noticeBefore {
				saveGitHubDiscussionTestNotice(t, ctx, store, repo, notice)
			}
			issue.addComment("comment C", now)
			require.NoError(t, trigger.readBackObject(ctx, repository, object.scope(), githubStreamState{}))
			require.Equal(t, 1, policyPendingCount(t, store, repo, ""))
			closeStore()

			store, closeStore, err = openGitHubStore(ctx, off)
			require.NoError(t, err)
			t.Cleanup(closeStore)
			if !tc.noticeBefore {
				notice.UpdatedAt = now
				saveGitHubDiscussionTestNotice(t, ctx, store, repo, notice)
			}
			inherited, err := store.scopeItem(repo, githubNoticePrefix+notice.ID, "issue_comment/701")
			require.NoError(t, err)
			require.NotEmpty(t, inherited.Data)
			trigger = githubTrigger{
				config: off, store: store, api: newGitHubAPI(server.URL, "fixture", time.Second),
				interval: time.Minute, log: json.NewEncoder(io.Discard),
			}
			require.NoError(t, trigger.readBack(ctx, repository, githubNoticePrefix+notice.ID))
			require.Equal(t, 1, policyPendingCount(t, store, repo, ""))
		})
	}
}

func TestGitHubLabelFilterRechecksPendingBeforeDelivery(t *testing.T) {
	const repo = "demo/project"
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	githubServer := newPolicyIssueSetServer(t, map[int]*policyIssueState{
		100: {labels: []string{githubLabelFollowUp}, state: "OPEN", updated: now.Add(-time.Hour)},
		101: {labels: []string{githubLabelFollowUp, githubLabelIgnore}, state: "OPEN", updated: now.Add(-time.Hour)},
	})
	config := githubConfig{
		AccountID: "1", LabelFilterEnabled: true, DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"),
		Repositories: []githubRepository{{Repository: repo}},
	}
	store, closeStore, err := openGitHubStore(ctx, config)
	require.NoError(t, err)
	t.Cleanup(closeStore)
	insertLegacyPending(t, store, repo, "allowed-100", "issues", 100)
	insertLegacyPending(t, store, repo, "blocked-101", "issues", 101)
	coreServer, recorder := newPolicyCoreServer(t)
	t.Cleanup(coreServer.Close)
	core, err := coreclient.New(coreServer.URL, time.Second, strings.Repeat("x", 32), githubSource, "1")
	require.NoError(t, err)
	trigger := githubTrigger{
		config: config, store: store, core: core,
		api: newGitHubAPI(githubServer.URL, "fixture", time.Second), interval: time.Minute, log: json.NewEncoder(io.Discard),
	}
	delivery, err := store.delivery(repo)
	require.NoError(t, err)
	require.NoError(t, trigger.deliver(ctx, repo, delivery))
	require.Equal(t, []string{"allowed-100"}, recorder.submitted())
	require.Equal(t, 1, policyPendingCount(t, store, repo, "github_ignore"))
	allowed, err := store.loadGitHubObject(repo, githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: 100})
	require.NoError(t, err)
	require.Equal(t, githubPolicyFollow, allowed.Policy.State)
	require.True(t, allowed.Policy.Admitted)
	blocked, err := store.loadGitHubObject(repo, githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: 101})
	require.NoError(t, err)
	require.Equal(t, githubPolicyBlocked, blocked.Policy.State)
	require.Equal(t, githubReasonIgnore, blocked.Policy.Reason)
}

func TestGitHubLabelFilterMigrationContinuesAllowedPullPending(t *testing.T) {
	const repo = "demo/project"
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "github.sqlite")
	off := githubConfig{
		AccountID: "1", DatabasePath: path,
		Repositories: []githubRepository{{Repository: repo}},
	}
	on := off
	on.LabelFilterEnabled = true

	store, closeStore, err := openGitHubStore(ctx, off)
	require.NoError(t, err)
	insertLegacyPending(t, store, repo, "legacy-pr", "pull", 42)
	closeStore()

	now := time.Now().UTC().Truncate(time.Second)
	server := newPolicyPullServer(t, repo, now.Add(-time.Hour))
	coreServer, recorder := newPolicyCoreServer(t)
	t.Cleanup(coreServer.Close)
	core, err := coreclient.New(coreServer.URL, time.Second, strings.Repeat("x", 32), githubSource, "1")
	require.NoError(t, err)

	store, closeStore, err = openGitHubStore(ctx, on)
	require.NoError(t, err)
	t.Cleanup(closeStore)
	trigger := githubTrigger{
		config: on, store: store, core: core,
		api: newGitHubAPI(server.URL, "fixture", time.Second), interval: time.Minute, log: json.NewEncoder(io.Discard),
	}
	delivery, err := store.delivery(repo)
	require.NoError(t, err)
	require.NoError(t, trigger.deliver(ctx, repo, delivery))
	require.Equal(t, []string{"legacy-pr"}, recorder.submitted())
}

func TestGitHubLabelFilterMigrationContinuesLegacyPullCommentPending(t *testing.T) {
	const repo = "demo/project"
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "github.sqlite")
	off := githubConfig{
		AccountID: "1", DatabasePath: path,
		Repositories: []githubRepository{{Repository: repo}},
	}
	on := off
	on.LabelFilterEnabled = true

	store, closeStore, err := openGitHubStore(ctx, off)
	require.NoError(t, err)
	payload := policyQueuedPayload(t, "legacy-pull-comment", githubObjectURL(repo, "pull", 42),
		map[string]any{"objectType": "issue_comment", "number": 42},
		&githubReplyTarget{
			Version: 1, Kind: "discussion_comment", Repository: repo,
			SubjectType: "pull_request", Number: 42, SubjectID: "7042",
		})
	_, err = store.db.ExecContext(ctx, `INSERT INTO github_pending (account_id, repository, message_id, payload)
		VALUES ('1', ?, ?, ?)`, repo, "legacy-pull-comment", payload)
	require.NoError(t, err)
	closeStore()

	now := time.Now().UTC().Truncate(time.Second)
	server := newPolicyPullServer(t, repo, now.Add(-time.Hour))
	coreServer, recorder := newPolicyCoreServer(t)
	t.Cleanup(coreServer.Close)
	core, err := coreclient.New(coreServer.URL, time.Second, strings.Repeat("x", 32), githubSource, "1")
	require.NoError(t, err)

	store, closeStore, err = openGitHubStore(ctx, on)
	require.NoError(t, err)
	t.Cleanup(closeStore)
	trigger := githubTrigger{
		config: on, store: store, core: core,
		api: newGitHubAPI(server.URL, "fixture", time.Second), interval: time.Minute,
		log: json.NewEncoder(io.Discard),
	}
	delivery, err := store.delivery(repo)
	require.NoError(t, err)
	require.NoError(t, trigger.deliver(ctx, repo, delivery))
	require.Equal(t, []string{"legacy-pull-comment"}, recorder.submitted())
	require.Zero(t, policyPendingCount(t, store, repo, ""))
}

func TestGitHubLabelFilterReenableKeepsAllowedPending(t *testing.T) {
	const repo = "demo/project"
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "github.sqlite")
	now := time.Now().UTC().Truncate(time.Second)
	issues := map[int]*policyIssueState{
		42: {labels: []string{githubLabelFollowUp}, state: "OPEN", updated: now.Add(-time.Hour)},
		43: {labels: []string{githubLabelFollowUp}, state: "OPEN", updated: now.Add(-time.Hour)},
	}
	server := newPolicyIssueSetServer(t, issues)
	on := githubConfig{
		AccountID: "1", LabelFilterEnabled: true, DatabasePath: path,
		Repositories: []githubRepository{{Repository: repo}},
	}
	off := on
	off.LabelFilterEnabled = false

	store, closeStore, err := openGitHubStore(ctx, on)
	require.NoError(t, err)
	allowed := githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: 42}
	blocked := githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: 43}
	watch := githubStreamState{Active: true}
	for _, object := range []githubObjectID{allowed, blocked} {
		err = store.commitGitHubObject(githubObjectCommit{
			Repository: githubRepository{Repository: repo}, Object: object,
			Policy: githubPolicyRecord{
				Kind: object.Kind, Number: object.Number, State: githubPolicyFollow,
				Admitted: true, EverFollowed: true, Labels: []string{githubLabelFollowUp},
			},
			Watch: &watch, EnabledAt: now.Add(-2 * time.Hour),
		})
		require.NoError(t, err)
	}
	closeStore()

	store, closeStore, err = openGitHubStore(ctx, off)
	require.NoError(t, err)
	insertLegacyPending(t, store, repo, "allowed-while-disabled", "issues", 42)
	insertLegacyPending(t, store, repo, "blocked-while-disabled", "issues", 43)
	closeStore()

	issues[43].set([]string{githubLabelFollowUp, githubLabelIgnore}, "OPEN", false)
	store, closeStore, err = openGitHubStore(ctx, on)
	require.NoError(t, err)
	t.Cleanup(closeStore)
	coreServer, recorder := newPolicyCoreServer(t)
	t.Cleanup(coreServer.Close)
	core, err := coreclient.New(coreServer.URL, time.Second, strings.Repeat("x", 32), githubSource, "1")
	require.NoError(t, err)
	trigger := githubTrigger{
		config: on, store: store, core: core,
		api: newGitHubAPI(server.URL, "fixture", time.Second), interval: time.Minute,
		log: json.NewEncoder(io.Discard),
	}
	delivery, err := store.delivery(repo)
	require.NoError(t, err)
	require.NoError(t, trigger.deliver(ctx, repo, delivery))
	require.Empty(t, recorder.submitted())
	require.Equal(t, 1, policyPendingCount(t, store, repo, ""))
	require.Equal(t, 1, policyPendingCount(t, store, repo, "github_ignore"))
	recovering, err := store.loadGitHubObject(repo, allowed)
	require.NoError(t, err)
	require.Equal(t, githubPolicyRecovering, recovering.Policy.State)
	rejected, err := store.loadGitHubObject(repo, blocked)
	require.NoError(t, err)
	require.Equal(t, githubPolicyBlocked, rejected.Policy.State)

	require.NoError(t, trigger.readBackObject(ctx, githubRepository{Repository: repo}, allowed.scope(), githubStreamState{}))
	recovered, err := store.loadGitHubObject(repo, allowed)
	require.NoError(t, err)
	require.Equal(t, githubPolicyFollow, recovered.Policy.State)
	delivery, err = store.delivery(repo)
	require.NoError(t, err)
	require.NoError(t, trigger.deliver(ctx, repo, delivery))
	require.Equal(t, []string{"allowed-while-disabled"}, recorder.submitted())
	require.Zero(t, policyPendingCount(t, store, repo, ""))
	require.Equal(t, 1, policyPendingCount(t, store, repo, "github_ignore"))
}

func TestGitHubLabelFilterUnknownReceiptDoesNotReplayAfterRecovery(t *testing.T) {
	const repo = "demo/project"
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	issue := &policyIssueState{labels: []string{githubLabelFollowUp}, state: "OPEN", updated: now.Add(-time.Hour)}
	githubServer := newPolicyIssueServer(t, issue)
	config := githubConfig{
		AccountID: "1", LabelFilterEnabled: true, DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"),
		Repositories: []githubRepository{{Repository: repo}},
	}
	store, closeStore, err := openGitHubStore(ctx, config)
	require.NoError(t, err)
	t.Cleanup(closeStore)
	object := githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: 42}
	watch := githubStreamState{Active: true}
	err = store.commitGitHubObject(githubObjectCommit{
		Repository: githubRepository{Repository: repo}, Object: object,
		Policy: githubPolicyRecord{
			Kind: object.Kind, Number: object.Number, State: githubPolicyFollow,
			Admitted: true, EverFollowed: true, Labels: []string{githubLabelFollowUp},
		},
		Watch: &watch, EnabledAt: now.Add(-2 * time.Hour),
	})
	require.NoError(t, err)
	insertLegacyPending(t, store, repo, "unknown-42", "issues", 42)
	var coreRequests atomic.Int32
	coreServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		coreRequests.Add(1)
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(coreServer.Close)
	core, err := coreclient.New(coreServer.URL, time.Second, strings.Repeat("x", 32), githubSource, "1")
	require.NoError(t, err)
	trigger := githubTrigger{
		config: config, store: store, core: core,
		api: newGitHubAPI(githubServer.URL, "fixture", time.Second), interval: time.Minute, log: json.NewEncoder(io.Discard),
	}
	delivery, err := store.delivery(repo)
	require.NoError(t, err)
	require.NoError(t, trigger.deliver(ctx, repo, delivery))
	require.EqualValues(t, 1, coreRequests.Load())
	require.Equal(t, 1, policyPendingCount(t, store, repo, ""))
	unknown, err := store.loadGitHubObject(repo, object)
	require.NoError(t, err)
	require.Equal(t, "unknown", unknown.Policy.InFlight)
	require.Equal(t, "core_receipt_unknown", unknown.Policy.LastError)

	issue.set([]string{githubLabelFollowUp, githubLabelIgnore}, "OPEN", false)
	delivery, err = store.delivery(repo)
	require.NoError(t, err)
	require.NoError(t, trigger.deliver(ctx, repo, delivery))
	require.EqualValues(t, 1, coreRequests.Load())
	require.Equal(t, 1, policyPendingCount(t, store, repo, "github_ignore"))

	issue.set([]string{githubLabelFollowUp}, "OPEN", false)
	require.NoError(t, trigger.readBackObject(ctx, githubRepository{Repository: repo}, object.scope(), githubStreamState{}))
	recovered, err := store.loadGitHubObject(repo, object)
	require.NoError(t, err)
	require.Equal(t, githubPolicyFollow, recovered.Policy.State)
	require.NotNil(t, recovered.Policy.Recovery)
	require.False(t, recovered.Policy.Recovery.CompletedAt.IsZero())
	require.Equal(t, 1, policyPendingCount(t, store, repo, "github_ignore"))
	delivery, err = store.delivery(repo)
	require.NoError(t, err)
	require.NoError(t, trigger.deliver(ctx, repo, delivery))
	require.EqualValues(t, 1, coreRequests.Load(), "recovery replayed an unknown delivery receipt")
}

func TestGitHubIssueScanAdmitsEachFollowUpIssueOnce(t *testing.T) {
	const repo = "demo/project"
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	issues := make(map[int]*policyIssueState, 10)
	for number := 1; number <= 10; number++ {
		labels := []string{"mass-agent/needs-triage"}
		if number == 2 || number == 7 {
			labels = append(labels, githubLabelFollowUp)
		}
		issues[number] = &policyIssueState{labels: labels, state: "OPEN", updated: now.Add(-time.Hour)}
	}
	githubServer := newPolicyIssueSetServer(t, issues)
	config := githubConfig{
		AccountID: "1", LabelFilterEnabled: true, DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"),
		Repositories: []githubRepository{{Repository: repo}},
	}
	store, closeStore, err := openGitHubStore(ctx, config)
	require.NoError(t, err)
	t.Cleanup(closeStore)
	trigger := githubTrigger{
		config: config, store: store, api: newGitHubAPI(githubServer.URL, "fixture", time.Second),
		interval: time.Minute, log: json.NewEncoder(io.Discard),
	}
	require.NoError(t, trigger.pollIssueScans(ctx))
	for number := 1; number <= 10; number++ {
		state, err := store.loadGitHubObject(repo, githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: number})
		require.NoError(t, err)
		require.Equal(t, number == 2 || number == 7, state.Exists, "issue %d", number)
	}
	for _, number := range []int{2, 7} {
		object := githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: number}
		require.NoError(t, trigger.readBackObject(ctx, githubRepository{Repository: repo}, object.scope(), githubStreamState{}))
	}
	require.Equal(t, 2, policyPendingCount(t, store, repo, ""))
	_, err = store.db.ExecContext(ctx, `UPDATE github_streams SET next_attempt_at = 0
		WHERE account_id = '1' AND repository = ? AND scope = ?`, repo, githubIssueScanScope)
	require.NoError(t, err)
	require.NoError(t, trigger.pollIssueScans(ctx))
	for _, number := range []int{2, 7} {
		object := githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: number}
		require.NoError(t, trigger.readBackObject(ctx, githubRepository{Repository: repo}, object.scope(), githubStreamState{}))
	}
	require.Equal(t, 2, policyPendingCount(t, store, repo, ""), "repeated scans replayed admission")
}

func TestGitHubNotificationReadbackFilteredFallbackAndRecovery(t *testing.T) {
	const repo = "demo/project"
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	base := now.Add(-10 * time.Minute)
	issue := &policyIssueState{
		labels: []string{githubLabelFollowUp}, state: "OPEN", updated: base.Add(-2 * time.Hour),
	}
	issue.addComment("historical comment", base.Add(-2*time.Hour))
	issue.addComment("second historical comment", base.Add(-90*time.Minute))
	server := newPolicyIssueServer(t, issue)
	config := githubConfig{
		AccountID: "1", LabelFilterEnabled: true, DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"),
		Repositories: []githubRepository{{Repository: repo}},
	}
	store, closeStore, err := openGitHubStore(ctx, config)
	require.NoError(t, err)
	t.Cleanup(closeStore)
	trigger := githubTrigger{
		config: config, store: store, api: newGitHubAPI(server.URL, "fixture", time.Second),
		interval: time.Minute, log: json.NewEncoder(io.Discard),
	}
	readNotice := func(notice githubNotice) error {
		scope := saveGitHubDiscussionTestNotice(t, ctx, store, repo, notice)
		return trigger.readBack(ctx, githubRepository{Repository: repo}, scope)
	}

	require.NoError(t, readNotice(githubNotice{ID: "7", Number: 42, UpdatedAt: base}))
	require.Equal(t, 1, policyPendingCount(t, store, repo, ""))
	admission := policyFirstPending(t, store, repo, "")
	require.Equal(t, "opened", policySubmissionMeta(t, admission)["observation"])
	require.Contains(t, policySubmissionText(admission), "historical comment")

	issue.touch(base.Add(10 * time.Second))
	require.NoError(t, readNotice(githubNotice{ID: "8", Number: 42, UpdatedAt: base.Add(10 * time.Second)}))
	require.Equal(t, 2, policyPendingCount(t, store, repo, ""))
	require.NoError(t, readNotice(githubNotice{ID: "8", Number: 42, UpdatedAt: base.Add(10 * time.Second)}))
	require.Equal(t, 2, policyPendingCount(t, store, repo, ""), "repeated notification fallback was queued twice")

	issue.set([]string{githubLabelFollowUp, githubLabelIgnore}, "OPEN", false)
	require.NoError(t, readNotice(githubNotice{ID: "9", Number: 42, UpdatedAt: base.Add(20 * time.Second)}))
	require.Zero(t, policyPendingCount(t, store, repo, ""))
	require.Equal(t, 2, policyPendingCount(t, store, repo, "github_ignore"))

	blockedCommentAt := base.Add(30 * time.Second)
	issue.addComment("comment while blocked", blockedCommentAt)
	issue.set([]string{githubLabelFollowUp}, "OPEN", false)
	require.NoError(t, readNotice(githubNotice{ID: "10", Number: 42, UpdatedAt: base.Add(40 * time.Second)}))
	require.Zero(t, policyPendingCount(t, store, repo, ""))
	recovered, err := store.loadGitHubObject(repo, githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: 42})
	require.NoError(t, err)
	require.Equal(t, githubPolicyFollow, recovered.Policy.State)
	require.NotNil(t, recovered.Policy.Recovery)
	require.False(t, recovered.Policy.Recovery.CompletedAt.IsZero())
	completedAt := recovered.Policy.Recovery.CompletedAt

	issue.addComment("comment after recovery", completedAt.Add(time.Second))
	require.NoError(t, trigger.readBackObject(ctx, githubRepository{Repository: repo},
		githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: 42}.scope(), githubStreamState{}))
	require.Equal(t, 1, policyPendingCount(t, store, repo, ""))
	comment := policyFirstPending(t, store, repo, "")
	require.Equal(t, "comment_created", policySubmissionMeta(t, comment)["observation"])
	text := policySubmissionText(comment)
	require.Contains(t, text, "comment after recovery")
	require.NotContains(t, text, "comment while blocked")
	require.NotContains(t, text, "historical comment")
	require.NoError(t, readNotice(githubNotice{ID: "11", Number: 42, UpdatedAt: completedAt.Add(2 * time.Second)}))
	require.Equal(t, 1, policyPendingCount(t, store, repo, ""))

	require.NoError(t, readNotice(githubNotice{ID: "12", Number: 42, UpdatedAt: completedAt.Add(-time.Second)}))
	require.Equal(t, 1, policyPendingCount(t, store, repo, ""), "late notification revived history")
}

func TestGitHubPullNotificationKeepsFallbackWhenFiltered(t *testing.T) {
	const repo = "demo/project"
	ctx := t.Context()
	updated := time.Now().UTC().Truncate(time.Second).Add(-3 * time.Hour)
	server := newPolicyPullServer(t, repo, updated)
	config := githubConfig{
		AccountID: "1", LabelFilterEnabled: true, DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"),
		Repositories: []githubRepository{{Repository: repo}},
	}
	store, closeStore, err := openGitHubStore(ctx, config)
	require.NoError(t, err)
	t.Cleanup(closeStore)
	trigger := githubTrigger{
		config: config, store: store, api: newGitHubAPI(server.URL, "fixture", time.Second),
		interval: time.Minute, log: json.NewEncoder(io.Discard),
	}
	notice := githubNotice{
		ID: "pull-7", Pull: true, Number: 42, Reason: "review_requested",
		UpdatedAt: updated.Add(2 * time.Hour),
	}
	require.NoError(t, trigger.readBack(ctx, githubRepository{Repository: repo},
		saveGitHubDiscussionTestNotice(t, ctx, store, repo, notice)))
	require.Equal(t, 1, policyPendingCount(t, store, repo, ""))
	submission := policyFirstPending(t, store, repo, "")
	require.Equal(t, "notification_received", policySubmissionMeta(t, submission)["observation"])
}

func TestGitHubNotificationFallbackAdvancesWithSameThreadVersion(t *testing.T) {
	const repo = "demo/project"
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	updated := now.Add(-3 * time.Hour)
	server := newPolicyPullServer(t, repo, updated)
	config := githubConfig{
		AccountID: "1", LabelFilterEnabled: true, DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"),
		Repositories: []githubRepository{{Repository: repo}},
	}
	store, closeStore, err := openGitHubStore(ctx, config)
	require.NoError(t, err)
	t.Cleanup(closeStore)
	trigger := githubTrigger{
		config: config, store: store, api: newGitHubAPI(server.URL, "fixture", time.Second),
		interval: time.Minute, log: json.NewEncoder(io.Discard),
	}
	readNotice := func(notice githubNotice) error {
		scope := saveGitHubDiscussionTestNotice(t, ctx, store, repo, notice)
		return trigger.readBack(ctx, githubRepository{Repository: repo}, scope)
	}
	notice := githubNotice{
		ID: "7", Pull: true, Number: 42, Reason: "review_requested", UpdatedAt: now,
	}
	require.NoError(t, readNotice(notice))
	require.Equal(t, 1, policyPendingCount(t, store, repo, ""))
	require.Equal(t, "notification_received", policySubmissionMeta(t, policyFirstPending(t, store, repo, ""))["observation"])

	notice.UpdatedAt = notice.UpdatedAt.Add(time.Second)
	require.NoError(t, readNotice(notice))
	require.Equal(t, 2, policyPendingCount(t, store, repo, ""))
	require.NoError(t, readNotice(notice))
	require.Equal(t, 2, policyPendingCount(t, store, repo, ""), "same notification version was queued twice")
}

func TestGitHubNotificationFallbackSkipsDeliveredCommentRevision(t *testing.T) {
	const repo = "demo/project"
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	enabled := now.Add(-time.Hour)
	issue := &policyIssueState{
		labels: []string{githubLabelFollowUp}, state: "OPEN", updated: now.Add(-time.Minute),
	}
	issue.addComment("historical comment", enabled.Add(-time.Minute))
	server := newPolicyIssueServer(t, issue)
	config := githubConfig{
		AccountID: "1", LabelFilterEnabled: true, DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"),
		Repositories: []githubRepository{{Repository: repo}},
	}
	store, closeStore, err := openGitHubStore(ctx, config)
	require.NoError(t, err)
	t.Cleanup(closeStore)
	object := githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: 42}
	watch := githubStreamState{Active: true}
	err = store.commitGitHubObject(githubObjectCommit{
		Repository: githubRepository{Repository: repo}, Object: object,
		Policy: githubPolicyRecord{
			Kind: object.Kind, Number: object.Number, State: githubPolicyFollow,
			Admitted: true, EverFollowed: true, Labels: []string{githubLabelFollowUp},
		},
		Watch: &watch, EnabledAt: enabled,
	})
	require.NoError(t, err)
	trigger := githubTrigger{
		config: config, store: store, api: newGitHubAPI(server.URL, "fixture", time.Second),
		interval: time.Minute, log: json.NewEncoder(io.Discard),
	}
	notice := githubNotice{ID: "7", Number: 42, UpdatedAt: now}
	readNotice := func() {
		t.Helper()
		scope := saveGitHubDiscussionTestNotice(t, ctx, store, repo, notice)
		require.NoError(t, trigger.readBack(ctx, githubRepository{Repository: repo}, scope))
	}

	readNotice()
	require.Equal(t, 1, policyPendingCount(t, store, repo, ""))
	require.Equal(t, "notification_received", policySubmissionMeta(t, policyFirstPending(t, store, repo, ""))["observation"])

	commentAt := notice.UpdatedAt.Add(time.Second)
	issue.addComment("object delivered comment", commentAt)
	require.NoError(t, trigger.readBackObject(ctx, githubRepository{Repository: repo}, object.scope(), githubStreamState{}))
	require.Equal(t, 2, policyPendingCount(t, store, repo, ""))

	notice.UpdatedAt = commentAt
	readNotice()
	require.Equal(t, 2, policyPendingCount(t, store, repo, ""), "same-thread notification repeated an object-delivered comment")

	notice.UpdatedAt = commentAt.Add(time.Second)
	readNotice()
	require.Equal(t, 3, policyPendingCount(t, store, repo, ""), "new thread version did not advance notification fallback")
}

func TestGitHubLabelOnlyNotificationDoesNotCreateFallback(t *testing.T) {
	const repo = "demo/project"
	ctx := t.Context()
	base := time.Now().UTC().Truncate(time.Second).Add(-10 * time.Minute)
	issue := &policyIssueState{
		labels: []string{githubLabelFollowUp}, state: "OPEN", updated: base.Add(-time.Hour),
	}
	server := newPolicyIssueServer(t, issue)
	config := githubConfig{
		AccountID: "1", LabelFilterEnabled: true, DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"),
		Repositories: []githubRepository{{Repository: repo}},
	}
	store, closeStore, err := openGitHubStore(ctx, config)
	require.NoError(t, err)
	t.Cleanup(closeStore)
	trigger := githubTrigger{
		config: config, store: store, api: newGitHubAPI(server.URL, "fixture", time.Second),
		interval: time.Minute, log: json.NewEncoder(io.Discard),
	}
	readNotice := func(notice githubNotice) error {
		scope := saveGitHubDiscussionTestNotice(t, ctx, store, repo, notice)
		return trigger.readBack(ctx, githubRepository{Repository: repo}, scope)
	}
	require.NoError(t, readNotice(githubNotice{ID: "7", Number: 42, UpdatedAt: base}))
	require.Equal(t, 1, policyPendingCount(t, store, repo, ""))

	issue.set([]string{githubLabelFollowUp, "mass-agent/needs-info"}, "OPEN", false)
	issue.touch(base.Add(10 * time.Second))
	require.NoError(t, readNotice(githubNotice{ID: "8", Number: 42, UpdatedAt: base.Add(10 * time.Second)}))
	require.Equal(t, 1, policyPendingCount(t, store, repo, ""), "ignored label update created a fallback")
}

func TestGitHubLabelOnlyRoundDoesNotCreateFallback(t *testing.T) {
	const repo = "demo/project"
	issue := &policyIssueState{
		labels: []string{githubLabelFollowUp}, state: "OPEN",
		updated: time.Now().UTC().Truncate(time.Second).Add(-2 * time.Hour),
	}
	store, trigger, server := newPolicyRoundTrigger(t, issue)
	changed := time.Now().UTC().Truncate(time.Second).Add(time.Second)
	issue.set([]string{githubLabelFollowUp, "mass-agent/needs-info"}, "OPEN", false)
	issue.touch(changed)
	server.notify(repo, 42, changed)

	require.NoError(t, trigger.round(t.Context()))
	require.Zero(t, policyPendingCount(t, store, repo, ""), "label-only round created a fallback")
}

func TestGitHubLabelChangeWithRealChangeStillDelivers(t *testing.T) {
	const repo = "demo/project"
	issue := &policyIssueState{
		labels: []string{githubLabelFollowUp}, state: "OPEN",
		updated: time.Now().UTC().Truncate(time.Second).Add(-2 * time.Hour),
	}
	store, trigger, server := newPolicyRoundTrigger(t, issue)
	changed := time.Now().UTC().Truncate(time.Second).Add(time.Second)
	issue.set([]string{githubLabelFollowUp, "mass-agent/needs-info"}, "OPEN", false)
	issue.addComment("comment with label change", changed)
	server.notify(repo, 42, changed)

	require.NoError(t, trigger.round(t.Context()))
	require.Equal(t, 1, policyPendingCount(t, store, repo, ""))
	submission := policyFirstPending(t, store, repo, "")
	require.Equal(t, "comment_created", policySubmissionMeta(t, submission)["observation"])
}

func TestGitHubLabelOnlyRoundPreservesNewerNotification(t *testing.T) {
	const repo = "demo/project"
	issue := &policyIssueState{
		labels: []string{githubLabelFollowUp}, state: "OPEN",
		updated: time.Now().UTC().Truncate(time.Second).Add(-2 * time.Hour),
	}
	store, trigger, server := newPolicyRoundTrigger(t, issue)
	changed := time.Now().UTC().Truncate(time.Second).Add(time.Second)
	issue.set([]string{githubLabelFollowUp, "mass-agent/needs-info"}, "OPEN", false)
	issue.touch(changed)
	server.notify(repo, 42, changed)
	require.NoError(t, trigger.round(t.Context()))
	require.Zero(t, policyPendingCount(t, store, repo, ""))

	newer := changed.Add(time.Minute)
	issue.touch(newer)
	server.notify(repo, 42, newer)
	resetPolicyInboxPoll(t, store)
	require.NoError(t, trigger.round(t.Context()))
	require.Equal(t, 1, policyPendingCount(t, store, repo, ""))
	submission := policyFirstPending(t, store, repo, "")
	require.Equal(t, "notification_received", policySubmissionMeta(t, submission)["observation"])
}

type policyCoreRecorder struct {
	mu  sync.Mutex
	ids []string
}

func newPolicyCoreServer(t *testing.T) (*httptest.Server, *policyCoreRecorder) {
	t.Helper()
	recorder := &policyCoreRecorder{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Message struct {
				SourceMessageID string `json:"sourceMessageId"`
				ThreadID        string `json:"threadId"`
			} `json:"message"`
		}
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
		recorder.mu.Lock()
		recorder.ids = append(recorder.ids, payload.Message.SourceMessageID)
		recorder.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "accepted", "messageId": payload.Message.SourceMessageID,
			"threadId": payload.Message.ThreadID, "acceptedAt": "2026-12-22T00:00:00Z",
		})
	}))
	return server, recorder
}

func (r *policyCoreRecorder) submitted() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.ids...)
}

func insertLegacyPending(t *testing.T, store githubStore, repo, id, collection string, number int) {
	t.Helper()
	payload, err := policyObjectPayload(repo, collection, number, id)
	require.NoError(t, err)
	_, err = store.db.ExecContext(t.Context(), `INSERT INTO github_pending
		(account_id, repository, message_id, payload) VALUES ('1', ?, ?, ?)`, repo, id, payload)
	require.NoError(t, err)
}

func readPolicyMarker(t *testing.T, store githubStore) (githubPolicyMarker, uint64) {
	t.Helper()
	var marker githubPolicyMarker
	var version uint64
	var data []byte
	err := store.db.QueryRowContext(t.Context(), `SELECT version, data FROM github_snapshots
		WHERE account_id = '1' AND repository = '@account' AND scope = 'policy' AND object_key = 'migration'`).
		Scan(&version, &data)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &marker))
	return marker, version
}

func policyMarkerPresent(t *testing.T, store githubStore) bool {
	t.Helper()
	var present bool
	require.NoError(t, store.db.QueryRowContext(t.Context(), `SELECT EXISTS (
		SELECT 1 FROM github_snapshots
		WHERE account_id = '1' AND repository = '@account' AND scope = 'policy' AND object_key = 'migration'
	)`).Scan(&present))
	return present
}

func countObjectStreams(t *testing.T, store githubStore) int {
	t.Helper()
	var count int
	require.NoError(t, store.db.QueryRowContext(t.Context(), `SELECT count(*) FROM github_streams
		WHERE account_id = '1' AND scope GLOB 'object/*'`).Scan(&count))
	return count
}

type policyRoundServer struct {
	server *httptest.Server
	mu     sync.Mutex
	items  []githubNotification
}

func newPolicyRoundServer(t *testing.T, issue *policyIssueState) *policyRoundServer {
	t.Helper()
	upstream := newPolicyIssueServer(t, issue)
	target, err := url.Parse(upstream.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	fixture := &policyRoundServer{}
	fixture.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/notifications" {
			fixture.mu.Lock()
			items := append([]githubNotification(nil), fixture.items...)
			fixture.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Poll-Interval", "60")
			_ = json.NewEncoder(w).Encode(items)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(fixture.server.Close)
	return fixture
}

func (s *policyRoundServer) notify(repo string, number int, updated time.Time) {
	var item githubNotification
	item.ID = "7"
	item.Reason = "subscribed"
	item.UpdatedAt = updated
	item.Repository.FullName = repo
	item.Subject.Type = "Issue"
	item.Subject.URL = fmt.Sprintf("https://api.github.com/repos/%s/issues/%d", repo, number)
	s.mu.Lock()
	s.items = []githubNotification{item}
	s.mu.Unlock()
}

func newPolicyRoundTrigger(t *testing.T, issue *policyIssueState) (githubStore, githubTrigger, *policyRoundServer) {
	t.Helper()
	const repo = "demo/project"
	ctx := t.Context()
	githubServer := newPolicyRoundServer(t, issue)
	config := githubConfig{
		AccountID: "1", LabelFilterEnabled: true, DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"),
		Repositories: []githubRepository{{Repository: repo}},
	}
	store, closeStore, err := openGitHubStore(ctx, config)
	require.NoError(t, err)
	t.Cleanup(closeStore)
	object := githubObjectID{Kind: githubObjectIssueKind, Repository: repo, Number: 42}
	watch := githubStreamState{Active: true}
	err = store.commitGitHubObject(githubObjectCommit{
		Repository: githubRepository{Repository: repo}, Object: object,
		Policy: githubPolicyRecord{
			Kind: object.Kind, Number: object.Number, State: githubPolicyFollow,
			Admitted: true, EverFollowed: true, Labels: []string{githubLabelFollowUp},
		},
		Watch: &watch, EnabledAt: time.Now().UTC().Add(-time.Hour),
	})
	require.NoError(t, err)
	trigger := githubTrigger{
		config: config, store: store, api: newGitHubAPI(githubServer.server.URL, "fixture", time.Second),
		interval: time.Minute, log: json.NewEncoder(io.Discard), outboxNext: time.Now().Add(time.Hour),
	}
	require.NoError(t, trigger.readBackObject(ctx, githubRepository{Repository: repo}, object.scope(), githubStreamState{}))
	return store, trigger, githubServer
}

func resetPolicyInboxPoll(t *testing.T, store githubStore) {
	t.Helper()
	_, err := store.db.ExecContext(t.Context(), `UPDATE github_streams SET next_attempt_at = 0
		WHERE account_id = '1' AND repository = ? AND scope = ?`, githubInboxRepository, githubInboxScope)
	require.NoError(t, err)
}
