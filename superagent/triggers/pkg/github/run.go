package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/zoumo/mass/superagent/triggers/internal/coreclient"
	"github.com/zoumo/mass/superagent/triggers/internal/trigger"
	"github.com/zoumo/mass/superagent/triggers/pkg/managed"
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

func runGitHub(ctx context.Context, c githubConfig, api *githubAPI, core *coreclient.Client, output io.Writer, control *managed.Control) (runErr error) {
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
	server, closeServer := control.Server(http.HandlerFunc(t.serveStatus), func() bool { return true })
	defer func() {
		if err := closeServer(context.WithoutCancel(ctx)); err != nil {
			runErr = errors.Join(runErr, err)
		}
	}()
	go func() { _ = server.Serve(listener) }()
	statusEndpoint := url.URL{Scheme: "http", Host: listener.Addr().String()}
	if control != nil {
		if err := control.Publish(output, statusEndpoint.String(), "ready"); err != nil {
			return err
		}
	} else if err := t.log.Encode(map[string]string{"status": "starting", "statusEndpoint": statusEndpoint.String(), "source": githubSource}); err != nil {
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
	if !stream.Active {
		return nil
	}
	if strings.HasPrefix(scope, githubNoticePrefix) {
		return t.readBackDiscussion(ctx, repo, scope, stream)
	}
	stream.Items, err = t.store.scopeItems(repo.Repository, scope)
	if err != nil {
		return errors.New("cannot read GitHub readback snapshots")
	}
	if !t.config.LabelFilterEnabled {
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
	return t.readBackTrackedPR(ctx, repo, scope, stream)
}

func (t *githubTrigger) readBackDiscussion(ctx context.Context, repo githubRepository, scope string, stream githubStreamState) error {
	if !t.config.LabelFilterEnabled {
		return t.readBackDiscussionLegacy(ctx, repo, scope, stream)
	}
	return t.readBackDiscussionFiltered(ctx, repo, scope, stream)
}

func (t *githubTrigger) readBackDiscussionLegacy(ctx context.Context, repo githubRepository, scope string, stream githubStreamState) error {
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
				if object.Meta["state"] != "open" {
					delete(t.discussions, key)
					stream.Items = map[string]githubRecord{githubObjectKey: previous}
					return t.commitReadback(repo, scope, stream, started, time.Time{},
						[]githubObservation{stripGitHubObservationKind(object)}, pull)
				}
				if pull != nil {
					if err := t.store.registerGitHubPull(repo.Repository, *pull, stream.EnabledAt); err != nil {
						return errors.New("cannot register GitHub PR CI tracking")
					}
				}
				scan.object = object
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
		t.discardGitHubDiscussionScanOnFailure(key, err)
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
	if err := t.commitReadback(repo, scope, stream, started, next, items, nil); err != nil {
		return err
	}
	delete(t.discussions, key)
	return nil
}

func (t *githubTrigger) readBackDiscussionFiltered(ctx context.Context, repo githubRepository, scope string, stream githubStreamState) error {
	stored, err := t.store.scopeItem(repo.Repository, scope, githubNoticeKey)
	if err != nil {
		return errors.New("cannot read GitHub readback snapshots")
	}
	var notice githubNotice
	if json.Unmarshal(stored.Data, &notice) != nil || notice.ID == "" || notice.Number <= 0 {
		return errors.New("invalid saved GitHub notification")
	}
	kind := githubObjectIssueKind
	if notice.Pull {
		kind = githubObjectPullKind
	}
	object := githubObjectID{Kind: kind, Repository: repo.Repository, Number: notice.Number}
	if !object.valid() {
		return errors.New("invalid saved GitHub notification object")
	}
	return t.reconcileGitHubDiscussion(ctx, repo, object, scope, stream, notice)
}

func (t *githubTrigger) reconcileGitHubDiscussion(ctx context.Context, repo githubRepository, object githubObjectID,
	scope string, stream githubStreamState, notice githubNotice,
) error {
	started := time.Now().UTC()
	fromNotice := notice.ID != ""
	state, err := t.store.loadGitHubObject(repo.Repository, object)
	if err != nil {
		return errors.New("cannot read GitHub object state")
	}
	if !fromNotice && (!state.Policy.BaselineNeeded || object.Kind != githubObjectIssueKind) {
		return nil
	}
	key := githubDiscussionKey{repository: repo.Repository, scope: scope}
	scan := t.discussions[key]
	if scan != nil && (scan.notice.Number != notice.Number || scan.notice.Pull != notice.Pull ||
		!scan.policy.sameDiscussionPolicy(state.Policy)) {
		scan = nil
	}
	reuse := scan != nil && scan.policy.Revision == state.Policy.Revision
	var observation githubObservation
	var pullRecord *githubPullRecord
	var labels []string
	var objectState string
	budget := githubDiscussionBudget(githubDiscussionRequestsPerRound)
	if reuse {
		observation, pullRecord = scan.object, scan.pull
		labels, objectState = scan.labels, scan.objectState
	} else {
		if err := budget.take(ctx); err != nil {
			return nil //nolint:nilerr // A yielded budget stops this poll cycle.
		}
		observation, pullRecord, labels, objectState, err = t.readGitHubObjectDetail(
			ctx, repo, object, state.Items[githubObjectKey], stream.EnabledAt,
		)
		if ctx.Err() != nil {
			return nil //nolint:nilerr // Cancellation ends polling normally.
		}
		if err != nil {
			delete(t.discussions, key)
			if err := t.recordGitHubObjectReadFailure(repo, object, state, started, err); err != nil {
				return err
			}
			if !fromNotice {
				return nil
			}
			return t.finishPoll(ctx, repo.Repository, scope, stream, started, t.interval, err)
		}
		if scan != nil && githubLabelsChanged(scan.labels, labels) {
			scan = nil
		}
	}
	checked := time.Now().UTC()
	next, mode := applyGitHubPolicyObservation(githubPolicyFromState(state), githubPolicyObservation{
		Kind: object.Kind, Number: object.Number, Labels: labels, ObjectState: objectState,
		ReadStartedAt: started, CheckedAt: checked,
	}, "")
	if mode == githubPolicyModeBlocked {
		delete(t.discussions, key)
		delete(t.discussions, githubDiscussionKey{repository: repo.Repository, scope: object.scope()})
		next.LabelChangePending = false
		watch := githubWatchStream(state.Stream, started, checked, t.interval, nil, false)
		notifyDone := githubNotificationCompleteStream(stream, started)
		scopeWrite := githubObjectScopeWrite{
			Repository: repo.Repository, Scope: object.scope(), Stream: watch,
			Observations: []githubObservation{stripGitHubObservationKind(observation)},
		}
		scopeWrite.Stream.Items = state.Items
		scopes := []githubObjectScopeWrite{scopeWrite}
		if fromNotice {
			scopes = append(scopes, githubObjectScopeWrite{
				Repository: repo.Repository, Scope: scope, Stream: notifyDone, Aux: true,
			})
		}
		err := t.store.commitGitHubObject(githubObjectCommit{
			Repository: repo, Object: object, ExpectedPolicy: state.Policy.Revision,
			Policy: next, Watch: &watch, Scopes: scopes,
			SettlePending: true, RejectCode: githubObjectRejectCode(next),
			StopTracking: notice.Pull,
			PauseUntil:   t.api.pauseUntil, EnabledAt: stream.EnabledAt,
		})
		return ignoredGitHubObjectConflict(err)
	}
	if pullRecord != nil && scan == nil || mode == githubPolicyModeRecover && state.Policy.State != githubPolicyRecovering {
		delete(t.discussions, key)
		scan = nil
		watch := githubWatchStream(state.Stream, started, checked, t.interval, nil, false)
		watch.NextAttemptAt = time.Time{}
		err := t.store.commitGitHubObject(githubObjectCommit{
			Repository: repo, Object: object, ExpectedPolicy: state.Policy.Revision,
			Policy: next, Watch: &watch, TrackPull: pullRecord,
			PauseUntil: t.api.pauseUntil, EnabledAt: stream.EnabledAt,
		})
		if err != nil {
			return ignoredGitHubObjectConflict(err)
		}
		state, err = t.store.loadGitHubObject(repo.Repository, object)
		if err != nil {
			return errors.New("cannot reload GitHub object admission state")
		}
		next = state.Policy
		started = time.Now().UTC()
		next.ReadStartedAt = started
	}
	newerNotice := false
	if scan == nil || scan.notice.Number != notice.Number || scan.notice.Pull != notice.Pull {
		scan = &githubDiscussionScan{notice: notice}
		if t.discussions == nil {
			t.discussions = make(map[githubDiscussionKey]*githubDiscussionScan)
		}
		t.discussions[key] = scan
	} else {
		newerNotice = notice.UpdatedAt.After(scan.notice.UpdatedAt)
	}
	scan.object, scan.pull = observation, pullRecord
	scan.policy, scan.labels, scan.objectState = state.Policy, labels, objectState
	err = scan.readPages(ctx, &budget, t.api, repo.Repository)
	t.discardGitHubDiscussionScanOnFailure(key, err)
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
	discussionState := state.Stream
	discussionState.EnabledAt = stream.EnabledAt
	discussionState.Items = state.Items
	protect := fromNotice && repo.repliesEnabled()
	if fromNotice && !protect {
		protect, err = t.store.outboxObjectDiscussion(repo.Repository, object)
		if err != nil {
			return errors.New("cannot read GitHub Outbox object evidence")
		}
	}
	echoAccountID := ""
	if protect {
		echoAccountID = t.config.AccountID
	}
	discussion, err := scan.discussion(ctx, &budget, t.api, repo.Repository, &discussionState, echoAccountID)
	if err != nil {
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
		t.discardGitHubDiscussionScanOnFailure(key, err)
		if ctx.Err() != nil {
			return nil //nolint:nilerr // Cancellation ends polling normally.
		}
		return t.finishPoll(ctx, repo.Repository, scope, stream, started, t.interval, err)
	}
	delete(t.discussions, key)
	checked = time.Now().UTC()
	next.CheckedAt = checked
	next.LastAttemptAt = checked
	labelsChanged := state.consumeGitHubLabelChange(labels, &next)
	observations := make([]githubObservation, 0, 1+len(discussion))
	switch mode {
	case githubPolicyModeAdmit:
		for i := range discussion {
			discussion[i] = stripGitHubObservationKind(discussion[i])
		}
		observation.Kind = "opened"
		observation.Body += githubHistoricalDiscussion(discussion)
		next.Admitted = true
		next.EverFollowed = true
		observations = append(observations, observation)
		observations = append(observations, discussion...)
		next.recordGitHubEvents(observations)
	case githubPolicyModeSilentBaseline:
		observations = append(observations, stripGitHubObservationKind(observation))
		for i := range discussion {
			discussion[i] = stripGitHubObservationKind(discussion[i])
		}
		next.BaselineNeeded = false
		next.Suspended = false
		delete(t.discussions, githubDiscussionKey{repository: repo.Repository, scope: object.scope()})
		observations = append(observations, discussion...)
		next.markGitHubBaseline(checked, observations)
	case githubPolicyModeRecover:
		observations = append(observations, stripGitHubObservationKind(observation))
		for i := range discussion {
			discussion[i] = stripGitHubObservationKind(discussion[i])
		}
		observations = append(observations, discussion...)
		next.State = githubPolicyFollow
		next.Reason = ""
		next.Suspended = false
		next.Recovery.CompletedAt = checked
		next.markGitHubBaseline(checked, observations)
	case githubPolicyModeFollow:
		if observation.Kind != "" && len(state.Items[githubObjectKey].Data) == 0 {
			observation.Body += githubHistoricalDiscussion(discussion)
		}
		observations = append(observations, observation)
		observations = append(observations, discussion...)
		next.recordGitHubEvents(observations)
		hasChange := false
		for _, item := range observations {
			if item.Kind != "" {
				hasChange = true
				break
			}
		}
		fallbackKey := "event/" + notice.ID
		fallbackRecord, hasFallback := state.Items[fallbackKey]
		seenFallback := hasFallback && !fallbackRecord.UpdatedAt.Before(notice.UpdatedAt)
		newerThreadVersion := hasFallback && fallbackRecord.UpdatedAt.Before(notice.UpdatedAt) &&
			!next.coversGitHubRevision(notice.UpdatedAt)
		if labelsChanged {
			next.markGitHubBaseline(checked, observations)
		}
		late := next.Recovery != nil && !next.Recovery.CompletedAt.IsZero() &&
			!notice.UpdatedAt.After(next.Recovery.CompletedAt)
		if !hasChange && !seenFallback && !late && echoAccountID == "" &&
			(!next.coversGitHubRevision(observation.UpdatedAt) || newerThreadVersion) && !labelsChanged {
			fallback := stripGitHubObservationKind(observation)
			fallback.Key = fallbackKey
			fallback.UpdatedAt, fallback.At = notice.UpdatedAt, notice.UpdatedAt
			fallback.Kind = "notification_received"
			fallback.Title += "\nGitHub notification reason: " + notice.Reason
			fallback.Body += githubHistoricalDiscussion(discussion)
			fallback.SourceEventID = "github:notification:" + notice.ID + ":" + notice.UpdatedAt.UTC().Format(time.RFC3339Nano)
			fallback.Meta = make(map[string]any, len(observation.Meta)+3)
			maps.Copy(fallback.Meta, observation.Meta)
			fallback.Meta["notificationThreadId"] = notice.ID
			fallback.Meta["notificationReason"] = notice.Reason
			fallback.Meta["notificationUpdatedAt"] = notice.UpdatedAt
			fallback.Data = json.RawMessage("null")
			fallback.ReplyTarget = nil
			observations = append(observations, fallback)
		}
		next.recordGitHubEvents(observations)
	}
	watch := githubWatchStream(state.Stream, started, checked, t.interval, nil, false)
	if fromNotice {
		for i := range observations {
			observations[i] = observations[i].withNoticeContext(notice)
		}
	}
	scopeWrite := githubObjectScopeWrite{
		Repository: repo.Repository, Scope: object.scope(), Stream: watch, Observations: observations,
	}
	scopeWrite.Stream.Items = state.Items
	commit := githubObjectCommit{
		Repository: repo, Object: object, ExpectedPolicy: state.Policy.Revision,
		Policy: next, Watch: &watch, Scopes: []githubObjectScopeWrite{scopeWrite},
		PauseUntil: t.api.pauseUntil, EnabledAt: stream.EnabledAt,
	}
	if !fromNotice {
		return ignoredGitHubObjectConflict(t.store.commitGitHubObject(commit))
	}
	notifyDone := githubNotificationCompleteStream(stream, started)
	if newerNotice {
		notifyDone.Active = true
		notifyDone.NextAttemptAt = time.Now().UTC()
	}
	if notifyDone.Active && t.api.pauseUntil.After(notifyDone.NextAttemptAt) {
		notifyDone.NextAttemptAt = t.api.pauseUntil
	}
	notificationItems, err := t.store.scopeItems(repo.Repository, scope)
	if err != nil {
		return errors.New("cannot read GitHub notification snapshots")
	}
	notificationWrite := githubObjectScopeWrite{
		Repository: repo.Repository, Scope: scope, Stream: notifyDone, Aux: true,
	}
	notificationWrite.Stream.Items = notificationItems
	for _, item := range observations {
		notificationWrite.Observations = append(notificationWrite.Observations, stripGitHubObservationKind(item))
	}
	commit.Scopes = append(commit.Scopes, notificationWrite)
	err = t.store.commitGitHubObject(commit)
	if errors.Is(err, errGitHubObjectConflict) || errors.Is(err, errGitHubObjectStale) {
		return nil
	}
	if err != nil {
		return errors.New("cannot commit GitHub notification read")
	}
	return nil
}

func githubNotificationCompleteStream(stream githubStreamState, started time.Time) githubStreamState {
	stream.Active = false
	stream.LastSuccessAt = started
	stream.NextAttemptAt = time.Time{}
	stream.LastError = ""
	stream.Failures = 0
	return stream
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
		backoff := githubBackoff(min(t.interval, time.Minute), stream.Failures)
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
	if !t.config.LabelFilterEnabled {
		return t.deliverLegacy(ctx, name, current)
	}
	return t.deliverFiltered(ctx, name, current)
}

func (t *githubTrigger) deliverLegacy(ctx context.Context, name string, current githubDeliveryState) error {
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
		rejected := !result.Retry && (result.Code == "conflict" || result.Code == "invalid_argument" || result.Code == "request_too_large")
		if result.Code != "" && !rejected {
			current.LastDeliveryError = result.Code
			current.DeliveryFailures++
			base := time.Second
			if !result.Retry {
				base = time.Minute
			}
			current.NextDeliveryAt = time.Now().UTC().Add(githubBackoff(base, current.DeliveryFailures))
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

func (t *githubTrigger) deliverFiltered(ctx context.Context, name string, current githubDeliveryState) error {
	items, err := t.store.pendingItems(name)
	if err != nil {
		return errors.New("cannot read GitHub pending queue")
	}
	if err := t.checkDeliveryIdentity(); err != nil {
		return err
	}
	type pendingObject struct {
		object githubObjectID
		item   githubPendingItem
		isCI   bool
	}
	var queue []pendingObject
	var invalid []int64
	for _, item := range items {
		var submission coreclient.TriggerSubmission
		if json.Unmarshal(item.payload, &submission) != nil {
			invalid = append(invalid, item.sequence)
			continue
		}
		object, ok := githubSubmissionObject(name, submission)
		if !ok {
			invalid = append(invalid, item.sequence)
			continue
		}
		queue = append(queue, pendingObject{
			object: object, item: item, isCI: object.Kind == githubObjectPullKind && githubQueuedCI(submission.Message.Meta),
		})
	}
	if err := t.store.rejectPending(name, invalid, "github_object_unverified"); err != nil {
		return errors.New("cannot reject unidentified GitHub pending messages")
	}
	repo, ok := t.config.repository(name)
	if !ok {
		repo = githubRepository{Repository: name}
	}
	limit := min(16, len(items))
	submissions := 0
	deferred := make(map[githubObjectID]bool)
	for _, queued := range queue {
		if submissions >= limit {
			break
		}
		if ctx.Err() != nil {
			return nil //nolint:nilerr // Cancellation ends polling normally.
		}
		if deferred[queued.object] {
			continue
		}
		if !t.githubObjectDeliveryDue(repo, queued.object, queued.isCI) {
			continue
		}
		policy, err := t.verifyGitHubObjectDelivery(ctx, repo, queued.object, true)
		if errors.Is(err, errGitHubDeliveryDeferred) {
			deferred[queued.object] = true
			continue
		}
		if err != nil {
			return err
		}
		if !policy.allowsQueuedDelivery(queued.isCI) {
			deferred[queued.object] = !policy.allowsQueuedDelivery(true)
			continue
		}
		if queued.item.accountID != t.store.accountID {
			return errors.New("GitHub pending owner mismatch")
		}
		submissions++
		result := t.core.SubmitPayload(ctx, queued.item.payload)
		if ctx.Err() != nil {
			return nil //nolint:nilerr // Cancellation ends polling normally.
		}
		// Core admits these fixed-identity GitHub submissions by content.
		// All other failures may affect the endpoint, credentials, or receipt.
		rejected := !result.Retry && (result.Code == "conflict" || result.Code == "invalid_argument" || result.Code == "request_too_large")
		if result.Code != "" && !rejected {
			current.LastDeliveryError = result.Code
			current.DeliveryFailures++
			base := time.Second
			if !result.Retry {
				base = time.Minute
			}
			current.NextDeliveryAt = time.Now().UTC().Add(githubBackoff(base, current.DeliveryFailures))
			if err := t.store.writeGitHubDelivery(ctx, t.store.entities, name, current); err != nil {
				return errors.New("cannot persist GitHub delivery retry")
			}
			if err := t.store.recordGitHubObjectInFlight(name, queued.object, "unknown", result.Code); err != nil {
				return errors.New("cannot persist GitHub object in-flight result")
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
		outcome, lastError := "accepted", ""
		if rejected {
			outcome, lastError = "rejected", result.Code
		} else if result.Receipt.Duplicate || result.Receipt.Status == "duplicate" {
			outcome = "duplicate"
		}
		if err := t.store.finishDeliveryForObject(name, queued.object, current, queued.item.sequence, result.Code, outcome, lastError); err != nil {
			return errors.New("cannot persist GitHub delivery result")
		}
		if rejected {
			trigger.WriteDiagnostic(t.log, map[string]any{"event": "github_message_rejected", "repository": name, "sequence": queued.item.sequence, "error": result.Code})
			continue
		}
		trigger.WriteDiagnostic(t.log, map[string]string{"event": "github_message_accepted", "repository": name, "messageId": result.Receipt.MessageID, "status": result.Receipt.Status})
	}
	return nil
}

func (t *githubTrigger) githubObjectDeliveryDue(repo githubRepository, object githubObjectID, isCI bool) bool {
	state, err := t.store.loadGitHubObject(repo.Repository, object)
	if err != nil || !state.PolicyPresent {
		return true
	}
	if state.Policy.allowsQueuedDelivery(isCI) {
		return true
	}
	return state.Stream.NextAttemptAt.IsZero() || !time.Now().UTC().Before(state.Stream.NextAttemptAt)
}

func githubBackoff(base time.Duration, failures int) time.Duration {
	return max(base, min(15*time.Minute, base*time.Duration(1<<min(failures-1, 8))))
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
	Objects           map[string]githubObjectStatus `json:"objects,omitempty"`
	PendingReadbacks  int                           `json:"pendingReadbacks"`
	Backlog           int                           `json:"backlog"`
	Accepted          uint64                        `json:"accepted"`
	Duplicates        uint64                        `json:"duplicates"`
	LastReceipt       coreclient.Receipt            `json:"lastReceipt,omitzero"`
	LastDeliveryError string                        `json:"lastDeliveryError,omitempty"`
	NextDeliveryAt    time.Time                     `json:"nextDeliveryAt,omitzero"`
}

type githubObjectStatus struct {
	Kind          string                `json:"kind"`
	Number        int                   `json:"number"`
	State         string                `json:"state"`
	Reason        string                `json:"reason,omitempty"`
	Labels        []string              `json:"labels,omitempty"`
	CheckedAt     time.Time             `json:"checkedAt,omitzero"`
	LastAttemptAt time.Time             `json:"lastAttemptAt,omitzero"`
	LastError     string                `json:"lastError,omitempty"`
	InFlight      string                `json:"inFlight,omitempty"`
	Recovery      *githubPolicyRecovery `json:"recovery,omitempty"`
	NextAttemptAt time.Time             `json:"nextAttemptAt,omitzero"`
	ReadbackState string                `json:"readbackState,omitempty"`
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
	status, err := t.store.readStatus(r.Context())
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
