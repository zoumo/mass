package github

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
)

func githubPolicyFromState(state githubObjectState) *githubPolicyRecord {
	if !state.PolicyPresent {
		return nil
	}
	policy := state.Policy
	return &policy
}

func githubObjectObservation(repo githubRepository, object githubObjectID, nativeID int64, title, body, state string,
	created, updated time.Time, labels []string, previous githubRecord, pull *githubPull, enabled time.Time,
) (githubObservation, *githubPullRecord, error) {
	collection := "issues"
	objectType, shortKind, subjectType := "issue", "Issue", "issue"
	if object.Kind == githubObjectPullKind {
		collection, objectType, shortKind, subjectType = "pull", "pull_request", "PR", "pull_request"
	}
	observation := githubObservation{
		Key: githubObjectKey, URL: githubObjectURL(repo.Repository, collection, object.Number),
		Body: body, UpdatedAt: updated, At: updated,
	}
	observation.ThreadID = observation.URL
	subjectID := strconv.FormatInt(nativeID, 10)
	observation.Meta = map[string]any{
		"objectType": objectType, "objectId": subjectID, "number": object.Number,
		"state": strings.ToLower(state), "labels": sortGitHubLabels(labels),
	}
	if repo.repliesEnabled() {
		observation.ReplyTarget = &githubReplyTarget{
			Version: 1, Kind: "discussion_comment", Repository: repo.Repository,
			SubjectType: subjectType, Number: object.Number, SubjectID: subjectID,
		}
	}
	var changes []string
	var data []byte
	var pullRecord *githubPullRecord
	if pull != nil {
		var old githubPullRecord
		if len(previous.Data) != 0 && json.Unmarshal(previous.Data, &old) != nil {
			return githubObservation{}, nil, errors.New("invalid saved GitHub pull record")
		}
		current := pull.record(old)
		changes = githubPullChanges(enabled, pull.CreatedAt, old, current)
		var err error
		data, err = json.Marshal(current)
		if err != nil {
			return githubObservation{}, nil, err
		}
		pullRecord = &current
	} else {
		var old githubObjectRecord
		if len(previous.Data) != 0 && json.Unmarshal(previous.Data, &old) != nil {
			return githubObservation{}, nil, errors.New("invalid saved GitHub issue record")
		}
		current := githubObjectRecordFor(githubDatabaseID(nativeID), state, title, body)
		if old.ID != 0 && old.ID != current.ID {
			return githubObservation{}, nil, errors.New("github_issue_identity_changed")
		}
		changes = githubObjectChanges(enabled, created, old, current)
		var err error
		data, err = json.Marshal(current)
		if err != nil {
			return githubObservation{}, nil, err
		}
	}
	observation.Data = data
	changeText := ""
	if len(changes) > 0 {
		observation.Kind = changes[0]
		observation.Meta["changes"] = changes
		changeText = " " + strings.Join(changes, ", ")
	}
	observation.Title = "GitHub " + shortKind + " " + repo.Repository + "#" + strconv.Itoa(object.Number) + changeText + "\n" + title
	return observation, pullRecord, nil
}

func (t *githubTrigger) readGitHubObjectDetail(ctx context.Context, repo githubRepository, object githubObjectID,
	previous githubRecord, enabled time.Time,
) (githubObservation, *githubPullRecord, []string, string, error) {
	if object.Kind == githubObjectPullKind {
		var old githubPullRecord
		if len(previous.Data) != 0 && json.Unmarshal(previous.Data, &old) != nil {
			return githubObservation{}, nil, nil, "", errors.New("invalid saved GitHub pull record")
		}
		pull, labels, err := readGitHubPullForPolicy(ctx, t.api, repo.Repository, object.Number, old.ID)
		if err != nil {
			return githubObservation{}, nil, nil, "", err
		}
		observation, record, err := githubObjectObservation(repo, object, int64(pull.ID), pull.Title, pull.Body,
			pull.State, pull.CreatedAt, pull.UpdatedAt, labels, previous, &pull, enabled)
		return observation, record, labels, strings.ToLower(pull.State), err
	}
	issue, labels, err := readGitHubIssueForPolicy(ctx, t.api, repo.Repository, object.Number)
	if err != nil {
		return githubObservation{}, nil, nil, "", err
	}
	observation, record, err := githubObjectObservation(repo, object, int64(issue.ID), issue.Title, issue.Body,
		issue.State, issue.CreatedAt, issue.UpdatedAt, labels, previous, nil, enabled)
	return observation, record, labels, strings.ToLower(issue.State), err
}

func (t *githubTrigger) recordGitHubObjectReadFailure(repo githubRepository, object githubObjectID,
	state githubObjectState, started time.Time, readErr error,
) error {
	finished := time.Now().UTC()
	observation := githubPolicyObservation{
		Kind: object.Kind, Number: object.Number, ReadStartedAt: started, CheckedAt: finished,
	}
	policy, _ := applyGitHubPolicyObservation(githubPolicyFromState(state), observation, readErr.Error())
	stream := githubWatchStream(state.Stream, started, finished, t.interval, readErr, true)
	watch := stream
	err := t.store.commitGitHubObject(githubObjectCommit{
		Repository: repo, Object: object, ExpectedPolicy: state.Policy.Revision,
		Policy: policy, Watch: &watch, PauseUntil: t.api.pauseUntil,
	})
	if errors.Is(err, errGitHubObjectConflict) || errors.Is(err, errGitHubObjectStale) {
		return nil
	}
	if err != nil {
		return errors.New("cannot persist GitHub object read failure")
	}
	return nil
}

func githubWatchStream(stream githubStreamState, started, finished time.Time, interval time.Duration, readErr error, failed bool) githubStreamState {
	stream.Active = false
	if failed {
		stream.Failures++
		stream.LastError = readErr.Error()
		backoff := githubBackoff(min(interval, time.Minute), max(1, stream.Failures))
		stream.NextAttemptAt = finished.Add(backoff)
	} else {
		stream.LastSuccessAt = started
		stream.LastError = ""
		stream.Failures = 0
		stream.NextAttemptAt = time.Time{}
	}
	return stream
}

func (s githubStore) outboxObjectDiscussion(repo string, object githubObjectID) (bool, error) {
	subject := githubObjectIssueKind
	if object.Kind == githubObjectPullKind {
		subject = githubObjectPullKind
	}
	var found bool
	err := s.db.QueryRowContext(s.ctx, `SELECT EXISTS (SELECT 1 FROM github_outbox_evidence
		WHERE account_id = ? AND repository = ? AND subject_type = ? AND number = ? AND phase IN (?, ?, ?))`,
		s.accountID, repo, subject, object.Number, githubOutboxSent, githubOutboxUnknown, githubOutboxUncertain).Scan(&found)
	return found, err
}

func (t *githubTrigger) readBackTrackedPR(ctx context.Context, repo githubRepository, scope string, stream githubStreamState) error {
	started := time.Now().UTC()
	var old githubPullRecord
	if json.Unmarshal(stream.Items[githubTrackedPull].Data, &old) != nil || old.ID <= 0 || old.Number <= 0 {
		return errors.New("invalid tracked GitHub pull snapshot")
	}
	object := githubObjectID{Kind: githubObjectPullKind, Repository: repo.Repository, Number: old.Number}
	state, err := t.store.loadGitHubObject(repo.Repository, object)
	if err != nil {
		return errors.New("cannot read GitHub object state")
	}
	enabled := state.Stream.EnabledAt
	if enabled.IsZero() {
		enabled = stream.EnabledAt
	}
	pull, labels, err := readGitHubPullForPolicy(ctx, t.api, repo.Repository, old.Number, old.ID)
	if ctx.Err() != nil {
		return nil //nolint:nilerr // Cancellation ends polling normally.
	}
	if err != nil {
		if err := t.recordGitHubObjectReadFailure(repo, object, state, started, err); err != nil {
			return err
		}
		return t.finishPoll(ctx, repo.Repository, scope, stream, started, t.interval, err)
	}
	objectObservation, pullRecord, err := githubObjectObservation(repo, object, int64(pull.ID), pull.Title, pull.Body,
		pull.State, pull.CreatedAt, pull.UpdatedAt, labels, state.Items[githubObjectKey], &pull, enabled)
	if err != nil {
		return err
	}
	checked := time.Now().UTC()
	next, mode := applyGitHubPolicyObservation(githubPolicyFromState(state), githubPolicyObservation{
		Kind: object.Kind, Number: object.Number, Labels: labels, ObjectState: strings.ToLower(pull.State),
		ReadStartedAt: started, CheckedAt: checked,
	}, "")
	if mode == githubPolicyModeBlocked {
		watch := githubWatchStream(state.Stream, started, checked, t.interval, nil, false)
		next.LabelChangePending = false
		pullData, err := json.Marshal(pullRecord)
		if err != nil {
			return err
		}
		watchScope := githubObjectScopeWrite{
			Repository: repo.Repository, Scope: object.scope(), Stream: watch,
			Observations: []githubObservation{stripGitHubObservationKind(objectObservation)},
		}
		watchScope.Stream.Items = state.Items
		tracked := stream
		tracked.Active = false
		tracked.LastSuccessAt = started
		tracked.NextAttemptAt = time.Time{}
		tracked.LastError, tracked.Failures = "", 0
		trackedScope := githubObjectScopeWrite{
			Repository: repo.Repository, Scope: scope, Stream: tracked,
			Observations: []githubObservation{{Key: githubTrackedPull, Data: pullData, UpdatedAt: pullRecord.UpdatedAt}},
		}
		trackedScope.Stream.Items = stream.Items
		err = t.store.commitGitHubObject(githubObjectCommit{
			Repository: repo, Object: object, ExpectedPolicy: state.Policy.Revision,
			Policy: next, Watch: &watch, Scopes: []githubObjectScopeWrite{watchScope, trackedScope},
			SettlePending: true, RejectCode: githubObjectRejectCode(next),
			PauseUntil: t.api.pauseUntil, EnabledAt: enabled,
		})
		return ignoredGitHubObjectConflict(err)
	}
	if mode == githubPolicyModeRecover && (!state.PolicyPresent || state.Policy.State != githubPolicyRecovering) {
		watch := githubWatchStream(state.Stream, started, checked, t.interval, nil, false)
		watch.NextAttemptAt = time.Time{}
		err := t.store.commitGitHubObject(githubObjectCommit{
			Repository: repo, Object: object, ExpectedPolicy: state.Policy.Revision,
			Policy: next, Watch: &watch,
			PauseUntil: t.api.pauseUntil, EnabledAt: enabled,
		})
		if err != nil {
			return ignoredGitHubObjectConflict(err)
		}
		state, err = t.store.loadGitHubObject(repo.Repository, object)
		if err != nil {
			return errors.New("cannot reload GitHub object recovery state")
		}
		next = state.Policy
		started = time.Now().UTC()
		next.ReadStartedAt = started
	}

	var observations []githubObservation
	if strings.EqualFold(pull.State, "open") {
		observations, pullRecord, err = readGitHubTrackedPRKnown(ctx, t.api, repo.Repository, &stream, pull)
		if ctx.Err() != nil {
			return nil //nolint:nilerr // Cancellation ends polling normally.
		}
		if err != nil {
			return t.finishPoll(ctx, repo.Repository, scope, stream, started, t.interval, err)
		}
	}
	checked = time.Now().UTC()
	next.CheckedAt = checked
	next.LastAttemptAt = checked
	settle := false
	rejectCode := ""
	switch mode {
	case githubPolicyModeRecover:
		for i := range observations {
			observations[i] = stripGitHubObservationKind(observations[i])
		}
		next.markGitHubBaseline(checked, observations)
		if next.Recovery == nil {
			next.Recovery = &githubPolicyRecovery{StartedAt: started}
		}
		if pullRecord == nil {
			return errors.New("missing GitHub pull CI baseline")
		}
		next.Recovery.CIReady = true
		next.Recovery.CIObserved = started
		next.Recovery.CIHeadSHA = pullRecord.HeadSHA
		next.Recovery.CIMergeSHA = githubPRCIMergeSHA(*pullRecord)
		next.Recovery.ObjectReady = false
	case githubPolicyModeSilentBaseline:
		for i := range observations {
			observations[i] = stripGitHubObservationKind(observations[i])
		}
		next.markGitHubBaseline(checked, observations)
		next.BaselineNeeded = false
		next.Suspended = false
		settle = true
		rejectCode = "github_object_unverified"
	case githubPolicyModeFollow:
		next.recordGitHubEvents(observations)
	}
	tracked := stream
	tracked.Active = strings.EqualFold(pull.State, "open")
	tracked.LastSuccessAt = started
	tracked.LastError, tracked.Failures = "", 0
	if tracked.Active {
		tracked.NextAttemptAt = checked.Add(t.interval)
	} else {
		tracked.NextAttemptAt = time.Time{}
	}
	trackedScope := githubObjectScopeWrite{
		Repository: repo.Repository, Scope: scope, Stream: tracked, Observations: observations,
	}
	trackedScope.Stream.Items = stream.Items
	commit := githubObjectCommit{
		Repository: repo, Object: object, ExpectedPolicy: state.Policy.Revision,
		Policy: next, Scopes: []githubObjectScopeWrite{trackedScope}, TrackPull: pullRecord,
		SettlePending: settle, RejectCode: rejectCode, PauseUntil: t.api.pauseUntil, EnabledAt: enabled,
	}
	err = t.store.commitGitHubObject(commit)
	return ignoredGitHubObjectConflict(err)
}

func stripGitHubObservationKind(item githubObservation) githubObservation {
	item.Kind = ""
	return item
}

func ignoredGitHubObjectConflict(err error) error {
	if errors.Is(err, errGitHubObjectConflict) || errors.Is(err, errGitHubObjectStale) {
		return nil
	}
	if err != nil {
		return errors.New("cannot commit GitHub object policy")
	}
	return nil
}

func (t *githubTrigger) verifyGitHubObjectDelivery(ctx context.Context, repo githubRepository, object githubObjectID,
	hasPending bool,
) (githubPolicyRecord, error) {
	state, err := t.store.loadGitHubObject(repo.Repository, object)
	if err != nil {
		return githubPolicyRecord{}, errors.New("cannot read GitHub object policy")
	}
	started := time.Now().UTC()
	labels, objectState, err := t.readGitHubObjectLabels(ctx, repo.Repository, object)
	if err != nil {
		checked := time.Now().UTC()
		next, _ := applyGitHubPolicyObservation(githubPolicyFromState(state), githubPolicyObservation{
			Kind: object.Kind, Number: object.Number, ReadStartedAt: started, CheckedAt: checked,
		}, err.Error())
		watch := state.Stream
		watch.Active = false
		watch.Failures++
		watch.LastError = err.Error()
		backoff := githubBackoff(min(t.interval, time.Minute), max(1, watch.Failures))
		watch.NextAttemptAt = checked.Add(backoff)
		if t.api.pauseUntil.After(watch.NextAttemptAt) {
			watch.NextAttemptAt = t.api.pauseUntil
		}
		commitErr := t.store.commitGitHubObject(githubObjectCommit{
			Repository: repo, Object: object, ExpectedPolicy: state.Policy.Revision,
			Policy: next, Watch: &watch, PauseUntil: t.api.pauseUntil,
		})
		if errors.Is(commitErr, errGitHubObjectConflict) || errors.Is(commitErr, errGitHubObjectStale) {
			return githubPolicyRecord{}, errGitHubDeliveryDeferred
		}
		if commitErr != nil {
			return githubPolicyRecord{}, commitErr
		}
		return next, nil
	}
	checked := time.Now().UTC()
	next, mode := applyGitHubPolicyObservation(githubPolicyFromState(state), githubPolicyObservation{
		Kind: object.Kind, Number: object.Number, Labels: labels, ObjectState: objectState,
		ReadStartedAt: started, CheckedAt: checked,
	}, "")
	if mode == githubPolicyModeAdmit && hasPending {
		next.Admitted = true
		next.EverFollowed = true
		mode = githubPolicyModeFollow
	}
	watch := githubNotificationCompleteStream(state.Stream, checked)
	commit := githubObjectCommit{
		Repository: repo, Object: object, ExpectedPolicy: state.Policy.Revision,
		Policy: next, Watch: &watch, PauseUntil: t.api.pauseUntil,
	}
	switch mode {
	case githubPolicyModeBlocked:
		next.LabelChangePending = false
		commit.SettlePending = true
		commit.RejectCode = githubObjectRejectCode(next)
		commit.StopTracking = object.Kind == githubObjectPullKind
	case githubPolicyModeRecover, githubPolicyModeSilentBaseline:
		watch.NextAttemptAt = checked.Add(t.interval)
	}
	err = t.store.commitGitHubObject(commit)
	if errors.Is(err, errGitHubObjectConflict) || errors.Is(err, errGitHubObjectStale) {
		return githubPolicyRecord{}, errGitHubDeliveryDeferred
	}
	if err != nil {
		return githubPolicyRecord{}, err
	}
	return next, nil
}

func (t *githubTrigger) readGitHubObjectLabels(ctx context.Context, repo string, object githubObjectID) ([]string, string, error) {
	state, labels, err := readGitHubObjectStateLabels(ctx, t.api, repo, object.Number, object.Kind == githubObjectPullKind)
	if err != nil {
		return nil, "", err
	}
	return labels, state, nil
}
