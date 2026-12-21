package github

import (
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/triggers/internal/coreclient"
)

type verificationSubmission struct {
	Account string
	Payload string
}

type verificationSettlement struct {
	Account string
	ID      string
	Result  githubOutboxResult
}

type verificationCore struct {
	server      *httptest.Server
	mu          sync.Mutex
	submissions []verificationSubmission
	settlements []verificationSettlement
}

func newVerificationCore(t *testing.T) *verificationCore {
	t.Helper()
	core := &verificationCore{}
	core.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		account := r.Header.Get("X-Superagent-Account-Id")
		if r.Header.Get("X-Superagent-Source") != githubSource {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == coreclient.TriggerMessagesPath:
			body, _ := io.ReadAll(r.Body)
			core.mu.Lock()
			core.submissions = append(core.submissions, verificationSubmission{Account: account, Payload: string(body)})
			core.mu.Unlock()
			_, _ = io.WriteString(w, `{"status":"accepted","messageId":"message","threadId":"issue","acceptedAt":"2026-12-20T00:00:00Z"}`)
		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, coreclient.OutboxMessagesPath+"/"):
			var result githubOutboxResult
			if json.NewDecoder(r.Body).Decode(&result) != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			id := strings.TrimPrefix(r.URL.Path, coreclient.OutboxMessagesPath+"/")
			core.mu.Lock()
			core.settlements = append(core.settlements, verificationSettlement{Account: account, ID: id, Result: result})
			core.mu.Unlock()
			_, _ = io.WriteString(w, verificationSettlementResponse(result))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(core.server.Close)
	return core
}

func verificationSettlementResponse(result githubOutboxResult) string {
	receipt := githubOutboxReceipt{
		TaskID:    result.TaskID,
		ErrorCode: result.ErrorCode,
		Uncertain: result.Outcome == "unknown" || result.Expected.Receipt != nil && result.Expected.Receipt.Uncertain,
	}
	status := "failed"
	switch result.Outcome {
	case "sent":
		status = "sent"
	case "permanent_failure":
	default:
		receipt.RetryAt = time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)
	}
	state := githubOutboxItem{
		Status:    status,
		Receipt:   &receipt,
		ID:        "item",
		Source:    githubSource,
		AccountID: "1",
	}
	raw, err := json.Marshal(state)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

func (c *verificationCore) Submissions() []verificationSubmission {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]verificationSubmission(nil), c.submissions...)
}

func (c *verificationCore) Settlements() []verificationSettlement {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]verificationSettlement(nil), c.settlements...)
}

func verificationConfig(t *testing.T, account string, repositories ...string) githubConfig {
	t.Helper()
	enabled := true
	repos := make([]githubRepository, 0, len(repositories))
	for _, repository := range repositories {
		repos = append(repos, githubRepository{Repository: repository, ReplyEnabled: &enabled})
	}
	return githubConfig{
		AccountID:    account,
		DatabasePath: filepath.Join(t.TempDir(), "github.sqlite"),
		Repositories: repos,
	}
}

func verificationTarget(repository string) githubReplyTarget {
	return githubReplyTarget{
		Version:     1,
		Kind:        "discussion_comment",
		Repository:  repository,
		SubjectType: "issue",
		Number:      42,
		SubjectID:   "123",
	}
}

func verificationOutboxItem(t *testing.T, account, status string, receipt *githubOutboxReceipt) githubOutboxItem {
	t.Helper()
	replyTarget, err := json.Marshal(verificationTarget("demo/project"))
	require.NoError(t, err)
	item := githubOutboxItem{
		Status:      status,
		Receipt:     receipt,
		ID:          "item",
		Source:      githubSource,
		AccountID:   account,
		ReplyTarget: replyTarget,
	}
	item.Content.Type = "markdown"
	item.Content.Data = json.RawMessage(`{"text":"Hello"}`)
	return item
}

func verificationAPI(origin string) *githubAPI {
	return newGitHubAPI(origin, "fixture", 5*time.Second)
}

func TestGitHubTriggerAccountIsolationReplay(t *testing.T) {
	const repo = "demo/project"
	ctx := t.Context()
	configA := verificationConfig(t, "1", repo)
	storeA, closeA, err := openGitHubStore(ctx, configA)
	require.NoError(t, err)
	closedA := false
	defer func() {
		if !closedA {
			closeA()
		}
	}()

	_, err = storeA.db.ExecContext(ctx, `INSERT INTO github_pending (account_id, repository, message_id, payload) VALUES ('1', ?, 'a-message', ?)`,
		repo, []byte(`{"operationId":"a-message"}`))
	require.NoError(t, err)
	pauseA := time.Now().Add(time.Hour).UTC()
	nextDeliveryA := time.Now().Add(time.Minute).UTC()
	_, err = storeA.db.ExecContext(ctx, `UPDATE github_rate_limit SET pause_until = ? WHERE account_id = '1'`, githubTimeValue(pauseA))
	require.NoError(t, err)
	_, err = storeA.db.ExecContext(ctx, `UPDATE github_repositories SET accepted = 7, duplicates = 2,
		delivery_failures = 1, last_delivery_error = 'core_unavailable', next_delivery_at = ?
		WHERE account_id = '1' AND name = ?`, githubTimeValue(nextDeliveryA), repo)
	require.NoError(t, err)
	target := verificationTarget(repo)
	require.NoError(t, storeA.saveOutboxEvidence("secret", githubOutboxEvidence{
		Target: target, Phase: githubOutboxSent, StartedAt: time.Now().UTC(), CommentID: 12,
		URL: "https://github.com/demo/project/issues/42#issuecomment-12",
	}))
	headA, err := storeA.pendingHead(repo)
	require.NoError(t, err)
	deliveryA, err := storeA.delivery(repo)
	require.NoError(t, err)
	closeA()
	closedA = true

	configB := configA
	configB.AccountID = "2"
	storeB, closeB, err := openGitHubStore(ctx, configB)
	require.NoError(t, err)
	statusB, err := storeB.readStatus(ctx)
	require.NoError(t, err)
	require.Equal(t, "2", statusB.AccountID)
	require.Zero(t, statusB.RateLimitedUntil, "account B read account A rate limit")
	require.Zero(t, statusB.Outbox)
	require.Zero(t, statusB.Repositories[repo].Accepted)
	require.Zero(t, statusB.Repositories[repo].Backlog)
	require.Zero(t, statusB.Repositories[repo].NextDeliveryAt)
	namesB, err := storeB.pendingRepositories()
	require.NoError(t, err)
	require.Empty(t, namesB)
	_, err = storeB.pendingHead(repo)
	require.ErrorIs(t, err, sql.ErrNoRows, "account B read account A pending delivery")
	pauseB, err := storeB.rateLimit()
	require.NoError(t, err)
	require.True(t, pauseB.IsZero())
	deliveryB, err := storeB.delivery(repo)
	require.NoError(t, err)
	require.Equal(t, githubDeliveryState{}, deliveryB)
	evidenceB, err := storeB.outboxEvidence("secret")
	require.NoError(t, err)
	require.Zero(t, evidenceB.Phase, "account B read account A outbox evidence")
	foundB, err := storeB.outboxDiscussion(repo, githubNotice{Number: 42})
	require.NoError(t, err)
	require.False(t, foundB)
	require.Error(t, storeB.finishDelivery(repo, githubDeliveryState{}, headA.sequence, ""))
	closeB()

	storeReopenedA, closeReopenedA, err := openGitHubStore(ctx, configA)
	require.NoError(t, err)
	t.Cleanup(closeReopenedA)
	statusA, err := storeReopenedA.readStatus(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 7, statusA.Repositories[repo].Accepted)
	require.Equal(t, githubOutboxStatus{Confirmed: 1}, statusA.Outbox)
	require.True(t, statusA.RateLimitedUntil.Equal(pauseA))
	headAfterA, err := storeReopenedA.pendingHead(repo)
	require.NoError(t, err)
	require.Equal(t, headA, headAfterA)
	deliveryAfterA, err := storeReopenedA.delivery(repo)
	require.NoError(t, err)
	require.Equal(t, deliveryA, deliveryAfterA)
	pauseAfterA, err := storeReopenedA.rateLimit()
	require.NoError(t, err)
	require.True(t, pauseAfterA.Equal(pauseA))
	evidenceAfterA, err := storeReopenedA.outboxEvidence("secret")
	require.NoError(t, err)
	require.Equal(t, githubOutboxSent, evidenceAfterA.Phase)
}

func TestGitHubTriggerDeliveryRetryReplay(t *testing.T) {
	const (
		repo1 = "demo/first"
		repo2 = "demo/second"
	)
	ctx := t.Context()
	config := verificationConfig(t, "1", repo1, repo2)
	store, closeDB, err := openGitHubStore(ctx, config)
	require.NoError(t, err)
	closed := false
	defer func() {
		if !closed {
			closeDB()
		}
	}()
	_, err = store.db.ExecContext(ctx, `INSERT INTO github_pending (account_id, repository, message_id, payload) VALUES
		('1', ?, 'first', ?), ('1', ?, 'second', ?)`,
		repo1, []byte(`{"operationId":"first"}`), repo2, []byte(`{"operationId":"second"}`))
	require.NoError(t, err)
	head1, err := store.pendingHead(repo1)
	require.NoError(t, err)
	head2, err := store.pendingHead(repo2)
	require.NoError(t, err)
	delivery1, err := store.delivery(repo1)
	require.NoError(t, err)
	delivery2, err := store.delivery(repo2)
	require.NoError(t, err)
	delivery1.DeliveryFailures = 1
	delivery1.LastDeliveryError = "core_unavailable"
	delivery1.NextDeliveryAt = time.Now().Add(time.Minute).UTC()
	require.NoError(t, store.writeGitHubDelivery(ctx, store.entities, repo1, delivery1))
	closeDB()
	closed = true

	reopened, closeReopened, err := openGitHubStore(ctx, config)
	require.NoError(t, err)
	t.Cleanup(closeReopened)
	reopenedHead1, err := reopened.pendingHead(repo1)
	require.NoError(t, err)
	require.Equal(t, head1, reopenedHead1)
	reopenedHead2, err := reopened.pendingHead(repo2)
	require.NoError(t, err)
	require.Equal(t, head2, reopenedHead2)
	reopenedDelivery1, err := reopened.delivery(repo1)
	require.NoError(t, err)
	require.Equal(t, delivery1, reopenedDelivery1)
	reopenedDelivery2, err := reopened.delivery(repo2)
	require.NoError(t, err)
	require.Equal(t, delivery2, reopenedDelivery2)
	err = reopened.finishDelivery(repo1, reopenedDelivery1, reopenedHead2.sequence, "")
	require.ErrorContains(t, err, "GitHub pending head changed", "cross-repository delivery was accepted")
	stillHead2, err := reopened.pendingHead(repo2)
	require.NoError(t, err)
	require.Equal(t, reopenedHead2, stillHead2)
	unchangedDelivery2, err := reopened.delivery(repo2)
	require.NoError(t, err)
	require.Equal(t, delivery2, unchangedDelivery2)
	done1 := reopenedDelivery1
	done1.Accepted = 1
	done1.DeliveryFailures = 0
	done1.LastDeliveryError = ""
	done1.NextDeliveryAt = time.Time{}
	require.NoError(t, reopened.finishDelivery(repo1, done1, reopenedHead1.sequence, ""))
	doneDelivery1, err := reopened.delivery(repo1)
	require.NoError(t, err)
	require.EqualValues(t, 1, doneDelivery1.Accepted)
	require.Zero(t, doneDelivery1.Backlog)
	require.Zero(t, doneDelivery1.DeliveryFailures)
	require.Empty(t, doneDelivery1.LastDeliveryError)
	require.True(t, doneDelivery1.NextDeliveryAt.IsZero())
	remainingHead2, err := reopened.pendingHead(repo2)
	require.NoError(t, err)
	require.Equal(t, reopenedHead2, remainingHead2)
	remainingDelivery2, err := reopened.delivery(repo2)
	require.NoError(t, err)
	require.Equal(t, delivery2, remainingDelivery2)
}

func TestGitHubTriggerOutboxRestartReplay(t *testing.T) {
	const repo = "demo/project"
	ctx := t.Context()
	config := verificationConfig(t, "1", repo)
	store, closeDB, err := openGitHubStore(ctx, config)
	require.NoError(t, err)
	target := verificationTarget(repo)
	require.NoError(t, store.saveOutboxEvidence("item", githubOutboxEvidence{
		Target: target, Phase: githubOutboxUnknown, StartedAt: time.Now().UTC(),
	}))
	closeDB()

	reopened, closeReopened, err := openGitHubStore(ctx, config)
	require.NoError(t, err)
	t.Cleanup(closeReopened)
	var posts atomic.Int32
	githubServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/demo/project/issues/42":
			_, _ = io.WriteString(w, `{"id":123,"number":42}`)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/demo/project/issues/42/comments":
			_, _ = io.WriteString(w, `[]`)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/demo/project/issues/42/comments":
			posts.Add(1)
			body, _ := io.ReadAll(r.Body)
			comment := githubOutboxComment{ID: 815, URL: "https://github.com/demo/project/issues/42#issuecomment-815", Body: string(body)}
			comment.User.ID = 1
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(comment)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(githubServer.Close)
	core := newVerificationCore(t)
	client, err := coreclient.New(core.server.URL, 5*time.Second, strings.Repeat("x", 32), githubSource, "1")
	require.NoError(t, err)
	adapter := githubTrigger{
		config: config, store: reopened, core: client,
		api: verificationAPI(githubServer.URL), log: json.NewEncoder(io.Discard),
	}
	item := verificationOutboxItem(t, "1", "pending", nil)
	require.NoError(t, adapter.deliverOutbox(ctx, item))
	require.Zero(t, posts.Load(), "outbox comment was posted again after restart")
	settlements := core.Settlements()
	require.Len(t, settlements, 1)
	require.Equal(t, "unknown", settlements[0].Result.Outcome)
	require.Equal(t, githubOutboxUnknownCode, settlements[0].Result.ErrorCode)
	evidence, err := reopened.outboxEvidence("item")
	require.NoError(t, err)
	require.Equal(t, githubOutboxUnknown, evidence.Phase)
}

func TestGitHubTriggerRateLimitRecoveryReplay(t *testing.T) {
	const repo = "demo/project"
	ctx := t.Context()
	config := verificationConfig(t, "1", repo)
	store, closeDB, err := openGitHubStore(ctx, config)
	require.NoError(t, err)
	var attempts atomic.Int32
	var created atomic.Int32
	githubServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/demo/project/issues/42":
			_, _ = io.WriteString(w, `{"id":123,"number":42}`)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/demo/project/issues/42/comments":
			_, _ = io.WriteString(w, `[]`)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/demo/project/issues/42/comments":
			body, _ := io.ReadAll(r.Body)
			if attempts.Add(1) == 1 {
				w.Header().Set("Retry-After", "2")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"message":"rate limited"}`)
				return
			}
			created.Add(1)
			var payload struct {
				Body string `json:"body"`
			}
			if err := json.Unmarshal(body, &payload); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			comment := githubOutboxComment{ID: 815, URL: "https://github.com/demo/project/issues/42#issuecomment-815", Body: payload.Body}
			comment.User.ID = 1
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(comment)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(githubServer.Close)
	core := newVerificationCore(t)
	client, err := coreclient.New(core.server.URL, 5*time.Second, strings.Repeat("x", 32), githubSource, "1")
	require.NoError(t, err)
	adapter := githubTrigger{
		config: config, store: store, core: client,
		api: verificationAPI(githubServer.URL), log: json.NewEncoder(io.Discard),
	}
	item := verificationOutboxItem(t, "1", "pending", nil)
	require.NoError(t, adapter.deliverOutbox(ctx, item))
	firstSettlements := core.Settlements()
	require.Len(t, firstSettlements, 1)
	require.Equal(t, "retryable_failure", firstSettlements[0].Result.Outcome, "rate-limited outbox delivery was dropped")
	require.Equal(t, errGitHubRateLimited.Error(), firstSettlements[0].Result.ErrorCode)
	require.Zero(t, created.Load())
	evidence, err := store.outboxEvidence("item")
	require.NoError(t, err)
	require.Equal(t, githubOutboxRetryable, evidence.Phase, "rate-limit retry evidence was dropped")
	persistedPause, err := store.rateLimit()
	require.NoError(t, err)
	require.True(t, persistedPause.After(time.Now()))
	closeDB()

	reopened, closeReopened, err := openGitHubStore(ctx, config)
	require.NoError(t, err)
	t.Cleanup(closeReopened)
	reloadedPause, err := reopened.rateLimit()
	require.NoError(t, err)
	require.True(t, reloadedPause.Equal(persistedPause))
	reloadedAPI := verificationAPI(githubServer.URL)
	reloadedAPI.pauseUntil = reloadedPause
	reopenedAdapter := githubTrigger{
		config: config, store: reopened, core: client,
		api: reloadedAPI, log: json.NewEncoder(io.Discard),
	}
	retryReceipt := &githubOutboxReceipt{ErrorCode: errGitHubRateLimited.Error(), RetryAt: time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)}
	pausedItem := verificationOutboxItem(t, "1", "failed", retryReceipt)
	require.NoError(t, reopenedAdapter.deliverOutbox(ctx, pausedItem))
	require.Len(t, core.Settlements(), 1)
	require.EqualValues(t, 1, attempts.Load())
	require.Zero(t, created.Load())

	past := time.Now().Add(-time.Second).UTC()
	_, err = reopened.db.ExecContext(ctx, `UPDATE github_rate_limit SET pause_until = ? WHERE account_id = '1'`, githubTimeValue(past))
	require.NoError(t, err)
	expiredPause, err := reopened.rateLimit()
	require.NoError(t, err)
	recoveredAPI := verificationAPI(githubServer.URL)
	recoveredAPI.pauseUntil = expiredPause
	recoveredAdapter := githubTrigger{
		config: config, store: reopened, core: client,
		api: recoveredAPI, log: json.NewEncoder(io.Discard),
	}
	recoveredItem := verificationOutboxItem(t, "1", "failed", &githubOutboxReceipt{
		ErrorCode: errGitHubRateLimited.Error(), RetryAt: past.Format(time.RFC3339Nano),
	})
	require.NoError(t, recoveredAdapter.deliverOutbox(ctx, recoveredItem))
	settlements := core.Settlements()
	require.Len(t, settlements, 2)
	require.Equal(t, "sent", settlements[1].Result.Outcome, "rate-limited outbox delivery was not recovered")
	require.EqualValues(t, 2, attempts.Load())
	require.EqualValues(t, 1, created.Load())
	recoveredEvidence, err := reopened.outboxEvidence("item")
	require.NoError(t, err)
	require.Equal(t, githubOutboxSent, recoveredEvidence.Phase)
}

func TestGitHubTriggerCredentialBindingReplay(t *testing.T) {
	const repo = "demo/project"
	ctx := t.Context()
	configB := verificationConfig(t, "2", repo)
	storeB, closeB, err := openGitHubStore(ctx, configB)
	require.NoError(t, err)
	t.Cleanup(closeB)
	_, err = storeB.db.ExecContext(ctx, `INSERT INTO github_pending (account_id, repository, message_id, payload) VALUES ('2', ?, 'b-message', ?)`,
		repo, []byte(`{"operationId":"b-message"}`))
	require.NoError(t, err)
	headB, err := storeB.pendingHead(repo)
	require.NoError(t, err)
	deliveryB, err := storeB.delivery(repo)
	require.NoError(t, err)
	core := newVerificationCore(t)
	oldCredential, err := coreclient.New(core.server.URL, 5*time.Second, strings.Repeat("x", 32), githubSource, "1")
	require.NoError(t, err)
	adapter := githubTrigger{
		config: githubConfig{AccountID: "1", DatabasePath: configB.DatabasePath, Repositories: configB.Repositories},
		store:  storeB,
		core:   oldCredential,
		log:    json.NewEncoder(io.Discard),
	}
	err = adapter.deliver(ctx, repo, deliveryB)
	require.Error(t, err, "old account credential wrote new account state")
	require.ErrorContains(t, err, "GitHub store identity mismatch")
	require.Empty(t, core.Submissions())
	unchangedHead, err := storeB.pendingHead(repo)
	require.NoError(t, err)
	require.Equal(t, headB, unchangedHead)
	unchangedDelivery, err := storeB.delivery(repo)
	require.NoError(t, err)
	require.Equal(t, deliveryB, unchangedDelivery)

	var posts atomic.Int32
	githubServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(githubServer.Close)
	staleAdapter := githubTrigger{
		config: configB, store: storeB, core: oldCredential,
		api: verificationAPI(githubServer.URL), log: json.NewEncoder(io.Discard),
	}
	outboxItem := verificationOutboxItem(t, "2", "pending", nil)
	err = staleAdapter.deliverOutbox(ctx, outboxItem)
	require.ErrorContains(t, err, "GitHub Core client identity mismatch", "old account credential was accepted")
	require.Zero(t, posts.Load())
	require.Empty(t, core.Settlements())
}
