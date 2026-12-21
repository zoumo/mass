package github

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/zoumo/mass/superagent/triggers/internal/coreclient"
	"github.com/zoumo/mass/superagent/triggers/internal/triggerdb"
)

var (
	errGitHubObjectStale      = errors.New("github_object_read_stale")
	errGitHubObjectConflict   = errors.New("github_object_read_conflict")
	errGitHubDeliveryDeferred = errors.New("github_object_delivery_deferred")
)

type githubObjectState struct {
	ID            githubObjectID
	Exists        bool
	PolicyPresent bool
	Policy        githubPolicyRecord
	Stream        githubStreamState
	Items         map[string]githubRecord
}

type githubObjectScopeWrite struct {
	Repository   string
	Scope        string
	Stream       githubStreamState
	Observations []githubObservation
	Aux          bool
}

type githubObjectCommit struct {
	Repository     githubRepository
	Object         githubObjectID
	ExpectedPolicy uint64
	Policy         githubPolicyRecord
	Watch          *githubStreamState
	Scopes         []githubObjectScopeWrite
	SettlePending  bool
	RejectCode     string
	TrackPull      *githubPullRecord
	PauseUntil     time.Time
	EnabledAt      time.Time
}

func (s githubStore) globalEnabledAt() (time.Time, error) {
	var enabled int64
	err := s.db.QueryRowContext(s.ctx, `SELECT enabled_at FROM github_streams
		WHERE account_id = ? AND repository = ? AND scope = ?`,
		s.accountID, githubInboxRepository, githubInboxScope).Scan(&enabled)
	if err != nil {
		return time.Time{}, err
	}
	return githubTimeFromValue(enabled), nil
}

func (s githubStore) loadGitHubObject(repo string, object githubObjectID) (githubObjectState, error) {
	state := githubObjectState{ID: object}
	var enabled, lastSuccess, nextAttempt int64
	err := s.db.QueryRowContext(s.ctx, `SELECT `+githubStreamColumns+`
		FROM github_streams WHERE account_id = ? AND repository = ? AND scope = ?`,
		s.accountID, repo, object.scope()).Scan(
		&state.Stream.Active, &enabled, &lastSuccess, &nextAttempt,
		&state.Stream.LastError, &state.Stream.Failures, &state.Stream.ItemCount,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	state.Exists = true
	state.Stream.EnabledAt = githubTimeFromValue(enabled)
	state.Stream.LastSuccessAt = githubTimeFromValue(lastSuccess)
	state.Stream.NextAttemptAt = githubTimeFromValue(nextAttempt)
	state.Stream.Items, err = s.scopeItems(repo, object.scope())
	if err != nil {
		return state, err
	}
	state.Items = state.Stream.Items
	row, ok := state.Stream.Items[githubPolicySnapshotKey]
	if !ok {
		return state, nil
	}
	if json.Unmarshal(row.Data, &state.Policy) != nil {
		return state, errors.New("invalid saved GitHub object policy")
	}
	state.PolicyPresent = true
	state.Policy.Revision = row.Version
	return state, nil
}

func githubObjectStatusFromState(state githubObjectState) githubObjectStatus {
	object := state.ID
	status := githubObjectStatus{
		Kind: object.Kind, Number: object.Number, State: githubPolicyUnverified,
		Reason: githubReasonLegacyRecheck, NextAttemptAt: state.Stream.NextAttemptAt,
	}
	if !state.Exists {
		return status
	}
	policy := state.Policy
	if state.PolicyPresent {
		status.State = policy.State
		status.Reason = policy.Reason
		status.Labels = policy.Labels
		status.CheckedAt = policy.CheckedAt
		status.LastAttemptAt = policy.LastAttemptAt
		status.LastError = policy.LastError
		status.InFlight = policy.InFlight
		if policy.Recovery != nil {
			status.Recovery = policy.Recovery
		}
	}
	status.ReadbackState = githubStreamStatusFor(state.Stream).State
	if state.Stream.LastError != "" {
		status.LastError = state.Stream.LastError
	}
	return status
}

func readGitHubObjectStateTx(ctx context.Context, tx *sql.Tx, account, repo string, object githubObjectID) (githubObjectState, error) {
	state := githubObjectState{ID: object, Items: make(map[string]githubRecord)}
	row := tx.QueryRowContext(ctx, `SELECT `+githubStreamColumns+`
		FROM github_streams WHERE account_id = ? AND repository = ? AND scope = ?`,
		account, repo, object.scope())
	var enabled, lastSuccess, nextAttempt int64
	err := row.Scan(&state.Stream.Active, &enabled, &lastSuccess, &nextAttempt,
		&state.Stream.LastError, &state.Stream.Failures, &state.Stream.ItemCount)
	if errors.Is(err, sql.ErrNoRows) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	state.Exists = true
	state.Stream.EnabledAt = githubTimeFromValue(enabled)
	state.Stream.LastSuccessAt = githubTimeFromValue(lastSuccess)
	state.Stream.NextAttemptAt = githubTimeFromValue(nextAttempt)
	rows, err := tx.QueryContext(ctx, `SELECT object_key, version, updated_at, data FROM github_snapshots
		WHERE account_id = ? AND repository = ? AND scope = ?`, account, repo, object.scope())
	if err != nil {
		return state, err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var record githubRecord
		var updated int64
		if err := rows.Scan(&key, &record.Version, &updated, &record.Data); err != nil {
			return state, err
		}
		record.UpdatedAt = githubTimeFromValue(updated)
		state.Items[key] = record
	}
	if err := rows.Err(); err != nil {
		return state, err
	}
	state.Stream.Items = state.Items
	rowPolicy, ok := state.Items[githubPolicySnapshotKey]
	if !ok {
		return state, nil
	}
	if json.Unmarshal(rowPolicy.Data, &state.Policy) != nil {
		return state, errors.New("invalid saved GitHub object policy")
	}
	state.PolicyPresent = true
	state.Policy.Revision = rowPolicy.Version
	return state, nil
}

func ensureGitHubObjectStreamTx(ctx context.Context, tx *sql.Tx, account, repo string, object githubObjectID, enabled time.Time) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO github_streams (account_id, repository, scope, kind, active, enabled_at, next_attempt_at)
		VALUES (?, ?, ?, 'discussion', 1, ?, 0) ON CONFLICT DO NOTHING`,
		account, repo, object.scope(), githubTimeValue(enabled))
	return err
}

func (s githubStore) commitGitHubObject(commit githubObjectCommit) error {
	queued, settled := 0, 0
	if !commit.Object.valid() || commit.Object.Repository != commit.Repository.Repository {
		return errors.New("invalid GitHub object identity")
	}
	err := triggerdb.Transaction(s.db, func(tx *sql.Tx) error {
		state, err := readGitHubObjectStateTx(s.ctx, tx, s.accountID, commit.Repository.Repository, commit.Object)
		if err != nil {
			return err
		}
		currentVersion := uint64(0)
		if state.PolicyPresent {
			currentVersion = state.Policy.Revision
		}
		if currentVersion != commit.ExpectedPolicy {
			return errGitHubObjectConflict
		}
		enabled := commit.EnabledAt
		if enabled.IsZero() {
			if state.Exists {
				enabled = state.Stream.EnabledAt
			} else {
				enabled, err = readGitHubInboxEnabledAtTx(s.ctx, tx, s.accountID)
				if err != nil {
					return err
				}
			}
		}
		if err := ensureGitHubObjectStreamTx(s.ctx, tx, s.accountID, commit.Repository.Repository, commit.Object, enabled); err != nil {
			return err
		}
		if err := checkGitHubReadOrder(state, commit.Policy); err != nil {
			return err
		}

		for _, scope := range commit.Scopes {
			count, err := s.applyGitHubObjectScope(s.ctx, tx, commit.Repository, scope)
			if err != nil {
				return err
			}
			queued += count
		}
		if commit.SettlePending {
			if queued != 0 {
				return errors.New("cannot settle and queue GitHub object messages together")
			}
			settled, err = s.settleGitHubObjectPendingTx(s.ctx, tx, commit.Repository.Repository, commit.Object, commit.RejectCode)
			if err != nil {
				return err
			}
		}
		if queued > 0 {
			commit.Policy.InFlight = "pending"
		} else if settled > 0 {
			commit.Policy.InFlight = "settled"
		}
		commit.Policy.Revision = commit.ExpectedPolicy + 1
		policyData, err := json.Marshal(commit.Policy)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(s.ctx, githubUpsertSnapshot, s.accountID, commit.Repository.Repository,
			commit.Object.scope(), githubPolicySnapshotKey, commit.Policy.Revision,
			githubTimeValue(commit.Policy.CheckedAt), policyData); err != nil {
			return err
		}
		if commit.Watch != nil {
			if err := s.writeGitHubStream(s.ctx, tx, commit.Repository.Repository, commit.Object.scope(), *commit.Watch); err != nil {
				return err
			}
		}
		for _, scope := range commit.Scopes {
			if err := s.writeGitHubStream(s.ctx, tx, scope.Repository, scope.Scope, scope.Stream); err != nil {
				return err
			}
		}
		if commit.TrackPull != nil {
			if err := s.trackGitHubPull(s.ctx, tx, commit.Repository.Repository, *commit.TrackPull, commit.Policy.CheckedAt); err != nil {
				return err
			}
		}
		if !commit.PauseUntil.IsZero() {
			if err := s.writeGitHubRateLimit(s.ctx, githubTransactionEntities(tx), commit.PauseUntil); err != nil {
				return err
			}
		}
		return nil
	})
	return err
}

func readGitHubInboxEnabledAtTx(ctx context.Context, tx *sql.Tx, account string) (time.Time, error) {
	var enabled int64
	err := tx.QueryRowContext(ctx, `SELECT enabled_at FROM github_streams
		WHERE account_id = ? AND repository = ? AND scope = ?`,
		account, githubInboxRepository, githubInboxScope).Scan(&enabled)
	if err != nil {
		return time.Time{}, err
	}
	return githubTimeFromValue(enabled), nil
}

func checkGitHubReadOrder(state githubObjectState, next githubPolicyRecord) error {
	if !state.PolicyPresent || next.ReadStartedAt.IsZero() {
		return nil
	}
	if !next.ReadStartedAt.After(state.Policy.ReadStartedAt) {
		return errGitHubObjectStale
	}
	return nil
}

func (s githubStore) applyGitHubObjectScope(ctx context.Context, tx *sql.Tx, repo githubRepository, scope githubObjectScopeWrite) (int, error) {
	if len(scope.Observations) == 0 {
		return 0, nil
	}
	record, err := tx.PrepareContext(ctx, githubUpsertSnapshot)
	if err != nil {
		return 0, err
	}
	defer record.Close()
	queued := 0
	for _, item := range scope.Observations {
		version := scope.Stream.Items[item.Key].Version
		if item.Kind != "" && !scope.Aux {
			version++
			submission, err := item.submission(repo, scope.Scope, version)
			if err != nil {
				return 0, err
			}
			payload, err := json.Marshal(submission)
			if err != nil {
				return 0, err
			}
			result, err := tx.ExecContext(ctx, `INSERT INTO github_pending (account_id, repository, message_id, payload)
				VALUES (?, ?, ?, ?) ON CONFLICT (account_id, repository, message_id) DO NOTHING`,
				s.accountID, repo.Repository, submission.Message.SourceMessageID, payload)
			if err != nil {
				return 0, err
			}
			inserted, err := result.RowsAffected()
			if err != nil {
				return 0, err
			}
			if inserted > 0 {
				queued++
			}
		}
		if _, err := record.ExecContext(ctx, s.accountID, repo.Repository, scope.Scope, item.Key, version,
			githubTimeValue(item.UpdatedAt), item.Data); err != nil {
			return 0, err
		}
	}
	return queued, nil
}

func (s githubStore) settleGitHubObjectPendingTx(ctx context.Context, tx *sql.Tx, repo string, object githubObjectID, code string) (int, error) {
	if code == "" {
		code = "github_object_blocked"
	}
	rows, err := tx.QueryContext(ctx, `SELECT sequence, payload FROM github_pending
		WHERE account_id = ? AND repository = ? AND rejection_code = '' ORDER BY sequence`, s.accountID, repo)
	if err != nil {
		return 0, err
	}
	var sequences []int64
	for rows.Next() {
		var sequence int64
		var payload []byte
		if err := rows.Scan(&sequence, &payload); err != nil {
			rows.Close()
			return 0, err
		}
		if owner, ok := githubQueuedObject(repo, payload); ok && owner == object {
			sequences = append(sequences, sequence)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	for _, sequence := range sequences {
		if _, err := tx.ExecContext(ctx, `UPDATE github_pending SET rejection_code = ? WHERE sequence = ? AND rejection_code = ''`,
			code, sequence); err != nil {
			return 0, err
		}
	}
	return len(sequences), nil
}

func githubQueuedObject(repo string, payload []byte) (githubObjectID, bool) {
	var submission coreclient.TriggerSubmission
	if json.Unmarshal(payload, &submission) != nil {
		return githubObjectID{}, false
	}
	fromThread, threadOK := githubObjectIDFromThread(repo, submission.Message.ThreadID)
	fromMeta, metaOK := githubQueuedObjectFromMeta(repo, submission.Message.Meta)
	if threadOK && metaOK && fromThread != fromMeta {
		return githubObjectID{}, false
	}
	if threadOK {
		return fromThread, true
	}
	if metaOK {
		return fromMeta, true
	}
	return githubObjectID{}, false
}

func githubQueuedObjectFromMeta(repo string, rawMeta json.RawMessage) (githubObjectID, bool) {
	if len(rawMeta) == 0 {
		return githubObjectID{}, false
	}
	var meta map[string]json.RawMessage
	if json.Unmarshal(rawMeta, &meta) != nil {
		return githubObjectID{}, false
	}
	var objectType string
	if json.Unmarshal(meta["objectType"], &objectType) != nil {
		return githubObjectID{}, false
	}
	var kind string
	switch objectType {
	case "issue", "issue_comment":
		kind = githubObjectIssueKind
	case "pull_request", "pull_request_ci", "review", "review_comment":
		kind = githubObjectPullKind
	default:
		return githubObjectID{}, false
	}
	var number int
	if raw := bytes.TrimSpace(meta["number"]); len(raw) > 0 {
		var numeric json.Number
		if json.Unmarshal(raw, &numeric) == nil {
			if value, err := strconv.Atoi(numeric.String()); err == nil {
				number = value
			}
		}
	}
	object := githubObjectID{Kind: kind, Repository: repo, Number: number}
	return object, object.valid()
}

func (s githubStore) pendingItems(repository string) ([]githubPendingItem, error) {
	rows, err := s.db.QueryContext(s.ctx, `SELECT sequence, message_id, payload FROM github_pending
		WHERE account_id = ? AND repository = ? AND rejection_code = '' ORDER BY sequence`, s.accountID, repository)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []githubPendingItem
	for rows.Next() {
		var item githubPendingItem
		item.accountID = s.accountID
		if err := rows.Scan(&item.sequence, &item.messageID, &item.payload); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s githubStore) rejectPending(sequences []int64, code string) error {
	if len(sequences) == 0 {
		return nil
	}
	return triggerdb.Transaction(s.db, func(tx *sql.Tx) error {
		for _, sequence := range sequences {
			if _, err := tx.ExecContext(s.ctx, `UPDATE github_pending SET rejection_code = ?
				WHERE account_id = ? AND sequence = ? AND rejection_code = ''`, code, s.accountID, sequence); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s githubStore) recordGitHubObjectInFlight(repo string, object githubObjectID, outcome, errorCode string) error {
	return triggerdb.Transaction(s.db, func(tx *sql.Tx) error {
		state, err := readGitHubObjectStateTx(s.ctx, tx, s.accountID, repo, object)
		if err != nil || !state.PolicyPresent {
			return err
		}
		policy := state.Policy
		policy.InFlight = outcome
		if errorCode != "" {
			policy.LastError = errorCode
		}
		policy.Revision++
		data, err := json.Marshal(policy)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(s.ctx, githubUpsertSnapshot, s.accountID, repo, object.scope(),
			githubPolicySnapshotKey, policy.Revision, githubTimeValue(policy.CheckedAt), data)
		return err
	})
}

func githubObjectRejectCode(policy githubPolicyRecord) string {
	reason := policy.Reason
	if reason == "" {
		reason = policy.State
	}
	return "github_" + reason
}
