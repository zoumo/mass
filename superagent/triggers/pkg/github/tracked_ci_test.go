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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/triggers/internal/coreclient"
)

func TestGitHubTrackedCICurrentRevision(t *testing.T) {
	fixture := newTrackedCIFixture(t)
	headA, headB, headC := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	mergeC, replacementMerge := strings.Repeat("e", 40), strings.Repeat("f", 40)
	completed := func(id string, number int, head string) map[string]any {
		return trackedCISuite(id, "test", "pull_request", number, 1, "COMPLETED", "SUCCESS", head)
	}
	fixture.update(func(state *trackedCIUpstream) {
		state.suites[headA] = []any{completed("baseline", 1, headA)}
	})

	fixture.readNotice()
	require.True(t, fixture.tracked().Active, "a review request with no comments must start CI")
	require.Equal(t, "notification_received", policySubmissionMeta(t, fixture.pending()[0])["observation"])
	fixture.deliver()
	fixture.poll("pull", headA)
	require.Empty(t, fixture.pending(), "preexisting completions belong to the baseline")

	fixture.update(func(state *trackedCIUpstream) {
		state.suites[headA] = []any{completed("baseline", 1, headA), completed("head-a", 2, headA)}
	})
	fixture.poll("pull", headA)
	queuedA := fixture.pending()
	require.Len(t, queuedA, 1)
	require.Equal(t, headA, policySubmissionMeta(t, queuedA[0])["headSha"])
	fixture.setCoreUnavailable(true)
	fixture.deliver()
	require.Equal(t, queuedA, fixture.pending())
	delivery, err := fixture.trigger.store.delivery(fixture.repo.Repository)
	require.NoError(t, err)
	require.Equal(t, 1, delivery.DeliveryFailures)
	require.True(t, delivery.NextDeliveryAt.After(time.Now()))

	fixture.update(func(state *trackedCIUpstream) {
		state.push(headB, "")
		state.suites[headB] = []any{trackedCISuite("head-b", "test", "pull_request", 3, 1, "IN_PROGRESS", "", headB)}
	})
	fixture.poll("pull", headB)
	fixture.update(func(state *trackedCIUpstream) {
		state.push(headC, mergeC)
		state.suites[headB] = []any{completed("head-b", 3, headB)}
	})
	fixture.poll("pull", headC, mergeC)
	require.Equal(t, queuedA, fixture.pending(), "late B completion must not be queued")
	fixture.restart()
	fixture.poll("pull", headC, mergeC)
	require.Empty(t, fixture.snapshot().Head.Actions, "C has no runs yet")
	require.Equal(t, queuedA, fixture.pending())
	fixture.setCoreUnavailable(false)
	fixture.deliver()
	require.Empty(t, fixture.pending())
	ids := fixture.submitted()
	require.Len(t, ids, 3)
	require.Equal(t, []string{queuedA[0].Message.SourceMessageID, queuedA[0].Message.SourceMessageID}, ids[1:])

	fixture.update(func(state *trackedCIUpstream) {
		state.suites[headC] = []any{
			completed("superseded", 4, headC),
			trackedCISuite("parallel", "lint", "pull_request", 1, 1, "COMPLETED", "SUCCESS", headC),
			trackedCISuite("head-c", "test", "pull_request", 5, 1, "COMPLETED", "FAILURE", headC),
			trackedCISuite("head-c", "test", "pull_request", 5, 2, "QUEUED", "", headC),
			trackedCISuite("superseded", "test", "pull_request", 4, 3, "COMPLETED", "FAILURE", headC),
			trackedCISuite("manual", "test", "workflow_dispatch", 6, 1, "COMPLETED", "SUCCESS", headC),
		}
		state.suites[mergeC] = []any{completed("other-head", 7, headB)}
	})
	fixture.poll("pull", headC, mergeC)
	require.Equal(t, []string{"head-c", "manual", "parallel"}, fixture.actionIDs())
	require.Equal(t, []string{"manual/1/success", "parallel/1/success"}, fixture.pendingRuns())
	require.Empty(t, fixture.snapshot().Merge.Actions, "merge suite must match the current PR head")

	fixture.update(func(state *trackedCIUpstream) {
		state.push(headC, replacementMerge)
		state.suites[headC][3] = trackedCISuite("head-c", "test", "pull_request", 5, 2, "COMPLETED", "SUCCESS", headC)
		state.suites[replacementMerge] = []any{completed("new-merge", 8, headC)}
	})
	fixture.poll("pull", headC, replacementMerge)
	require.Equal(t, replacementMerge, fixture.snapshot().Merge.SHA)
	require.Equal(t, []string{"manual/1/success", "parallel/1/success", "head-c/2/success", "new-merge/1/success"}, fixture.pendingRuns())
	fixture.update(func(state *trackedCIUpstream) {
		state.suites[headC][3] = trackedCISuite("head-c", "test", "pull_request", 5, 2, "COMPLETED", "NEUTRAL", headC)
	})
	fixture.poll("pull", headC, replacementMerge)
	require.Equal(t, []string{"manual/1/success", "parallel/1/success", "head-c/2/success", "new-merge/1/success", "head-c/2/neutral"}, fixture.pendingRuns())
	fixture.restart()
	fixture.poll("pull", headC, replacementMerge)
	require.Len(t, fixture.pending(), 5, "restart must retain completion identities")

	fixture.update(func(state *trackedCIUpstream) { state.limit = true })
	fixture.poll("pull", headC)
	limited := fixture.tracked()
	require.Equal(t, "github_http_429", limited.LastError)
	require.Equal(t, 1, limited.Failures)
	require.False(t, limited.NextAttemptAt.Before(fixture.trigger.api.pauseUntil))
	require.True(t, fixture.trigger.api.pauseUntil.After(time.Now()))
	pause := fixture.trigger.api.pauseUntil
	fixture.restart()
	fixture.poll()
	require.True(t, pause.Equal(fixture.trigger.api.pauseUntil))
	require.Len(t, fixture.pending(), 5)
}

type trackedCIUpstream struct {
	head, merge, state    string
	updated               time.Time
	suites                map[string][]any
	labels                []any
	limit                 bool
	discussionUnavailable bool
	commentPages          int
	commentAt             time.Time
}

func (s *trackedCIUpstream) push(head, merge string) {
	s.head, s.merge, s.updated = head, merge, s.updated.Add(time.Second)
}

func trackedCISuite(run, workflow, event string, number, attempt int, status, conclusion, head string) map[string]any {
	return map[string]any{
		"id": run + "-suite", "status": status, "conclusion": conclusion,
		"workflowRun": map[string]any{
			"id": run, "runNumber": number, "runAttempt": attempt, "event": event,
			"workflow": map[string]string{"id": workflow, "name": "Same display name"},
		},
		"matchingPullRequests": githubDiscussionPage([]any{map[string]any{
			"fullDatabaseId": "555", "number": 42, "headRefOid": head,
		}}, ""),
	}
}

const trackedCITestScope = "tracked/42"

func TestGitHubTrackedCIDoesNotStarveDiscussionPagination(t *testing.T) {
	for _, scenario := range []string{"unchanged policy", "ignore added", "recovering"} {
		t.Run(scenario, func(t *testing.T) {
			fixture := newTrackedCIFixture(t)
			fixture.trigger.interval = time.Second
			head := strings.Repeat("a", 40)
			fixture.readNotice()
			fixture.deliver()
			fixture.poll("pull", head)

			if scenario == "recovering" {
				fixture.update(func(state *trackedCIUpstream) {
					state.labels = []any{map[string]string{"name": githubLabelIgnore}}
				})
				fixture.poll("pull")
				fixture.update(func(state *trackedCIUpstream) { state.labels = nil })
			}
			pages := githubDiscussionRequestsPerRound + 3
			fixture.update(func(state *trackedCIUpstream) {
				state.commentPages = pages
				state.commentAt = time.Now().UTC()
			})
			scope := fixture.readNotice()
			require.Empty(t, fixture.pending(), "the first page batch must not publish partial discussion")
			if scenario == "ignore added" {
				fixture.update(func(state *trackedCIUpstream) {
					state.labels = []any{map[string]string{"name": githubLabelIgnore}}
				})
				fixture.poll("pull")
			} else {
				fixture.poll("pull", head)
			}
			if scenario == "unchanged policy" {
				insertLegacyPending(t, fixture.trigger.store, fixture.repo.Repository, "already-queued", "pull", 42)
				fixture.deliver()
				require.Empty(t, fixture.pending(), "a queue receipt may also advance the stored policy version")
			}
			for range 3 {
				require.NoError(t, fixture.trigger.pollReadbacks(t.Context(), "discussion", githubNoticePrefix))
				if scenario != "ignore added" {
					fixture.poll("pull", head)
				}
			}
			notice, err := fixture.trigger.store.stream(fixture.repo.Repository, scope)
			require.NoError(t, err)
			fixture.mu.Lock()
			cursors := append([]string(nil), fixture.commentCursors...)
			fixture.mu.Unlock()
			if scenario == "ignore added" {
				require.Len(t, cursors, githubDiscussionRequestsPerRound-1)
				require.Empty(t, fixture.pending())
				require.Equal(t, githubReasonIgnore, fixture.policy().Reason)
			} else {
				require.Len(t, cursors, pages, "discussion cursors after successful CI polls: %v", cursors)
				require.Empty(t, cursors[0])
				for page := 1; page < pages; page++ {
					require.Equal(t, strconv.Itoa(page), cursors[page])
				}
				if scenario == "recovering" {
					require.Empty(t, fixture.pending(), "a completed recovery baseline must stay silent")
					require.Equal(t, githubPolicyFollow, fixture.policy().State)
				} else {
					require.Len(t, fixture.pending(), pages)
				}
			}
			require.False(t, notice.Active)
		})
	}
}

type trackedCIFixture struct {
	t               *testing.T
	repo            githubRepository
	trigger         githubTrigger
	closeStore      func()
	noticeVersion   time.Time
	mu              sync.Mutex
	upstream        trackedCIUpstream
	requests        []string
	commentCursors  []string
	coreIDs         []string
	coreUnavailable bool
}

func TestGitHubTrackedCIFirstNoticeSurvivesDiscussionFailure(t *testing.T) {
	for _, filter := range []bool{false, true} {
		t.Run("filter="+strconv.FormatBool(filter), func(t *testing.T) {
			fixture := newTrackedCIFixtureWithFilter(t, filter)
			head := strings.Repeat("a", 40)
			fixture.update(func(state *trackedCIUpstream) { state.discussionUnavailable = true })
			scope := fixture.readNotice()
			fixture.poll("pull", head)
			require.True(t, fixture.tracked().Active)
			fixture.restart()
			fixture.update(func(state *trackedCIUpstream) {
				state.suites[head] = []any{trackedCISuite("during", "test", "pull_request", 1, 1, "COMPLETED", "SUCCESS", head)}
			})
			fixture.poll("pull", head)
			require.Equal(t, []string{"during/1/success"}, fixture.pendingRuns())
			fixture.deliver()
			require.Len(t, fixture.submitted(), 1)
			notice, err := fixture.trigger.store.stream(fixture.repo.Repository, scope)
			require.NoError(t, err)
			require.True(t, notice.Active)
			require.Equal(t, "github_http_503", notice.LastError)
			fixture.update(func(state *trackedCIUpstream) { state.discussionUnavailable = false })
			require.NoError(t, fixture.trigger.readBack(t.Context(), fixture.repo, scope))
			require.Len(t, fixture.pending(), 1)
			require.Equal(t, "notification_received", policySubmissionMeta(t, fixture.pending()[0])["observation"])
			fixture.poll("pull", head)
			require.Len(t, fixture.pending(), 1, "discussion retry must not replay CI")
		})
	}
}

func TestGitHubTrackedCIQueuedDeliveryAtTerminal(t *testing.T) {
	for _, filter := range []bool{false, true} {
		for _, terminal := range []struct {
			name, state, rejection string
		}{
			{"closed", "CLOSED", "github_pull_closed"},
			{"merged", "MERGED", "github_pull_closed"},
			{"ignore takes priority", "CLOSED", "github_ignore"},
		} {
			if !filter && terminal.rejection == "github_ignore" {
				continue
			}
			for _, entry := range []string{"poll", "notification", "delivery"} {
				t.Run("filter="+strconv.FormatBool(filter)+"/"+terminal.name+"/"+entry, func(t *testing.T) {
					fixture := newTrackedCIFixtureWithFilter(t, filter)
					head := strings.Repeat("a", 40)
					fixture.readNotice()
					fixture.deliver()
					fixture.poll("pull", head)
					if filter {
						insertLegacyPending(t, fixture.trigger.store, fixture.repo.Repository, "discussion", "pull", 42)
					}
					fixture.update(func(state *trackedCIUpstream) {
						state.suites[head] = []any{trackedCISuite("queued", "test", "pull_request", 1, 1, "COMPLETED", "SUCCESS", head)}
					})
					fixture.poll("pull", head)
					if !filter {
						insertLegacyPending(t, fixture.trigger.store, fixture.repo.Repository, "discussion", "pull", 42)
					}
					queued := fixture.pending()
					require.Len(t, queued, 2)
					ci := queued[0]
					if filter {
						ci = queued[1]
					}
					ciID := ci.Message.SourceMessageID
					require.Equal(t, "actions_completed", policySubmissionMeta(t, ci)["observation"])
					fixture.update(func(state *trackedCIUpstream) {
						state.state = terminal.state
						if terminal.rejection == "github_ignore" {
							state.labels = []any{map[string]string{"name": githubLabelIgnore}}
						}
					})
					fixture.setCoreUnavailable(true)
					switch entry {
					case "poll":
						fixture.poll("pull")
					case "notification":
						fixture.readNotice()
					case "delivery":
						fixture.deliver()
						if !filter {
							require.True(t, fixture.tracked().Active, "filter off does not check GitHub before delivery")
							fixture.poll("pull")
						}
					}
					require.False(t, fixture.tracked().Active)
					fixture.poll()
					if entry != "delivery" {
						fixture.deliver()
					}
					fixture.restart()
					fixture.setCoreUnavailable(false)
					fixture.deliver()
					ids := fixture.submitted()[1:]
					if terminal.rejection == "github_ignore" {
						require.Empty(t, ids)
						require.Equal(t, 2, policyPendingCount(t, fixture.trigger.store, fixture.repo.Repository, terminal.rejection))
					} else if filter {
						require.Equal(t, []string{ciID, ciID}, ids)
						require.Equal(t, 1, policyPendingCount(t, fixture.trigger.store, fixture.repo.Repository, terminal.rejection))
					} else {
						require.Equal(t, []string{ciID, ciID, "discussion"}, ids)
					}
					require.Empty(t, fixture.pending())
				})
			}
		}
	}
}

func newTrackedCIFixture(t *testing.T) *trackedCIFixture {
	t.Helper()
	return newTrackedCIFixtureWithFilter(t, true)
}

func newTrackedCIFixtureWithFilter(t *testing.T, filter bool) *trackedCIFixture {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	fixture := &trackedCIFixture{
		t: t, repo: githubRepository{Repository: "demo/project"}, noticeVersion: now,
		upstream: trackedCIUpstream{head: strings.Repeat("a", 40), state: "OPEN", updated: now.Add(-time.Hour), suites: make(map[string][]any)},
	}
	upstream := httptest.NewServer(http.HandlerFunc(fixture.serveUpstream))
	t.Cleanup(upstream.Close)
	coreServer := httptest.NewServer(http.HandlerFunc(fixture.serveCore))
	t.Cleanup(coreServer.Close)
	core, err := coreclient.New(coreServer.URL, time.Second, strings.Repeat("x", 32), githubSource, "1")
	require.NoError(t, err)
	config := githubConfig{
		AccountID: "1", LabelFilterEnabled: filter, DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"),
		Repositories: []githubRepository{fixture.repo},
	}
	fixture.trigger = githubTrigger{
		config: config, api: newGitHubAPI(upstream.URL, "fixture", time.Second),
		core: core, log: json.NewEncoder(io.Discard), interval: time.Minute,
	}
	fixture.restart()
	t.Cleanup(func() { fixture.closeStore() })
	return fixture
}

func (f *trackedCIFixture) serveUpstream(w http.ResponseWriter, request *http.Request) {
	query, variables := githubDiscussionQuery(f.t, request)
	f.mu.Lock()
	defer f.mu.Unlock()
	state := f.upstream
	var subject map[string]any
	switch {
	case strings.Contains(query, "checkSuites("):
		oid, _ := variables["oid"].(string)
		f.requests = append(f.requests, oid)
		if state.limit {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		subject = map[string]any{"repository": map[string]any{
			"object": map[string]any{"oid": oid, "checkSuites": githubDiscussionPage(append([]any{}, state.suites[oid]...), "")},
		}}
	case strings.Contains(query, "pullRequest(") && !strings.Contains(query, "comments(") &&
		!strings.Contains(query, "reviews(") && !strings.Contains(query, "reviewThreads("):
		f.requests = append(f.requests, "pull")
		labels := githubDiscussionPage(append([]any{}, state.labels...), "")
		if !strings.Contains(query, "updatedAt") {
			subject = githubDiscussionSubject("pullRequest", map[string]any{"state": state.state, "labels": labels})
			break
		}
		pull := githubDiscussionPullFixture(state.updated)
		pull["createdAt"] = state.updated.Add(-time.Hour)
		pull["state"], pull["headRefOid"] = state.state, state.head
		if strings.Contains(query, "labels(") {
			pull["labels"] = labels
		}
		if state.merge != "" {
			pull["mergeable"] = "MERGEABLE"
			pull["potentialMergeCommit"] = map[string]string{"oid": state.merge}
		}
		subject = githubDiscussionSubject("pullRequest", pull)
	default:
		f.requests = append(f.requests, "discussion")
		if state.discussionUnavailable {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		page := githubDiscussionPage([]any{}, "")
		field := "comments"
		switch {
		case strings.Contains(query, "reviewThreads("):
			field = "reviewThreads"
		case strings.Contains(query, "reviews("):
			field = "reviews"
		case state.commentPages > 0:
			cursor, _ := variables["cursor"].(string)
			f.commentCursors = append(f.commentCursors, cursor)
			index, _ := strconv.Atoi(cursor)
			next := ""
			if index+1 < state.commentPages {
				next = strconv.Itoa(index + 1)
			}
			id := 80 + index
			comment := githubDiscussionInlineFixture(id, state.commentAt)
			comment["url"] = githubObjectURL(f.repo.Repository, "pull", 42) + "#issuecomment-" + strconv.Itoa(id)
			page = githubDiscussionPage([]any{comment}, next)
		}
		subject = githubDiscussionSubject("pullRequest", map[string]any{field: page})
	}
	assert.NoError(f.t, json.NewEncoder(w).Encode(map[string]any{"data": subject}))
}

func (f *trackedCIFixture) serveCore(w http.ResponseWriter, request *http.Request) {
	var submission coreclient.TriggerSubmission
	if err := json.NewDecoder(request.Body).Decode(&submission); err != nil {
		f.t.Error(err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.coreIDs = append(f.coreIDs, submission.Message.SourceMessageID)
	if f.coreUnavailable {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	assert.NoError(f.t, json.NewEncoder(w).Encode(map[string]string{
		"status": "accepted", "messageId": submission.Message.SourceMessageID,
		"threadId": submission.Message.ThreadID, "acceptedAt": time.Now().UTC().Format(time.RFC3339),
	}))
}

func (f *trackedCIFixture) update(update func(*trackedCIUpstream)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	update(&f.upstream)
}

func (f *trackedCIFixture) setCoreUnavailable(unavailable bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.coreUnavailable = unavailable
}

func (f *trackedCIFixture) submitted() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.coreIDs...)
}

func (f *trackedCIFixture) restart() {
	f.t.Helper()
	if f.closeStore != nil {
		f.closeStore()
	}
	store, closeStore, err := openGitHubStore(f.t.Context(), f.trigger.config)
	require.NoError(f.t, err)
	f.trigger.store, f.closeStore = store, closeStore
	f.trigger.api.pauseUntil, err = store.rateLimit()
	require.NoError(f.t, err)
}

func (f *trackedCIFixture) readNotice() string {
	f.t.Helper()
	f.noticeVersion = f.noticeVersion.Add(time.Second)
	notice := githubNotice{ID: "7", Number: 42, Pull: true, Reason: "review_requested", UpdatedAt: f.noticeVersion}
	scope := saveGitHubDiscussionTestNotice(f.t, f.t.Context(), f.trigger.store, f.repo.Repository, notice)
	require.NoError(f.t, f.trigger.readBack(f.t.Context(), f.repo, scope))
	stream, err := f.trigger.store.stream(f.repo.Repository, scope)
	require.NoError(f.t, err)
	f.mu.Lock()
	unavailable := f.upstream.discussionUnavailable
	f.mu.Unlock()
	if unavailable {
		require.Equal(f.t, "github_http_503", stream.LastError)
	} else {
		require.Empty(f.t, stream.LastError)
	}
	return scope
}

func (f *trackedCIFixture) poll(expected ...string) {
	f.t.Helper()
	f.mu.Lock()
	f.requests = nil
	f.mu.Unlock()
	ctx := f.t.Context()
	store := f.trigger.store
	if !time.Now().Before(f.trigger.api.pauseUntil) {
		_, err := store.db.ExecContext(ctx, `UPDATE github_streams SET next_attempt_at = 0 WHERE scope = ? AND active = 1`, trackedCITestScope)
		require.NoError(f.t, err)
	}
	require.NoError(f.t, f.trigger.pollReadbacks(ctx, "ci", githubTrackedPrefix))
	f.mu.Lock()
	requests := f.requests
	f.mu.Unlock()
	require.Equal(f.t, expected, requests, "CI may only read PR detail and the current revisions")
	var count int
	require.NoError(f.t, store.db.QueryRowContext(ctx, `SELECT count(*) FROM github_streams WHERE kind = 'ci' AND repository = ?`, f.repo.Repository).Scan(&count))
	require.Equal(f.t, 1, count, "one tracked stream per PR, even after push or restart")
}

func (f *trackedCIFixture) tracked() githubStreamState {
	f.t.Helper()
	stream, err := f.trigger.store.stream(f.repo.Repository, trackedCITestScope)
	require.NoError(f.t, err)
	return stream
}

func (f *trackedCIFixture) snapshot() githubCISnapshot {
	f.t.Helper()
	item, err := f.trigger.store.scopeItem(f.repo.Repository, trackedCITestScope, githubCISnapshotKey)
	require.NoError(f.t, err)
	var snapshot githubCISnapshot
	require.NoError(f.t, json.Unmarshal(item.Data, &snapshot))
	return snapshot
}

func (f *trackedCIFixture) actionIDs() []string {
	f.t.Helper()
	var ids []string
	for _, signal := range f.snapshot().Head.Actions {
		ids = append(ids, signal.ID)
	}
	return ids
}

func (f *trackedCIFixture) policy() githubPolicyRecord {
	f.t.Helper()
	state, err := f.trigger.store.loadGitHubObject(f.repo.Repository, githubObjectID{Kind: githubObjectPullKind, Repository: f.repo.Repository, Number: 42})
	require.NoError(f.t, err)
	return state.Policy
}

func (f *trackedCIFixture) pending() []coreclient.TriggerSubmission {
	f.t.Helper()
	items, err := f.trigger.store.pendingItems(f.repo.Repository)
	require.NoError(f.t, err)
	out := make([]coreclient.TriggerSubmission, 0, len(items))
	for _, item := range items {
		var submission coreclient.TriggerSubmission
		require.NoError(f.t, json.Unmarshal(item.payload, &submission))
		out = append(out, submission)
	}
	return out
}

func (f *trackedCIFixture) pendingRuns() []string {
	f.t.Helper()
	var runs []string
	for _, pending := range f.pending() {
		meta := policySubmissionMeta(f.t, pending)
		require.Equal(f.t, "actions_completed", meta["observation"])
		key, ok := strings.CutPrefix(meta["sourceEventId"].(string), "github:actions:run/")
		require.True(f.t, ok)
		runs = append(runs, key)
	}
	return runs
}

func (f *trackedCIFixture) deliver() {
	f.t.Helper()
	delivery, err := f.trigger.store.delivery(f.repo.Repository)
	require.NoError(f.t, err)
	require.NoError(f.t, f.trigger.deliver(f.t.Context(), f.repo.Repository, delivery))
}
