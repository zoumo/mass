package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/zoumo/mass/superagent/triggers/internal/coreclient"
	"github.com/zoumo/mass/superagent/triggers/internal/trigger"
)

type githubTrigger struct {
	config       githubConfig
	api          *githubAPI
	core         *coreclient.Client
	store        githubStore
	interval     time.Duration
	log          *json.Encoder
	outboxNext   time.Time
	outboxCursor string
	outboxScans  map[string]githubOutboxScan
	discussions  map[githubDiscussionKey]*githubDiscussionScan
}

func runGitHub(ctx context.Context, c githubConfig, api *githubAPI, core *coreclient.Client, output io.Writer) error {
	store, closeDB, err := openGitHubStore(ctx, c)
	if err != nil {
		return err
	}
	defer closeDB()
	api.pauseUntil, err = store.rateLimit()
	if err != nil {
		return errors.New("cannot read GitHub rate limit state")
	}
	t := &githubTrigger{config: c, api: api, core: core, store: store, interval: time.Duration(c.PollSeconds) * time.Second, log: json.NewEncoder(output)}
	listener, err := new(net.ListenConfig).Listen(ctx, "tcp", githubStatusListen)
	if err != nil {
		return errors.New("cannot bind GitHub status listener")
	}
	server := &http.Server{ReadHeaderTimeout: 3 * time.Second, Handler: http.HandlerFunc(t.serveStatus)}
	defer server.Close()
	go func() { _ = server.Serve(listener) }()
	statusEndpoint := url.URL{Scheme: "http", Host: listener.Addr().String()}
	if err := t.log.Encode(map[string]string{"status": "starting", "statusEndpoint": statusEndpoint.String(), "source": githubSource}); err != nil {
		return err
	}
	for ctx.Err() == nil {
		if err := t.round(ctx); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
		case <-time.After(200 * time.Millisecond):
		}
	}
	return nil
}

func (t *githubTrigger) round(ctx context.Context) error {
	names, err := t.store.pendingRepositories()
	if err != nil {
		return errors.New("cannot read GitHub delivery repositories")
	}
	for _, name := range names {
		delivery, err := t.store.delivery(name)
		if err != nil {
			return errors.New("cannot read GitHub delivery state")
		}
		if !time.Now().Before(delivery.NextDeliveryAt) {
			if err := t.deliver(ctx, name, delivery); err != nil {
				return err
			}
		}
	}
	if err := t.pollNotifications(ctx); err != nil {
		return err
	}
	if err := t.pollReadbacks(ctx, "discussion", githubNoticePrefix); err != nil {
		return err
	}
	if err := t.pollReadbacks(ctx, "ci", githubTrackedPrefix); err != nil {
		return err
	}
	return t.pollOutbox(ctx)
}

func (t *githubTrigger) pollReadbacks(ctx context.Context, kind, prefix string) error {
	if ctx.Err() != nil || time.Now().Before(t.api.pauseUntil) {
		return nil //nolint:nilerr // Cancellation ends polling normally.
	}
	due, err := t.store.dueScopes(t.config, kind, prefix, time.Now())
	if err != nil {
		return errors.New("cannot read GitHub readback schedule")
	}
	for _, next := range due {
		if ctx.Err() != nil || time.Now().Before(t.api.pauseUntil) {
			return nil //nolint:nilerr // Cancellation ends polling normally.
		}
		repo, _ := t.config.repository(next.repository)
		if err := t.readBack(ctx, repo, next.scope); err != nil {
			return err
		}
	}
	return nil
}

func (t *githubTrigger) readBack(ctx context.Context, repo githubRepository, scope string) error {
	stream, err := t.store.stream(repo.Repository, scope)
	if err != nil {
		return errors.New("cannot read GitHub readback state")
	}
	if strings.HasPrefix(scope, githubNoticePrefix) {
		return t.readBackDiscussion(ctx, repo, scope, stream)
	}
	stream.Items, err = t.store.scopeItems(repo.Repository, scope)
	if err != nil {
		return errors.New("cannot read GitHub readback snapshots")
	}
	started := time.Now().UTC()
	items, pull, err := readGitHubTrackedPR(ctx, t.api, repo.Repository, &stream)
	if ctx.Err() != nil {
		if t.api.pauseUntil.After(started) {
			return t.finishPoll(ctx, repo.Repository, scope, stream, started, t.interval, ctx.Err())
		}
		return nil //nolint:nilerr // Cancellation ends polling normally.
	}
	if err != nil {
		return t.finishPoll(ctx, repo.Repository, scope, stream, started, t.interval, err)
	}
	var next time.Time
	if pull.State == "open" {
		next = time.Now().UTC().Add(t.interval)
	}
	return t.commitReadback(repo, scope, stream, started, next, items, pull)
}

func (t *githubTrigger) readBackDiscussion(ctx context.Context, repo githubRepository, scope string, stream githubStreamState) error {
	started := time.Now().UTC()
	stored, err := t.store.scopeItem(repo.Repository, scope, githubNoticeKey)
	if err != nil {
		return errors.New("cannot read GitHub readback snapshots")
	}
	var notice githubNotice
	if json.Unmarshal(stored.Data, &notice) != nil || notice.ID == "" || notice.Number <= 0 {
		return errors.New("invalid saved GitHub notification")
	}
	key := githubDiscussionKey{repository: repo.Repository, scope: scope}
	scan := t.discussions[key]
	if scan == nil || scan.notice.Number != notice.Number || scan.notice.Pull != notice.Pull {
		scan = &githubDiscussionScan{notice: notice}
		if t.discussions == nil {
			t.discussions = make(map[githubDiscussionKey]*githubDiscussionScan)
		}
		t.discussions[key] = scan
	}
	newerNotice := notice.UpdatedAt.After(scan.notice.UpdatedAt)
	budget := githubDiscussionBudget(githubDiscussionRequestsPerRound)
	if scan.object.Key == "" {
		previous, loadErr := t.store.scopeItem(repo.Repository, scope, githubObjectKey)
		if loadErr != nil {
			return errors.New("cannot read GitHub readback snapshots")
		}
		if err = budget.take(ctx); err == nil {
			object, pull, readErr := readGitHubNotifiedObject(ctx, t.api, repo, scan.notice, stream.EnabledAt, previous)
			if readErr == nil {
				scan.object, scan.pull = object, pull
			} else {
				delete(t.discussions, key)
				err = readErr
			}
		}
	}

	var discussion []githubObservation
	echoAccountID := ""
	if err == nil {
		err = scan.readPages(ctx, &budget, t.api, repo.Repository)
	}
	if err == nil && ctx.Err() == nil {
		stream.Items, err = t.store.scopeItems(repo.Repository, scope)
		if err != nil {
			return errors.New("cannot read GitHub readback snapshots")
		}
		protect := repo.repliesEnabled()
		if !protect {
			protect, err = t.store.outboxDiscussion(repo.Repository, scan.notice)
			if err != nil {
				return errors.New("cannot read GitHub Outbox discussion evidence")
			}
		}
		if protect {
			echoAccountID = t.config.AccountID
		}
		discussion, err = scan.discussion(ctx, &budget, t.api, repo.Repository, &stream, echoAccountID)
		if err != nil && !errors.Is(err, errGitHubDiscussionYield) && !errors.Is(err, errGitHubCommentAuthorUnconfirmed) {
			delete(t.discussions, key)
		}
	}
	if ctx.Err() != nil {
		if t.api.pauseUntil.After(started) {
			return t.finishPoll(ctx, repo.Repository, scope, stream, started, t.interval, ctx.Err())
		}
		return nil
	}
	if errors.Is(err, errGitHubDiscussionYield) {
		stream.NextAttemptAt = time.Now().UTC()
		if t.api.pauseUntil.After(stream.NextAttemptAt) {
			stream.NextAttemptAt = t.api.pauseUntil
		}
		if err := t.store.savePoll(repo.Repository, scope, stream, t.api.pauseUntil); err != nil {
			return errors.New("cannot persist GitHub poll state")
		}
		return nil
	}
	if err != nil {
		return t.finishPoll(ctx, repo.Repository, scope, stream, started, t.interval, err)
	}
	var next time.Time
	if newerNotice {
		next = time.Now().UTC()
	}
	items := githubNotificationObservations(scan.object, discussion, scan.notice, &stream, echoAccountID == "")
	if err := t.commitReadback(repo, scope, stream, started, next, items, scan.pull); err != nil {
		return err
	}
	delete(t.discussions, key)
	return nil
}

func (t *githubTrigger) commitReadback(repo githubRepository, scope string, stream githubStreamState, started, next time.Time,
	items []githubObservation, pull *githubPullRecord,
) error {
	stream.LastSuccessAt = started
	stream.LastError, stream.Failures = "", 0
	stream.Active = !next.IsZero()
	stream.NextAttemptAt = next
	queued, err := t.store.commitReadback(repo, scope, stream, items, t.api.pauseUntil, pull)
	if err != nil {
		return errors.New("cannot commit GitHub readback")
	}
	trigger.WriteDiagnostic(t.log, map[string]any{"event": "github_readback", "repository": repo.Repository, "scope": scope, "queued": queued})
	return nil
}

func (t *githubTrigger) finishPoll(ctx context.Context, repo, scope string, stream githubStreamState, started time.Time, interval time.Duration, pollErr error) error {
	// Persist a rate-limit response even when it interrupted a page or a readback.
	finished := time.Now().UTC()
	if pollErr == nil {
		stream.LastSuccessAt = started
		stream.LastError, stream.Failures = "", 0
		stream.NextAttemptAt = finished.Add(interval)
	} else if ctx.Err() == nil {
		stream.Failures++
		stream.LastError = pollErr.Error()
		backoff := githubBackoff(min(t.interval, time.Minute), stream.Failures, 15*time.Minute)
		if scope == githubInboxScope {
			backoff = max(backoff, interval)
		}
		stream.NextAttemptAt = finished.Add(backoff)
		trigger.WriteDiagnostic(t.log, map[string]string{"event": "github_poll_failed", "repository": repo, "scope": scope, "error": stream.LastError})
	}
	if t.api.pauseUntil.After(stream.NextAttemptAt) {
		stream.NextAttemptAt = t.api.pauseUntil
	}
	if err := t.store.savePoll(repo, scope, stream, t.api.pauseUntil); err != nil {
		return errors.New("cannot persist GitHub poll state")
	}
	return nil
}

func (t *githubTrigger) checkDeliveryIdentity() error {
	if !t.core.MatchesIdentity(githubSource, t.config.AccountID) {
		return errors.New("GitHub Core client identity mismatch")
	}
	return t.store.checkOwner(t.config.AccountID)
}

func (t *githubTrigger) deliver(ctx context.Context, name string, current githubDeliveryState) error {
	for n := 0; n < min(16, current.Backlog) && ctx.Err() == nil; n++ {
		item, err := t.store.pendingHead(name)
		if err != nil {
			return errors.New("cannot read GitHub pending head")
		}
		if err := t.checkDeliveryIdentity(); err != nil {
			return err
		}
		if item.accountID != t.store.accountID {
			return errors.New("GitHub pending owner mismatch")
		}
		result := t.core.SubmitPayload(ctx, item.payload)
		if ctx.Err() != nil {
			return nil //nolint:nilerr // Cancellation ends polling normally.
		}
		// Core admits these fixed-identity GitHub submissions by content.
		// All other failures may affect the endpoint, credentials, or receipt.
		rejected := !result.Retry && (result.Code == "conflict" || result.Code == "invalid_argument")
		if result.Code != "" && !rejected {
			current.LastDeliveryError = result.Code
			current.DeliveryFailures++
			base := time.Second
			if !result.Retry {
				base = time.Minute
			}
			current.NextDeliveryAt = time.Now().UTC().Add(githubBackoff(base, current.DeliveryFailures, 15*time.Minute))
			if err := t.store.writeGitHubDelivery(ctx, t.store.entities, name, current); err != nil {
				return errors.New("cannot persist GitHub delivery retry")
			}
			trigger.WriteDiagnostic(t.log, map[string]string{"event": "github_delivery_failed", "repository": name, "error": result.Code})
			return nil
		}
		if !rejected {
			current.Accepted++
			if result.Receipt.Duplicate || result.Receipt.Status == "duplicate" {
				current.Duplicates++
			}
			current.LastReceipt = result.Receipt
		}
		current.LastDeliveryError = ""
		current.NextDeliveryAt = time.Time{}
		current.DeliveryFailures = 0
		if err := t.store.finishDelivery(name, current, item.sequence, result.Code); err != nil {
			return errors.New("cannot persist GitHub delivery result")
		}
		if rejected {
			trigger.WriteDiagnostic(t.log, map[string]any{"event": "github_message_rejected", "repository": name, "sequence": item.sequence, "error": result.Code})
			continue
		}
		trigger.WriteDiagnostic(t.log, map[string]string{"event": "github_message_accepted", "repository": name, "messageId": result.Receipt.MessageID, "status": result.Receipt.Status})
	}
	return nil
}

func githubBackoff(base time.Duration, failures int, limit time.Duration) time.Duration {
	return max(base, min(limit, base*time.Duration(1<<min(failures-1, 8))))
}

type githubStatus struct {
	Source           string                            `json:"source"`
	AccountID        string                            `json:"accountId"`
	RateLimitedUntil time.Time                         `json:"rateLimitedUntil,omitzero"`
	Notifications    githubStreamStatus                `json:"notifications"`
	Outbox           githubOutboxStatus                `json:"outbox"`
	Repositories     map[string]githubRepositoryStatus `json:"repositories"`
}

type githubRepositoryStatus struct {
	Streams           map[string]githubStreamStatus `json:"streams"`
	PendingReadbacks  int                           `json:"pendingReadbacks"`
	Backlog           int                           `json:"backlog"`
	Accepted          uint64                        `json:"accepted"`
	Duplicates        uint64                        `json:"duplicates"`
	LastReceipt       coreclient.Receipt            `json:"lastReceipt,omitzero"`
	LastDeliveryError string                        `json:"lastDeliveryError,omitempty"`
	NextDeliveryAt    time.Time                     `json:"nextDeliveryAt,omitzero"`
}

type githubStreamStatus struct {
	State         string            `json:"state"`
	Items         int               `json:"items"`
	LastSuccessAt time.Time         `json:"lastSuccessAt,omitzero"`
	NextAttemptAt time.Time         `json:"nextAttemptAt,omitzero"`
	CI            *githubCISnapshot `json:"ci,omitempty"`
	HeadSHA       string            `json:"headSha,omitempty"`
	TestMergeSHA  string            `json:"testMergeSha,omitempty"`
	LastError     string            `json:"lastError,omitempty"`
}

func githubStreamStatusFor(v githubStreamState) githubStreamStatus {
	state := "ready"
	if !v.Active {
		state = "inactive"
	} else if v.LastError != "" {
		state = "stale"
	} else if v.LastSuccessAt.IsZero() {
		state = "starting"
	}
	return githubStreamStatus{State: state, Items: v.ItemCount, LastSuccessAt: v.LastSuccessAt, NextAttemptAt: v.NextAttemptAt, LastError: v.LastError}
}

func (t *githubTrigger) serveStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.URL.Path != "/status" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	status, err := t.store.readStatus(r.Context(), t.config)
	if err != nil {
		http.Error(w, "GitHub status unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	trigger.WriteDiagnostic(json.NewEncoder(w), status)
}

func Status(ctx context.Context, endpoint string, output io.Writer) error {
	if err := trigger.ValidateStatusEndpoint(endpoint); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(endpoint, "/")+"/status", http.NoBody)
	if err != nil {
		return errors.New("invalid GitHub status request")
	}
	response, err := trigger.HTTPClient(3 * time.Second).Do(req)
	if err != nil {
		return errors.New("GitHub status unavailable")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("GitHub status HTTP %d", response.StatusCode)
	}
	var s githubStatus
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&s); err != nil || s.Source != githubSource || s.Repositories == nil || s.Notifications.State == "" {
		return errors.New("invalid GitHub status response")
	}
	return json.NewEncoder(output).Encode(s)
}
