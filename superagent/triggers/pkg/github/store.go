package github

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	_ "embed"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"

	"github.com/zoumo/mass/superagent/core/pkg/triggeridentity"
	githubent "github.com/zoumo/mass/superagent/triggers/internal/githubent"
	"github.com/zoumo/mass/superagent/triggers/internal/githubent/pending"
	"github.com/zoumo/mass/superagent/triggers/internal/githubent/predicate"
	"github.com/zoumo/mass/superagent/triggers/internal/githubent/ratelimit"
	entrepository "github.com/zoumo/mass/superagent/triggers/internal/githubent/repository"
	"github.com/zoumo/mass/superagent/triggers/internal/triggerdb"
)

const (
	githubDatabaseApplicationID = 0x47485452 // GHTR
	githubDueBatchSize          = 16
)

//go:embed schema/v7.sql
var githubLegacySchema string

//go:embed schema/v8.sql
var githubSchema string

// Streams and snapshots use composite primary keys. Keep their point queries,
// checkpoints, and joins in SQL so SQLite can maintain the counters in the DDL.
const githubStreamColumns = `active, enabled_at, last_success_at, next_attempt_at, last_error, failures, item_count`

const githubUpsertSnapshot = `INSERT INTO github_snapshots (account_id, repository, scope, object_key, version, updated_at, data)
	VALUES (?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT (account_id, repository, scope, object_key) DO UPDATE SET
		version = excluded.version, updated_at = excluded.updated_at, data = excluded.data`

type githubStore struct {
	accountID string
	ctx       context.Context
	db        *sql.DB
	entities  *githubent.Client
}

type githubPendingItem struct {
	accountID string
	sequence  int64
	messageID string
	payload   []byte
}

func githubDatabaseIdentity() triggerdb.Identity {
	return triggerdb.Identity{
		ApplicationID: githubDatabaseApplicationID, Version: 8,
		Source: githubSource,
	}
}

func openGitHubStore(ctx context.Context, c githubConfig) (githubStore, func(), error) {
	db, closeDB, err := openGitHubDatabase(ctx, c)
	if err != nil {
		return githubStore{}, nil, err
	}
	store := githubStore{accountID: c.AccountID, ctx: context.WithoutCancel(ctx), db: db, entities: githubent.NewClient(githubent.Driver(entsql.OpenDB(dialect.SQLite, db)))}
	if err := store.configureRepositories(c); err != nil {
		closeDB()
		return githubStore{}, nil, errors.New("cannot configure GitHub database repositories")
	}
	return store, closeDB, nil
}

// Ent statements and composite-key SQL must share the same physical transaction
// on the database's single connection. The caller owns the transaction lifecycle.
func githubTransactionEntities(tx *sql.Tx) *githubent.Client {
	return githubent.NewClient(githubent.Driver(githubEntTxDriver{ExecQuerier: tx}))
}

type githubEntTxDriver struct{ entsql.Conn }

func (githubEntTxDriver) Dialect() string { return dialect.SQLite }
func (githubEntTxDriver) Close() error    { return nil }

func (d githubEntTxDriver) Tx(context.Context) (dialect.Tx, error) {
	return dialect.NopTx(d), nil
}

func (s githubStore) githubRepositoryNames(ctx context.Context, entities *githubent.Client, pendingOnly bool) ([]string, error) {
	query := entities.Repository.Query().Where(entrepository.AccountIDEQ(s.accountID), entrepository.NameNEQ(githubInboxRepository))
	if pendingOnly {
		query.Where(entrepository.BacklogGT(0))
	}
	return query.Order(entrepository.ByName()).Select(entrepository.FieldName).Strings(ctx)
}

func (s githubStore) pendingRepositories() ([]string, error) {
	return s.githubRepositoryNames(s.ctx, s.entities, true)
}

func (s githubStore) configureRepositories(c githubConfig) error {
	// GitHub API timestamps for these observations have second precision.
	enabled := time.Now().UTC().Truncate(time.Second)
	return triggerdb.Transaction(s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(s.ctx, "INSERT INTO github_rate_limit VALUES (?,0) ON CONFLICT DO NOTHING", s.accountID); err != nil {
			return err
		}
		if err := s.ensureGitHubRepository(s.ctx, tx, githubInboxRepository); err != nil {
			return err
		}
		if _, err := tx.ExecContext(s.ctx, `INSERT INTO github_streams (account_id, repository, scope, kind, active, enabled_at)
			VALUES (?, ?, ?, 'parent', 1, ?) ON CONFLICT DO NOTHING`, s.accountID, githubInboxRepository, githubInboxScope, githubTimeValue(enabled)); err != nil {
			return err
		}
		for _, repo := range c.Repositories {
			if err := s.ensureGitHubRepository(s.ctx, tx, repo.Repository); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(s.ctx, `UPDATE github_streams SET active = 0, next_attempt_at = 0
			WHERE account_id = ? AND active = 1 AND (scope = ? OR scope GLOB ?)`,
			s.accountID, githubIssueScanScope, githubObjectScopePrefix+"*"); err != nil {
			return err
		}
		return configureGitHubPolicyFilterTx(s.ctx, tx, s.accountID, c, enabled)
	})
}

func (s githubStore) ensureGitHubRepository(ctx context.Context, tx *sql.Tx, repo string) error {
	// Keep SQLite's literal defaults, including the TEXT value of last_receipt
	// before the first delivery write, and leave existing rows untouched.
	_, err := tx.ExecContext(ctx, `INSERT INTO github_repositories (account_id,name) VALUES (?,?) ON CONFLICT DO NOTHING`, s.accountID, repo)
	return err
}

func (s githubStore) acceptNotifications(c githubConfig, enabled time.Time, items []githubNotification, pause time.Time) error {
	return triggerdb.Transaction(s.db, func(tx *sql.Tx) error {
		for _, item := range items {
			repo := strings.ToLower(item.Repository.FullName)
			notice, valid := item.notice(repo)
			if _, allowed := c.repository(repo); !allowed || !triggeridentity.ValidGitHubRepository(repo) || !valid || item.UpdatedAt.Before(enabled) {
				continue
			}
			if err := s.saveGitHubNotice(s.ctx, tx, repo, enabled, notice); err != nil {
				return err
			}
		}
		return s.writeGitHubRateLimit(s.ctx, githubTransactionEntities(tx), pause)
	})
}

func (s githubStore) saveGitHubNotice(ctx context.Context, tx *sql.Tx, repo string, enabled time.Time, notice githubNotice) error {
	if err := s.ensureGitHubRepository(ctx, tx, repo); err != nil {
		return err
	}
	scope := githubNoticePrefix + notice.ID
	if _, err := tx.ExecContext(ctx, `INSERT INTO github_streams (account_id, repository, scope, kind, active, enabled_at)
		VALUES (?, ?, ?, 'discussion', 1, ?) ON CONFLICT DO NOTHING`, s.accountID, repo, scope, githubTimeValue(enabled)); err != nil {
		return err
	}
	data, err := json.Marshal(notice)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, githubUpsertSnapshot+` WHERE excluded.updated_at > github_snapshots.updated_at`,
		s.accountID, repo, scope, githubNoticeKey, 0, githubTimeValue(notice.UpdatedAt), data)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil || changed == 0 {
		return err
	}
	if err := syncGitHubObjectSnapshotsToNotificationTx(ctx, tx, s.accountID, repo, scope, notice); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE github_streams SET active = 1,
		next_attempt_at = CASE WHEN active = 0 THEN 0 ELSE next_attempt_at END WHERE account_id = ? AND repository = ? AND scope = ?`, s.accountID, repo, scope)
	return err
}

func githubTimeValue(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

func githubTimeFromValue(value int64) time.Time {
	if value == 0 {
		return time.Time{}
	}
	return time.Unix(0, value).UTC()
}

func (s githubStore) rateLimit() (time.Time, error) {
	return s.readGitHubRateLimit(s.ctx, s.entities)
}

func (s githubStore) readGitHubRateLimit(ctx context.Context, entities *githubent.Client) (time.Time, error) {
	state, err := entities.RateLimit.Get(ctx, s.accountID)
	if githubent.IsNotFound(err) {
		return time.Time{}, sql.ErrNoRows
	}
	if err != nil {
		return time.Time{}, err
	}
	return githubTimeFromValue(state.PauseUntil), nil
}

func (s githubStore) writeGitHubRateLimit(ctx context.Context, entities *githubent.Client, until time.Time) error {
	pause := githubTimeValue(until)
	return entities.RateLimit.Update().
		Where(ratelimit.IDEQ(s.accountID), ratelimit.PauseUntilNEQ(pause)).
		SetPauseUntil(pause).Exec(ctx)
}

func (s githubStore) stream(repository, scope string) (githubStreamState, error) {
	return readGitHubStream(s.db.QueryRowContext(s.ctx, `SELECT `+githubStreamColumns+`
		FROM github_streams WHERE account_id = ? AND repository = ? AND scope = ?`, s.accountID, repository, scope))
}

func readGitHubStream(row interface{ Scan(...any) error }, prefix ...any) (githubStreamState, error) {
	var stream githubStreamState
	var enabled, lastSuccess, nextAttempt int64
	err := row.Scan(append(prefix, &stream.Active, &enabled, &lastSuccess, &nextAttempt, &stream.LastError, &stream.Failures, &stream.ItemCount)...)
	stream.EnabledAt = githubTimeFromValue(enabled)
	stream.LastSuccessAt = githubTimeFromValue(lastSuccess)
	stream.NextAttemptAt = githubTimeFromValue(nextAttempt)
	return stream, err
}

func (s githubStore) writeGitHubStream(ctx context.Context, tx *sql.Tx, repository, scope string, stream githubStreamState) error {
	_, err := tx.ExecContext(ctx, `UPDATE github_streams SET active = ?, last_success_at = ?,
		next_attempt_at = ?, last_error = ?, failures = ? WHERE account_id = ? AND repository = ? AND scope = ?`,
		stream.Active, githubTimeValue(stream.LastSuccessAt), githubTimeValue(stream.NextAttemptAt),
		stream.LastError, stream.Failures, s.accountID, repository, scope)
	return err
}

func (s githubStore) scopeItem(repository, scope, key string) (githubRecord, error) {
	var item githubRecord
	var updated int64
	err := s.db.QueryRowContext(s.ctx, `SELECT version, updated_at, data FROM github_snapshots
		WHERE account_id = ? AND repository = ? AND scope = ? AND object_key = ?`, s.accountID, repository, scope, key).Scan(&item.Version, &updated, &item.Data)
	if errors.Is(err, sql.ErrNoRows) {
		return githubRecord{}, nil
	}
	item.UpdatedAt = githubTimeFromValue(updated)
	return item, err
}

func (s githubStore) scopeItems(repository, scope string) (map[string]githubRecord, error) {
	rows, err := s.db.QueryContext(s.ctx, `SELECT object_key, version, updated_at, data FROM github_snapshots
		WHERE account_id = ? AND repository = ? AND scope = ?`, s.accountID, repository, scope)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make(map[string]githubRecord)
	for rows.Next() {
		var key string
		var item githubRecord
		var updated int64
		if err := rows.Scan(&key, &item.Version, &updated, &item.Data); err != nil {
			return nil, err
		}
		item.UpdatedAt = githubTimeFromValue(updated)
		items[key] = item
	}
	return items, rows.Err()
}

type githubDueScope struct {
	repository    string
	scope         string
	nextAttemptAt int64
	lastSuccessAt int64
}

const githubDueScopesAll = `SELECT repository, scope, next_attempt_at, last_success_at
	FROM github_streams INDEXED BY github_due_streams_by_kind
	WHERE account_id = ? AND kind = ? AND scope GLOB ? AND active = 1 AND next_attempt_at <= ?
	ORDER BY next_attempt_at, last_success_at, repository, scope LIMIT ?`

const githubDueScopesByRepository = `SELECT repository, scope, next_attempt_at, last_success_at
	FROM github_streams INDEXED BY github_due_streams_by_repository
	WHERE account_id = ? AND repository = ? AND kind = ? AND scope GLOB ? AND active = 1 AND next_attempt_at <= ?
	ORDER BY next_attempt_at, last_success_at, scope LIMIT ?`

func (s githubStore) dueScopes(c githubConfig, kind, prefix string, now time.Time) ([]githubDueScope, error) {
	ctx := s.ctx
	pattern, cutoff := prefix+"*", githubTimeValue(now)
	if len(c.Repositories) == 0 {
		return readGitHubDueScopes(s.db.QueryContext(ctx, githubDueScopesAll, s.accountID, kind, pattern, cutoff, githubDueBatchSize))
	}

	// Each repository contributes at most one batch from the same read view.
	// A scope outside its repository's first batch cannot appear in the global batch.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var due []githubDueScope
	for _, repo := range c.Repositories {
		batch, err := readGitHubDueScopes(tx.QueryContext(ctx, githubDueScopesByRepository, s.accountID,
			repo.Repository, kind, pattern, cutoff, githubDueBatchSize))
		if err != nil {
			return nil, err
		}
		due = append(due, batch...)
		slices.SortFunc(due, func(a, b githubDueScope) int {
			return cmp.Or(cmp.Compare(a.nextAttemptAt, b.nextAttemptAt), cmp.Compare(a.lastSuccessAt, b.lastSuccessAt),
				cmp.Compare(a.repository, b.repository), cmp.Compare(a.scope, b.scope))
		})
		due = due[:min(len(due), githubDueBatchSize)]
	}
	return due, nil
}

func readGitHubDueScopes(rows *sql.Rows, err error) ([]githubDueScope, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var due []githubDueScope
	for rows.Next() {
		var next githubDueScope
		if err := rows.Scan(&next.repository, &next.scope, &next.nextAttemptAt, &next.lastSuccessAt); err != nil {
			return nil, err
		}
		due = append(due, next)
	}
	return due, rows.Err()
}

func (s githubStore) savePoll(repository, scope string, stream githubStreamState, pause time.Time) error {
	return triggerdb.Transaction(s.db, func(tx *sql.Tx) error {
		if err := s.writeGitHubStream(s.ctx, tx, repository, scope, stream); err != nil {
			return err
		}
		return s.writeGitHubRateLimit(s.ctx, githubTransactionEntities(tx), pause)
	})
}

// commitReadback advances the scope and queues its Messages in the same transaction.
func (s githubStore) commitReadback(repo githubRepository, scope string, stream githubStreamState,
	observations []githubObservation, pause time.Time, pull *githubPullRecord,
) (int, error) {
	queued := 0
	err := triggerdb.Transaction(s.db, func(tx *sql.Tx) error {
		entities := githubTransactionEntities(tx)
		var err error
		queued, err = s.applyGitHubObservations(s.ctx, tx, entities, repo, scope, stream, observations)
		if err != nil {
			return err
		}
		if pull != nil {
			if err := s.trackGitHubPull(s.ctx, tx, repo.Repository, *pull, stream.EnabledAt); err != nil {
				return err
			}
		}
		if err := s.writeGitHubStream(s.ctx, tx, repo.Repository, scope, stream); err != nil {
			return err
		}
		return s.writeGitHubRateLimit(s.ctx, entities, pause)
	})
	return queued, err
}

func (s githubStore) applyGitHubObservations(ctx context.Context, tx *sql.Tx, entities *githubent.Client, repo githubRepository, scope string,
	stream githubStreamState, observations []githubObservation,
) (int, error) {
	if len(observations) == 0 {
		return 0, nil
	}
	record, err := tx.PrepareContext(ctx, githubUpsertSnapshot)
	if err != nil {
		return 0, err
	}
	defer record.Close()
	queued := 0
	for _, item := range observations {
		version := stream.Items[item.Key].Version
		if item.Kind != "" {
			version++
			submission, err := item.submission(repo, scope, version)
			if err != nil {
				return 0, err
			}
			payload, err := json.Marshal(submission)
			if err != nil {
				return 0, err
			}
			if err := entities.Pending.Create().SetAccountID(s.accountID).SetRepository(repo.Repository).
				SetMessageID(submission.Message.SourceMessageID).SetPayload(payload).Exec(ctx); err != nil {
				return 0, err
			}
			queued++
		}
		if _, err := record.ExecContext(ctx, s.accountID, repo.Repository, scope, item.Key, version, githubTimeValue(item.UpdatedAt), item.Data); err != nil {
			return 0, err
		}
	}
	return queued, nil
}

func (s githubStore) delivery(repository string) (githubDeliveryState, error) {
	return s.readGitHubDelivery(s.ctx, s.entities, repository)
}

func (s githubStore) readGitHubDelivery(ctx context.Context, entities *githubent.Client, name string) (githubDeliveryState, error) {
	row, err := entities.Repository.Query().Where(entrepository.AccountIDEQ(s.accountID), entrepository.NameEQ(name)).Only(ctx)
	if githubent.IsNotFound(err) {
		return githubDeliveryState{}, sql.ErrNoRows
	}
	if err != nil {
		return githubDeliveryState{}, err
	}
	delivery := githubDeliveryState{
		Backlog: row.Backlog, Accepted: row.Accepted, Duplicates: row.Duplicates,
		LastDeliveryError: row.LastDeliveryError, NextDeliveryAt: githubTimeFromValue(row.NextDeliveryAt),
		DeliveryFailures: row.DeliveryFailures,
	}
	return delivery, json.Unmarshal(row.LastReceipt, &delivery.LastReceipt)
}

func (s githubStore) readGitHubRepositoryStatus(ctx context.Context, tx *sql.Tx, entities *githubent.Client, repository string) (githubRepositoryStatus, error) {
	delivery, err := s.readGitHubDelivery(ctx, entities, repository)
	if err != nil {
		return githubRepositoryStatus{}, err
	}
	status := githubRepositoryStatus{
		Streams: make(map[string]githubStreamStatus), Objects: make(map[string]githubObjectStatus), Backlog: delivery.Backlog,
		Accepted: delivery.Accepted, Duplicates: delivery.Duplicates,
		LastReceipt: delivery.LastReceipt, LastDeliveryError: delivery.LastDeliveryError, NextDeliveryAt: delivery.NextDeliveryAt,
	}
	rows, err := tx.QueryContext(ctx, `SELECT s.scope, s.kind, pull.data, ci.data, `+githubStreamColumns+`
		FROM github_streams AS s
		LEFT JOIN github_snapshots AS pull ON s.kind = 'ci' AND pull.account_id = s.account_id AND pull.repository = s.repository
			AND pull.scope = s.scope AND pull.object_key = ?
		LEFT JOIN github_snapshots AS ci ON s.kind = 'ci' AND ci.account_id = s.account_id AND ci.repository = s.repository
			AND ci.scope = s.scope AND ci.object_key = ?
		WHERE s.account_id = ? AND s.repository = ? AND (s.scope GLOB ? OR (s.active = 1 AND s.scope GLOB ?))`,
		githubTrackedPull, githubCISnapshotKey, s.accountID, repository, githubTrackedPrefix+"*", githubNoticePrefix+"*")
	if err != nil {
		return githubRepositoryStatus{}, err
	}
	for rows.Next() {
		var scope, kind string
		var pull, snapshot []byte
		stream, err := readGitHubStream(rows, &scope, &kind, &pull, &snapshot)
		if err != nil {
			return githubRepositoryStatus{}, err
		}
		if kind == "ci" {
			status.Streams[scope] = githubCIStatusFor(stream, pull, snapshot)
		} else {
			status.PendingReadbacks++
			status.Streams[scope] = githubStreamStatusFor(stream)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return githubRepositoryStatus{}, err
	}
	if err := rows.Close(); err != nil {
		return githubRepositoryStatus{}, err
	}
	marker, _, present, err := readGitHubPolicyMarkerTx(ctx, tx, s.accountID)
	if err != nil {
		return githubRepositoryStatus{}, err
	}
	if !present || marker.Mode != githubPolicySwitchEnabled {
		return status, nil
	}
	objects, err := tx.QueryContext(ctx, `SELECT scope FROM github_streams
		WHERE account_id = ? AND repository = ? AND scope GLOB ? ORDER BY scope`,
		s.accountID, repository, githubObjectScopePrefix+"*")
	if err != nil {
		return githubRepositoryStatus{}, err
	}
	var objectScopes []string
	for objects.Next() {
		var scope string
		if err := objects.Scan(&scope); err != nil {
			objects.Close()
			return githubRepositoryStatus{}, err
		}
		objectScopes = append(objectScopes, scope)
	}
	if err := objects.Err(); err != nil {
		objects.Close()
		return githubRepositoryStatus{}, err
	}
	if err := objects.Close(); err != nil {
		return githubRepositoryStatus{}, err
	}
	for _, scope := range objectScopes {
		object, ok := parseGitHubObjectScope(repository, scope)
		if !ok {
			continue
		}
		state, err := readGitHubObjectStateTx(ctx, tx, s.accountID, repository, object)
		if err != nil {
			return githubRepositoryStatus{}, err
		}
		status.Objects[object.key()] = githubObjectStatusFromState(state)
	}
	return status, nil
}

func githubCIStatusFor(stream githubStreamState, pullData, snapshotData []byte) githubStreamStatus {
	status := githubStreamStatusFor(stream)
	var pull githubPullRecord
	if json.Unmarshal(pullData, &pull) != nil || pull.ID <= 0 {
		status.State, status.LastError = "stale", "invalid tracked GitHub pull snapshot"
		return status
	}
	status.HeadSHA, status.TestMergeSHA = pull.HeadSHA, pull.MergeSHA
	var snapshot githubCISnapshot
	if len(snapshotData) > 0 && json.Unmarshal(snapshotData, &snapshot) == nil {
		status.CI = &snapshot
		mergeSHA := ""
		if snapshot.Merge != nil {
			mergeSHA = snapshot.Merge.SHA
		}
		if stream.Active && (snapshot.Head.SHA != pull.HeadSHA || mergeSHA != pull.MergeSHA && pull.MergeSHA != pull.HeadSHA) {
			status.State = "stale"
		}
	}
	return status
}

func (s githubStore) checkOwner(accountID string) error {
	if !validAccount(accountID) || s.accountID != accountID {
		return errors.New("GitHub store identity mismatch")
	}
	return nil
}

func (s githubStore) pendingHead(repository string) (githubPendingItem, error) {
	row, err := s.entities.Pending.Query().Where(pending.AccountIDEQ(s.accountID), pending.RepositoryEQ(repository), pending.RejectionCodeEQ("")).Order(pending.ByID()).
		Select(pending.FieldAccountID, pending.FieldID, pending.FieldPayload).First(s.ctx)
	if githubent.IsNotFound(err) {
		return githubPendingItem{}, sql.ErrNoRows
	}
	if err != nil {
		return githubPendingItem{}, err
	}
	return githubPendingItem{accountID: row.AccountID, sequence: row.ID, payload: row.Payload}, nil
}

func (s githubStore) writeGitHubDelivery(ctx context.Context, entities *githubent.Client, name string, delivery githubDeliveryState) error {
	receipt, err := json.Marshal(delivery.LastReceipt)
	if err != nil {
		return err
	}
	return entities.Repository.Update().Where(entrepository.AccountIDEQ(s.accountID), entrepository.NameEQ(name)).
		SetAccepted(delivery.Accepted).SetDuplicates(delivery.Duplicates).SetLastReceipt(receipt).
		SetLastDeliveryError(delivery.LastDeliveryError).SetNextDeliveryAt(githubTimeValue(delivery.NextDeliveryAt)).
		SetDeliveryFailures(delivery.DeliveryFailures).Exec(ctx)
}

func (s githubStore) finishDelivery(repository string, delivery githubDeliveryState, sequence int64, rejectionCode string) error {
	return s.finishDeliveryForObject(repository, githubObjectID{}, delivery, sequence, rejectionCode, "", "")
}

func (s githubStore) finishDeliveryForObject(repository string, object githubObjectID, delivery githubDeliveryState,
	sequence int64, rejectionCode, outcome, lastError string,
) error {
	return triggerdb.Transaction(s.db, func(tx *sql.Tx) error {
		entities := githubTransactionEntities(tx)
		match := []predicate.Pending{pending.AccountIDEQ(s.accountID), pending.RepositoryEQ(repository), pending.IDEQ(sequence), pending.RejectionCodeEQ("")}
		var count int
		var err error
		if rejectionCode == "" {
			count, err = entities.Pending.Delete().Where(match...).Exec(s.ctx)
		} else {
			count, err = entities.Pending.Update().Where(match...).SetRejectionCode(rejectionCode).Save(s.ctx)
		}
		if err != nil {
			return err
		}
		if count != 1 {
			return errors.New("GitHub pending head changed")
		}
		if err := s.writeGitHubDelivery(s.ctx, entities, repository, delivery); err != nil {
			return err
		}
		if !object.valid() || outcome == "" {
			return nil
		}
		state, err := readGitHubObjectStateTx(s.ctx, tx, s.accountID, repository, object)
		if err != nil || !state.PolicyPresent {
			return err
		}
		policy := state.Policy
		policy.InFlight = outcome
		policy.LastError = lastError
		policy.Revision++
		data, err := json.Marshal(policy)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(s.ctx, githubUpsertSnapshot, s.accountID, repository, object.scope(),
			githubPolicySnapshotKey, policy.Revision, githubTimeValue(policy.CheckedAt), data)
		return err
	})
}

func (s githubStore) readStatus(ctx context.Context) (githubStatus, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return githubStatus{}, err
	}
	defer func() { _ = tx.Rollback() }()
	entities := githubTransactionEntities(tx)
	pause, err := s.readGitHubRateLimit(ctx, entities)
	if err != nil {
		return githubStatus{}, err
	}
	stream, err := readGitHubStream(tx.QueryRowContext(ctx, `SELECT `+githubStreamColumns+`
		FROM github_streams WHERE account_id = ? AND repository = ? AND scope = ?`, s.accountID, githubInboxRepository, githubInboxScope))
	if err != nil {
		return githubStatus{}, err
	}
	status := githubStatus{
		Source: githubSource, AccountID: s.accountID, RateLimitedUntil: pause,
		Notifications: githubStreamStatusFor(stream), Repositories: make(map[string]githubRepositoryStatus),
	}
	status.Outbox, err = s.readGitHubOutboxStatus(ctx, tx)
	if err != nil {
		return githubStatus{}, err
	}
	names, err := s.githubRepositoryNames(ctx, entities, false)
	if err != nil {
		return githubStatus{}, err
	}
	for _, name := range names {
		out, err := s.readGitHubRepositoryStatus(ctx, tx, entities, name)
		if err != nil {
			return githubStatus{}, err
		}
		status.Repositories[name] = out
	}
	return status, nil
}
