package github

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestGitHubPullRecoveryWaitsForCIBaseline(t *testing.T) {
	const repo = "demo/project"
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	server := newPolicyPullServer(t, repo, now)
	config := githubConfig{
		AccountID: "1", LabelFilterEnabled: true, DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"),
		Repositories: []githubRepository{{Repository: repo}},
	}
	store, closeStore, err := openGitHubStore(ctx, config)
	require.NoError(t, err)
	t.Cleanup(closeStore)
	object := githubObjectID{Kind: githubObjectPullKind, Repository: repo, Number: 42}
	watch := githubStreamState{Active: true}
	recovery := &githubPolicyRecovery{StartedAt: now.Add(-time.Minute)}
	err = store.commitGitHubObject(githubObjectCommit{
		Repository: githubRepository{Repository: repo}, Object: object,
		Policy: githubPolicyRecord{
			Kind: object.Kind, Number: object.Number, State: githubPolicyRecovering,
			Admitted: true, EverFollowed: true, Recovery: recovery,
		},
		Watch: &watch, EnabledAt: now.Add(-2 * time.Hour),
	})
	require.NoError(t, err)
	pull := githubPullRecord{
		ID:        7042,
		State:     "open",
		Number:    42,
		BaseSHA:   strings.Repeat("d", 40),
		BaseRef:   "main",
		HeadSHA:   strings.Repeat("a", 40),
		HeadRepo:  repo,
		UpdatedAt: now.Add(-time.Hour),
	}
	pullData, err := json.Marshal(pull)
	require.NoError(t, err)
	_, err = store.db.ExecContext(ctx, `INSERT INTO github_streams
		(account_id, repository, scope, kind, active, enabled_at)
		VALUES ('1', ?, ?, 'ci', 1, ?)`, repo, githubTrackedPrefix+"42", githubTimeValue(now.Add(-2*time.Hour)))
	require.NoError(t, err)
	_, err = store.db.ExecContext(ctx, `INSERT INTO github_snapshots
		(account_id, repository, scope, object_key, version, updated_at, data)
		VALUES ('1', ?, ?, ?, 0, ?, ?)`,
		repo, githubTrackedPrefix+"42", githubTrackedPull, githubTimeValue(pull.UpdatedAt), pullData)
	require.NoError(t, err)
	trackedScope := githubTrackedPrefix + "42"
	tracked, err := store.stream(repo, trackedScope)
	require.NoError(t, err)
	tracked.Items, err = store.scopeItems(repo, trackedScope)
	require.NoError(t, err)
	insertLegacyPending(t, store, repo, "recovering-pr", "pull", 42)

	trigger := githubTrigger{
		config: config, store: store, api: newGitHubAPI(server.URL, "fixture", time.Second),
		interval: time.Minute, log: json.NewEncoder(io.Discard),
	}
	require.NoError(t, trigger.readBackTrackedPR(ctx, githubRepository{Repository: repo}, trackedScope, tracked))
	recovering, err := store.loadGitHubObject(repo, object)
	require.NoError(t, err)
	require.Equal(t, githubPolicyRecovering, recovering.Policy.State)
	require.NotNil(t, recovering.Policy.Recovery)
	require.True(t, recovering.Policy.Recovery.CIReady)
	require.True(t, recovering.Policy.Recovery.CompletedAt.IsZero())
	require.True(t, recovering.Stream.NextAttemptAt.IsZero())
	require.Zero(t, policyPendingCount(t, store, repo, "github_recovering"))
	require.Equal(t, 1, policyPendingCount(t, store, repo, ""))

	readPolicyNotice := newPolicyNotificationReader(t, &trigger, githubRepository{Repository: repo}, object)
	readPolicyNotice()
	recovered, err := store.loadGitHubObject(repo, object)
	require.NoError(t, err)
	require.Equal(t, githubPolicyFollow, recovered.Policy.State)
	require.NotNil(t, recovered.Policy.Recovery)
	require.False(t, recovered.Policy.Recovery.CompletedAt.IsZero())
	require.Zero(t, policyPendingCount(t, store, repo, "github_recovering"))
	require.Equal(t, 1, policyPendingCount(t, store, repo, ""))
}

func TestGitHubPullRecoveryRebindsCIRevision(t *testing.T) {
	const repo = "demo/project"
	baseSHA := strings.Repeat("d", 40)
	headA := strings.Repeat("a", 40)
	headB := strings.Repeat("b", 40)
	mergeB := strings.Repeat("c", 40)
	for _, tc := range []struct {
		name      string
		change    func(*policyRecoveryPullFixture)
		wantHead  string
		wantMerge string
	}{
		{
			name: "head",
			change: func(fixture *policyRecoveryPullFixture) {
				fixture.set(headB, "")
			},
			wantHead: headB,
		},
		{
			name: "merge",
			change: func(fixture *policyRecoveryPullFixture) {
				fixture.set(headA, mergeB)
			},
			wantHead:  headA,
			wantMerge: mergeB,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			now := time.Now().UTC().Truncate(time.Second)
			fixture := &policyRecoveryPullFixture{
				repo: repo, base: baseSHA, head: headA, updated: now.Add(-time.Hour),
				pullID: 7042, number: 42,
			}
			server := newPolicyRecoveryPullServer(t, fixture)
			config := githubConfig{
				AccountID: "1", LabelFilterEnabled: true, DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"),
				Repositories: []githubRepository{{Repository: repo}},
			}
			store, closeStore, err := openGitHubStore(ctx, config)
			require.NoError(t, err)
			t.Cleanup(closeStore)
			object := githubObjectID{Kind: githubObjectPullKind, Repository: repo, Number: 42}
			watch := githubStreamState{Active: true}
			err = store.commitGitHubObject(githubObjectCommit{
				Repository: githubRepository{Repository: repo}, Object: object,
				Policy: githubPolicyRecord{
					Kind: object.Kind, Number: object.Number, State: githubPolicyRecovering,
					Admitted: true, EverFollowed: true,
					Recovery: &githubPolicyRecovery{StartedAt: now.Add(-time.Minute)},
				},
				Watch: &watch, EnabledAt: now.Add(-2 * time.Hour),
			})
			require.NoError(t, err)
			pull := githubPullRecord{
				Number: 42, BaseSHA: baseSHA, BaseRef: "main", HeadSHA: headA, HeadRepo: repo,
				UpdatedAt: now.Add(-time.Hour),
			}
			pull.ID, pull.State = 7042, "open"
			pullData, err := json.Marshal(pull)
			require.NoError(t, err)
			enabledAt := now.Add(-2 * time.Hour)
			lastSuccessAt := now.Add(-30 * time.Minute)
			_, err = store.db.ExecContext(ctx, `INSERT INTO github_streams
				(account_id, repository, scope, kind, active, enabled_at, last_success_at)
				VALUES ('1', ?, ?, 'ci', 1, ?, ?)`,
				repo, githubTrackedPrefix+"42", githubTimeValue(enabledAt), githubTimeValue(lastSuccessAt))
			require.NoError(t, err)
			_, err = store.db.ExecContext(ctx, `INSERT INTO github_snapshots
				(account_id, repository, scope, object_key, version, updated_at, data)
				VALUES ('1', ?, ?, ?, 0, ?, ?)`,
				repo, githubTrackedPrefix+"42", githubTrackedPull, githubTimeValue(pull.UpdatedAt), pullData)
			require.NoError(t, err)

			trackedScope := githubTrackedPrefix + "42"
			loadTracked := func() githubStreamState {
				stream, err := store.stream(repo, trackedScope)
				require.NoError(t, err)
				stream.Items, err = store.scopeItems(repo, trackedScope)
				require.NoError(t, err)
				return stream
			}
			trigger := githubTrigger{
				config: config, store: store, api: newGitHubAPI(server.URL, "fixture", time.Second),
				interval: time.Minute, log: json.NewEncoder(io.Discard),
			}
			require.NoError(t, trigger.readBackTrackedPR(ctx, githubRepository{Repository: repo}, trackedScope, loadTracked()))
			recovering, err := store.loadGitHubObject(repo, object)
			require.NoError(t, err)
			require.Equal(t, githubPolicyRecovering, recovering.Policy.State)
			require.Equal(t, headA, recovering.Policy.Recovery.CIHeadSHA)
			require.Empty(t, recovering.Policy.Recovery.CIMergeSHA)

			tc.change(fixture)
			notice := githubNotice{ID: "70", Number: 42, Pull: true, Reason: "review_requested", UpdatedAt: now}
			noticeScope := saveGitHubDiscussionTestNotice(t, ctx, store, repo, notice)
			require.NoError(t, trigger.readBack(ctx, githubRepository{Repository: repo}, noticeScope))
			pendingNotice, err := store.stream(repo, noticeScope)
			require.NoError(t, err)
			require.True(t, pendingNotice.Active, "recovery must resume the same notification after the CI baseline")
			recovering, err = store.loadGitHubObject(repo, object)
			require.NoError(t, err)
			require.Equal(t, githubPolicyRecovering, recovering.Policy.State, "used an older revision's CI baseline")

			require.NoError(t, trigger.readBackTrackedPR(ctx, githubRepository{Repository: repo}, trackedScope, loadTracked()))
			rebased, err := store.loadGitHubObject(repo, object)
			require.NoError(t, err)
			require.Equal(t, githubPolicyRecovering, rebased.Policy.State)
			require.Equal(t, tc.wantHead, rebased.Policy.Recovery.CIHeadSHA)
			require.Equal(t, tc.wantMerge, rebased.Policy.Recovery.CIMergeSHA)
			require.Zero(t, policyPendingCount(t, store, repo, ""))

			require.NoError(t, trigger.readBack(ctx, githubRepository{Repository: repo}, noticeScope))
			recovered, err := store.loadGitHubObject(repo, object)
			require.NoError(t, err)
			require.Equal(t, githubPolicyFollow, recovered.Policy.State)

			require.NoError(t, trigger.readBackTrackedPR(ctx, githubRepository{Repository: repo}, trackedScope, loadTracked()))
			require.Zero(t, policyPendingCount(t, store, repo, ""), "CI baseline activity was delivered after recovery")
		})
	}
}

type policyRecoveryPullFixture struct {
	mu       sync.Mutex
	repo     string
	base     string
	head     string
	merge    string
	updated  time.Time
	pullID   int
	number   int
	actionOn string
}

func (f *policyRecoveryPullFixture) set(head, merge string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.head, f.merge = head, merge
	f.updated = f.updated.Add(time.Minute)
	f.actionOn = head
	if merge != "" {
		f.actionOn = merge
	}
}

func (f *policyRecoveryPullFixture) snapshot() (string, string, string, string, time.Time, int, int, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.repo, f.base, f.head, f.merge, f.updated, f.pullID, f.number, f.actionOn
}

func newPolicyRecoveryPullServer(t *testing.T, fixture *policyRecoveryPullFixture) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query, variables := githubDiscussionQuery(t, r)
		repo, base, head, merge, updated, pullID, number, actionOn := fixture.snapshot()
		empty := githubDiscussionPage([]any{}, "")
		labels := map[string]any{"nodes": []any{}, "pageInfo": map[string]any{"hasNextPage": false}}
		encode := func(subject map[string]any) {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": subject})
		}
		switch {
		case strings.Contains(query, "checkSuites("):
			oid, _ := variables["oid"].(string)
			nodes := []any{}
			if actionOn != "" && oid == actionOn {
				nodes = append(nodes, map[string]any{
					"id": "suite-1", "status": "COMPLETED", "conclusion": "SUCCESS",
					"workflowRun": map[string]any{
						"id": "run-1", "displayTitle": "CI", "event": "pull_request",
						"url": "https://github.com/" + repo + "/actions/runs/1", "runAttempt": 1,
						"workflow": map[string]any{"name": "CI"},
					},
					"matchingPullRequests": map[string]any{
						"nodes": []any{map[string]any{
							"fullDatabaseId": strconv.Itoa(pullID), "number": number, "headRefOid": head,
						}},
						"pageInfo": map[string]any{"hasNextPage": false},
					},
				})
			}
			encode(map[string]any{"repository": map[string]any{
				"object": map[string]any{"oid": oid, "checkSuites": githubDiscussionPage(nodes, "")},
			}})
		case strings.Contains(query, "reviewThreads("):
			encode(githubDiscussionSubject("pullRequest", map[string]any{"reviewThreads": empty}))
		case strings.Contains(query, "reviews("):
			encode(githubDiscussionSubject("pullRequest", map[string]any{"reviews": empty}))
		case strings.Contains(query, "comments("):
			encode(githubDiscussionSubject("pullRequest", map[string]any{"comments": empty}))
		case strings.Contains(query, "pullRequest("):
			if !strings.Contains(query, "updatedAt") {
				encode(githubDiscussionSubject("pullRequest", map[string]any{"state": "OPEN", "labels": labels}))
				return
			}
			var potential any
			if merge != "" {
				potential = map[string]any{"oid": merge}
			}
			encode(githubDiscussionSubject("pullRequest", map[string]any{
				"fullDatabaseId": strconv.Itoa(pullID), "number": number,
				"title": "Recovery pull", "body": "Current body", "state": "OPEN", "isDraft": false,
				"createdAt": updated.Add(-time.Hour), "updatedAt": updated,
				"mergeable": "MERGEABLE", "potentialMergeCommit": potential,
				"baseRefOid": base, "baseRefName": "main", "headRefOid": head,
				"headRepository": map[string]any{"nameWithOwner": repo}, "labels": labels,
			}))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return server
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
