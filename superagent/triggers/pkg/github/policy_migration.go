package github

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

const (
	githubPolicySwitchEnabled  = "enabled"
	githubPolicySwitchDisabled = "disabled"
)

type githubPolicyMigrationEntry struct {
	ID             githubObjectID
	EnabledAt      time.Time
	HasObjectState bool
}

type githubPolicyMarker struct {
	Version int    `json:"version"`
	Legacy  bool   `json:"legacy"`
	Mode    string `json:"mode,omitempty"`
}

func hasLegacyGitHubDataTx(ctx context.Context, tx *sql.Tx, account string) (bool, error) {
	var legacy bool
	err := tx.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM github_pending WHERE account_id = ?)
		OR EXISTS (SELECT 1 FROM github_snapshots WHERE account_id = ?)`, account, account).Scan(&legacy)
	return legacy, err
}

func readGitHubPolicyMarkerTx(ctx context.Context, tx *sql.Tx, account string) (githubPolicyMarker, uint64, bool, error) {
	var marker githubPolicyMarker
	var version uint64
	var data []byte
	err := tx.QueryRowContext(ctx, `SELECT version, data FROM github_snapshots
		WHERE account_id = ? AND repository = ? AND scope = ? AND object_key = ?`,
		account, githubInboxRepository, githubPolicyMigrationStream, githubPolicyMigrationKey).Scan(&version, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return marker, 0, false, nil
	}
	if err != nil {
		return marker, 0, false, err
	}
	if json.Unmarshal(data, &marker) != nil || marker.Version != githubPolicyMigrationVersion {
		return githubPolicyMarker{}, 0, false, errors.New("invalid GitHub policy migration marker")
	}
	return marker, version, true, nil
}

func writeGitHubPolicyMarkerTx(ctx context.Context, tx *sql.Tx, account string, marker githubPolicyMarker,
	version uint64, now time.Time, update bool,
) error {
	data, err := json.Marshal(marker)
	if err != nil {
		return err
	}
	if update {
		version++
	} else {
		version = githubPolicyMigrationVersion
	}
	_, err = tx.ExecContext(ctx, githubUpsertSnapshot, account, githubInboxRepository, githubPolicyMigrationStream,
		githubPolicyMigrationKey, version, githubTimeValue(now), data)
	return err
}

func configureGitHubPolicyFilterTx(ctx context.Context, tx *sql.Tx, account string, c githubConfig, now time.Time) error {
	if !c.LabelFilterEnabled {
		marker, version, present, err := readGitHubPolicyMarkerTx(ctx, tx, account)
		if err != nil || !present {
			return err
		}
		if err := syncGitHubNotificationStreamsFromObjectsTx(ctx, tx, account); err != nil {
			return err
		}
		if marker.Mode == githubPolicySwitchDisabled {
			return nil
		}
		marker.Mode = githubPolicySwitchDisabled
		return writeGitHubPolicyMarkerTx(ctx, tx, account, marker, version, now, true)
	}

	_, err := tx.ExecContext(ctx, `INSERT INTO github_streams (account_id, repository, scope, kind, active, enabled_at)
		VALUES (?, ?, ?, 'parent', 0, ?) ON CONFLICT DO NOTHING`,
		account, githubInboxRepository, githubPolicyMigrationStream, githubTimeValue(now))
	if err != nil {
		return err
	}
	for _, repo := range c.Repositories {
		if _, err := tx.ExecContext(ctx, `INSERT INTO github_streams
				(account_id, repository, scope, kind, active, enabled_at, next_attempt_at)
			VALUES (?, ?, ?, 'parent', 1, ?, 0) ON CONFLICT DO NOTHING`,
			account, repo.Repository, githubIssueScanScope, githubTimeValue(now)); err != nil {
			return err
		}
	}

	marker, version, present, err := readGitHubPolicyMarkerTx(ctx, tx, account)
	if err != nil {
		return err
	}
	if !present {
		legacy, err := hasLegacyGitHubDataTx(ctx, tx, account)
		if err != nil {
			return err
		}
		if legacy {
			if err := migrateLegacyGitHubObjectsTx(ctx, tx, account, now); err != nil {
				return err
			}
		}
		return writeGitHubPolicyMarkerTx(ctx, tx, account,
			githubPolicyMarker{Version: githubPolicyMigrationVersion, Legacy: legacy, Mode: githubPolicySwitchEnabled},
			0, now, false)
	}
	if marker.Mode == githubPolicySwitchEnabled {
		return nil
	}
	if err := migrateLegacyGitHubObjectsTx(ctx, tx, account, now); err != nil {
		return err
	}
	if err := prepareGitHubPolicyReenableTx(ctx, tx, account, now); err != nil {
		return err
	}
	for _, repo := range c.Repositories {
		if _, err := tx.ExecContext(ctx, `UPDATE github_streams SET active = 1, next_attempt_at = 0,
				last_error = '', failures = 0
			WHERE account_id = ? AND repository = ? AND scope = ?`,
			account, repo.Repository, githubIssueScanScope); err != nil {
			return err
		}
	}
	marker.Version = githubPolicyMigrationVersion
	marker.Mode = githubPolicySwitchEnabled
	return writeGitHubPolicyMarkerTx(ctx, tx, account, marker, version, now, true)
}

// prepareGitHubPolicyReenableTx discards label observations made before the
// filter was last disabled. Previously followed objects must establish a new
// recovery baseline when they become eligible again.
func prepareGitHubPolicyReenableTx(ctx context.Context, tx *sql.Tx, account string, now time.Time) error {
	rows, err := tx.QueryContext(ctx, `SELECT repository, scope, version, data FROM github_snapshots
		WHERE account_id = ? AND repository <> ? AND scope GLOB ? AND object_key = ? ORDER BY repository, scope`,
		account, githubInboxRepository, githubObjectScopePrefix+"*", githubPolicySnapshotKey)
	if err != nil {
		return err
	}
	type policyRow struct {
		repo    string
		scope   string
		version uint64
		data    []byte
	}
	var policies []policyRow
	for rows.Next() {
		var row policyRow
		if err := rows.Scan(&row.repo, &row.scope, &row.version, &row.data); err != nil {
			rows.Close()
			return err
		}
		policies = append(policies, row)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, row := range policies {
		var policy githubPolicyRecord
		if json.Unmarshal(row.data, &policy) != nil {
			return errors.New("invalid saved GitHub object policy")
		}
		policy.State = githubPolicyUnverified
		policy.Reason = githubReasonLegacyRecheck
		policy.Labels = nil
		policy.CheckedAt = time.Time{}
		policy.ReadStartedAt = time.Time{}
		policy.LastError = ""
		policy.Recovery = nil
		policy.Suspended = policy.EverFollowed
		policy.Revision = row.version + 1
		data, err := json.Marshal(policy)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, githubUpsertSnapshot, account, row.repo, row.scope,
			githubPolicySnapshotKey, policy.Revision, githubTimeValue(now), data); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE github_streams SET active = 1, next_attempt_at = 0,
			last_error = '', failures = 0 WHERE account_id = ? AND repository = ? AND scope = ?`,
			account, row.repo, row.scope); err != nil {
			return err
		}
	}
	return nil
}

func syncGitHubNotificationStreamsFromObjectsTx(ctx context.Context, tx *sql.Tx, account string) error {
	rows, err := tx.QueryContext(ctx, `SELECT repository, scope FROM github_streams
		WHERE account_id = ? AND scope GLOB ? ORDER BY repository, scope`,
		account, githubNoticePrefix+"*")
	if err != nil {
		return err
	}
	type notificationRef struct {
		repo  string
		scope string
	}
	var streams []notificationRef
	for rows.Next() {
		var ref notificationRef
		if err := rows.Scan(&ref.repo, &ref.scope); err != nil {
			rows.Close()
			return err
		}
		streams = append(streams, ref)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, stream := range streams {
		var data []byte
		err := tx.QueryRowContext(ctx, `SELECT data FROM github_snapshots
			WHERE account_id = ? AND repository = ? AND scope = ? AND object_key = ?`,
			account, stream.repo, stream.scope, githubNoticeKey).Scan(&data)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		var notice githubNotice
		if json.Unmarshal(data, &notice) != nil {
			continue
		}
		if err := syncGitHubObjectSnapshotsToNotificationTx(ctx, tx, account, stream.repo, stream.scope, notice); err != nil {
			return err
		}
	}
	return nil
}

func syncGitHubObjectSnapshotsToNotificationTx(ctx context.Context, tx *sql.Tx, account, repo, scope string,
	notice githubNotice,
) error {
	kind := githubObjectIssueKind
	if notice.Pull {
		kind = githubObjectPullKind
	}
	object := githubObjectID{Kind: kind, Repository: repo, Number: notice.Number}
	if !object.valid() {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT object_key, version, updated_at, data FROM github_snapshots
		WHERE account_id = ? AND repository = ? AND scope = ? AND object_key NOT IN (?, ?)`,
		account, repo, object.scope(), githubPolicySnapshotKey, githubNoticeKey)
	if err != nil {
		return err
	}
	type snapshot struct {
		key       string
		version   uint64
		updatedAt int64
		data      []byte
	}
	var snapshots []snapshot
	for rows.Next() {
		var item snapshot
		if err := rows.Scan(&item.key, &item.version, &item.updatedAt, &item.data); err != nil {
			rows.Close()
			return err
		}
		snapshots = append(snapshots, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, item := range snapshots {
		_, err := tx.ExecContext(ctx, `INSERT INTO github_snapshots
				(account_id, repository, scope, object_key, version, updated_at, data)
			VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (account_id, repository, scope, object_key) DO UPDATE SET
				version = max(github_snapshots.version, excluded.version),
				updated_at = max(github_snapshots.updated_at, excluded.updated_at),
				data = CASE
					WHEN excluded.updated_at > github_snapshots.updated_at
						OR (excluded.updated_at = github_snapshots.updated_at AND excluded.version > github_snapshots.version)
					THEN excluded.data ELSE github_snapshots.data END`,
			account, repo, scope, item.key, item.version, item.updatedAt, item.data)
		if err != nil {
			return err
		}
	}
	return nil
}

func migrateLegacyGitHubObjectsTx(ctx context.Context, tx *sql.Tx, account string, now time.Time) error {
	entries := make(map[githubObjectID]*githubPolicyMigrationEntry)
	entry := func(id githubObjectID, enabled time.Time) *githubPolicyMigrationEntry {
		if existing := entries[id]; existing != nil {
			if enabled.Before(existing.EnabledAt) {
				existing.EnabledAt = enabled
			}
			return existing
		}
		created := &githubPolicyMigrationEntry{ID: id, EnabledAt: enabled}
		entries[id] = created
		return created
	}
	copySnapshot := func(repo, fromScope, toScope, key string) (bool, error) {
		var version uint64
		var updated int64
		var data []byte
		err := tx.QueryRowContext(ctx, `SELECT version, updated_at, data FROM github_snapshots
			WHERE account_id = ? AND repository = ? AND scope = ? AND object_key = ?`,
			account, repo, fromScope, key).Scan(&version, &updated, &data)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO github_snapshots
				(account_id, repository, scope, object_key, version, updated_at, data)
			VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (account_id, repository, scope, object_key) DO UPDATE SET
				version = max(github_snapshots.version, excluded.version),
				updated_at = max(github_snapshots.updated_at, excluded.updated_at),
				data = CASE
					WHEN excluded.updated_at > github_snapshots.updated_at
						OR (excluded.updated_at = github_snapshots.updated_at AND excluded.version > github_snapshots.version)
					THEN excluded.data ELSE github_snapshots.data END`,
			account, repo, toScope, key, version, updated, data)
		return true, err
	}

	rows, err := tx.QueryContext(ctx, `SELECT repository, scope, enabled_at FROM github_streams
		WHERE account_id = ? AND scope GLOB 'notification/*' ORDER BY repository, scope`, account)
	if err != nil {
		return err
	}
	type streamRef struct {
		repo    string
		scope   string
		enabled time.Time
	}
	var notificationStreams []streamRef
	for rows.Next() {
		var ref streamRef
		var enabled int64
		if err := rows.Scan(&ref.repo, &ref.scope, &enabled); err != nil {
			rows.Close()
			return err
		}
		ref.enabled = githubTimeFromValue(enabled)
		notificationStreams = append(notificationStreams, ref)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, ref := range notificationStreams {
		repo, scope := ref.repo, ref.scope
		var noticeData []byte
		err := tx.QueryRowContext(ctx, `SELECT data FROM github_snapshots
			WHERE account_id = ? AND repository = ? AND scope = ? AND object_key = ?`,
			account, repo, scope, githubNoticeKey).Scan(&noticeData)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		var notice githubNotice
		if json.Unmarshal(noticeData, &notice) != nil || notice.Number <= 0 {
			continue
		}
		kind := githubObjectIssueKind
		if notice.Pull {
			kind = githubObjectPullKind
		}
		id := githubObjectID{Kind: kind, Repository: repo, Number: notice.Number}
		if !id.valid() {
			continue
		}
		item := entry(id, ref.enabled)
		if err := ensureGitHubObjectStreamTx(ctx, tx, account, repo, id, item.EnabledAt); err != nil {
			return err
		}
		keys, err := tx.QueryContext(ctx, `SELECT object_key FROM github_snapshots
			WHERE account_id = ? AND repository = ? AND scope = ? AND object_key <> ?`,
			account, repo, scope, githubNoticeKey)
		if err != nil {
			return err
		}
		var snapshotKeys []string
		for keys.Next() {
			var key string
			if err := keys.Scan(&key); err != nil {
				keys.Close()
				return err
			}
			snapshotKeys = append(snapshotKeys, key)
		}
		if err := keys.Close(); err != nil {
			return err
		}
		for _, key := range snapshotKeys {
			copied, err := copySnapshot(repo, scope, id.scope(), key)
			if err != nil {
				return err
			}
			if copied && key == githubObjectKey {
				item.HasObjectState = true
			}
		}
	}

	rows, err = tx.QueryContext(ctx, `SELECT repository, scope, enabled_at FROM github_streams
		WHERE account_id = ? AND kind = 'ci' AND scope GLOB 'tracked/*' ORDER BY repository, scope`, account)
	if err != nil {
		return err
	}
	var trackedStreams []streamRef
	for rows.Next() {
		var ref streamRef
		var enabled int64
		if err := rows.Scan(&ref.repo, &ref.scope, &enabled); err != nil {
			rows.Close()
			return err
		}
		ref.enabled = githubTimeFromValue(enabled)
		trackedStreams = append(trackedStreams, ref)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, ref := range trackedStreams {
		repo, scope := ref.repo, ref.scope
		var pullData []byte
		var pullUpdated int64
		err := tx.QueryRowContext(ctx, `SELECT updated_at, data FROM github_snapshots
			WHERE account_id = ? AND repository = ? AND scope = ? AND object_key = ?`,
			account, repo, scope, githubTrackedPull).Scan(&pullUpdated, &pullData)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		var pull githubPullRecord
		if json.Unmarshal(pullData, &pull) != nil || pull.Number <= 0 {
			continue
		}
		id := githubObjectID{Kind: githubObjectPullKind, Repository: repo, Number: pull.Number}
		if !id.valid() {
			continue
		}
		item := entry(id, ref.enabled)
		if err := ensureGitHubObjectStreamTx(ctx, tx, account, repo, id, item.EnabledAt); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO github_snapshots
				(account_id, repository, scope, object_key, version, updated_at, data)
			VALUES (?, ?, ?, ?, 0, ?, ?)
			ON CONFLICT (account_id, repository, scope, object_key) DO UPDATE SET
				version = max(github_snapshots.version, excluded.version),
				updated_at = max(github_snapshots.updated_at, excluded.updated_at),
				data = CASE
					WHEN excluded.updated_at > github_snapshots.updated_at
						OR (excluded.updated_at = github_snapshots.updated_at AND excluded.version > github_snapshots.version)
					THEN excluded.data ELSE github_snapshots.data END`,
			account, repo, id.scope(), githubObjectKey, pullUpdated, pullData); err != nil {
			return err
		}
		item.HasObjectState = true
	}

	rows, err = tx.QueryContext(ctx, `SELECT repository, payload FROM github_pending WHERE account_id = ? ORDER BY sequence`, account)
	if err != nil {
		return err
	}
	type pendingRef struct {
		repo    string
		payload []byte
	}
	var pending []pendingRef
	for rows.Next() {
		var ref pendingRef
		if err := rows.Scan(&ref.repo, &ref.payload); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, ref)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, ref := range pending {
		id, ok := githubQueuedObject(ref.repo, ref.payload)
		if !ok {
			continue
		}
		item := entry(id, now)
		if err := ensureGitHubObjectStreamTx(ctx, tx, account, id.Repository, id, item.EnabledAt); err != nil {
			return err
		}
	}

	for _, item := range entries {
		policy := githubPolicyRecord{
			Kind: item.ID.Kind, Number: item.ID.Number, State: githubPolicyUnverified,
			Reason: githubReasonLegacyRecheck, Legacy: true, Admitted: true, EverFollowed: true,
			BaselineNeeded: item.ID.Kind == githubObjectIssueKind && !item.HasObjectState,
		}
		var existing []byte
		err := tx.QueryRowContext(ctx, `SELECT data FROM github_snapshots
			WHERE account_id = ? AND repository = ? AND scope = ? AND object_key = ?`,
			account, item.ID.Repository, item.ID.scope(), githubPolicySnapshotKey).Scan(&existing)
		if err == nil {
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		policy.Revision = 1
		data, err := json.Marshal(policy)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, githubUpsertSnapshot, account, item.ID.Repository, item.ID.scope(),
			githubPolicySnapshotKey, policy.Revision, githubTimeValue(now), data); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE github_streams SET active = 1, next_attempt_at = 0
			WHERE account_id = ? AND repository = ? AND scope = ?`,
			account, item.ID.Repository, item.ID.scope()); err != nil {
			return err
		}
	}
	return nil
}
