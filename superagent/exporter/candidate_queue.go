package exporter

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	_ "modernc.org/sqlite"
)

const (
	TopicCandidate = "topic"
	IssueCandidate = "issue"

	discoveryInitialSince = "1970-01-01T00:00:00.000000000Z"
	queueTimestampLayout  = "2006-01-02T15:04:05.000000000Z"
)

var (
	ErrCandidateClaimLost     = errors.New("candidate claim is no longer current")
	ErrCandidateIntentPending = errors.New("candidate has an unresolved intent")
)

// QueueBinding identifies one source, destination and Topic scope. TargetInstance
// is the effective Multica server URL, and the target IDs must already be resolved.
type QueueBinding struct {
	CoreID             string
	CoreEndpoint       string
	TargetInstance     string
	WorkspaceID        string
	ProjectID          string
	TopicCreatedAtFrom string
}

type CandidateKey struct {
	Kind string
	ID   string
}

// Candidate.Version is Core's monotonic business updatedAt. A zero version
// requests a detail read for work without a known version, such as a parent.
type Candidate struct {
	CandidateKey
	Version time.Time
}

type CandidateClaim struct {
	Candidate
	Intent   WriteIntent
	Attempts int
	token    string
	epoch    int64
}

type CandidateQueue struct {
	db         *sql.DB
	lock       *os.File
	legacyLock *os.File
	binding    QueueBinding
}

const candidateQueueSchema = `
CREATE TABLE IF NOT EXISTS queue_binding (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    core_id TEXT NOT NULL,
    core_endpoint TEXT NOT NULL,
    target_instance TEXT NOT NULL,
    workspace_id TEXT NOT NULL,
    project_id TEXT NOT NULL,
    topic_created_from TEXT NOT NULL,
    legacy_digest TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS discovery_checkpoint (
    kind TEXT PRIMARY KEY,
    since TEXT NOT NULL,
    cursor TEXT NOT NULL DEFAULT '',
    upper_at TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS candidate (
    kind TEXT NOT NULL CHECK (kind IN ('topic', 'issue')),
    source_id TEXT NOT NULL CHECK (source_id <> ''),
    version TEXT NOT NULL,
    epoch INTEGER NOT NULL DEFAULT 0,
    ready_at INTEGER NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0,
    failure_stage TEXT NOT NULL DEFAULT '',
    failure_category TEXT NOT NULL DEFAULT '',
    claim TEXT NOT NULL DEFAULT '',
    intent_kind TEXT NOT NULL DEFAULT '',
    intent_phase TEXT NOT NULL DEFAULT '',
    report_id TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (kind, source_id)
);
CREATE INDEX IF NOT EXISTS candidate_due ON candidate (ready_at, kind DESC, source_id)
    WHERE claim = '';
`

// OpenCandidateQueue holds the local process lock until Close. A legacyPath,
// when supplied, points to the original JSON state file and must be different
// from path. It is checked and locked without replacing the original file.
// The caller must select the original server because legacy state has only the
// workspace and project IDs. Use the same legacy path for subsequent opens
// until the old exporter is retired.
func OpenCandidateQueue(ctx context.Context, path string, binding QueueBinding, legacyPath string) (*CandidateQueue, error) {
	binding, err := normalizeQueueBinding(binding)
	if err != nil {
		return nil, err
	}
	if path == "" {
		return nil, errors.New("candidate database path is required")
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	lock, err := lockQueuePath(path)
	if err != nil {
		return nil, err
	}
	q := &CandidateQueue{lock: lock, binding: binding}
	if err := q.open(ctx, path, legacyPath); err != nil {
		return nil, errors.Join(err, q.Close())
	}
	return q, nil
}

func normalizeQueueBinding(binding QueueBinding) (QueueBinding, error) {
	binding.CoreEndpoint = strings.TrimRight(binding.CoreEndpoint, "/")
	binding.TargetInstance = strings.TrimRight(binding.TargetInstance, "/")
	if strings.TrimSpace(binding.CoreID) == "" || binding.WorkspaceID == "" || binding.ProjectID == "" ||
		!validEndpoint(binding.CoreEndpoint) || !validEndpoint(binding.TargetInstance) {
		return QueueBinding{}, errors.New("candidate queue requires a Core ID and endpoint, and a Multica endpoint, workspace ID and project ID")
	}
	if binding.TopicCreatedAtFrom != "" {
		from, err := time.Parse(time.RFC3339Nano, binding.TopicCreatedAtFrom)
		if err != nil {
			return QueueBinding{}, errors.New("topicCreatedAtFrom must be RFC 3339")
		}
		binding.TopicCreatedAtFrom = from.UTC().Format(time.RFC3339Nano)
	}
	return binding, nil
}

func lockQueuePath(path string) (*os.File, error) {
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = lock.Close()
		return nil, fmt.Errorf("lock exporter state: %w", err)
	}
	return lock, nil
}

func (q *CandidateQueue) open(ctx context.Context, path, legacyPath string) error {
	legacy, err := q.readLegacyState(legacyPath)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	dsn := url.URL{Scheme: "file", Path: path}
	q.db, err = sql.Open("sqlite", dsn.String())
	if err != nil {
		return err
	}
	q.db.SetMaxOpenConns(1)
	return q.transaction(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, candidateQueueSchema); err != nil {
			return err
		}
		if err := q.bind(ctx, tx, legacy); err != nil {
			return err
		}
		// Acquiring the process lock proves that every previous claim is abandoned.
		_, err := tx.ExecContext(ctx, "UPDATE candidate SET claim = '' WHERE claim <> ''")
		return err
	})
}

func (q *CandidateQueue) bind(ctx context.Context, tx *sql.Tx, legacy queueLegacyState) error {
	var saved QueueBinding
	var digest string
	err := tx.QueryRowContext(ctx, `
SELECT core_id, core_endpoint, target_instance, workspace_id, project_id, topic_created_from, legacy_digest
FROM queue_binding WHERE singleton = 1`).Scan(&saved.CoreID, &saved.CoreEndpoint, &saved.TargetInstance,
		&saved.WorkspaceID, &saved.ProjectID, &saved.TopicCreatedAtFrom, &digest)
	if err == nil {
		if saved != q.binding {
			return errors.New("candidate database belongs to a different source, target or Topic filter")
		}
		if legacy.digest != "" && digest != legacy.digest {
			return errors.New("legacy exporter state differs from the original import")
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	b := q.binding
	if _, err := tx.ExecContext(ctx, "INSERT INTO queue_binding VALUES (1, ?, ?, ?, ?, ?, ?, ?)",
		b.CoreID, b.CoreEndpoint, b.TargetInstance, b.WorkspaceID, b.ProjectID, b.TopicCreatedAtFrom, legacy.digest); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO discovery_checkpoint (kind, since) VALUES (?, ?), (?, ?)",
		TopicCandidate, discoveryInitialSince, IssueCandidate, discoveryInitialSince); err != nil {
		return err
	}
	if legacy.pending.ID != "" {
		_, err := tx.ExecContext(ctx, `
INSERT INTO candidate (kind, source_id, version, ready_at, intent_kind, intent_phase)
VALUES (?, ?, '', ?, ?, ?)`, legacy.pending.Kind, legacy.pending.ID, time.Now().UnixNano(), CardWrite, legacy.phase)
		return err
	}
	return nil
}

func (q *CandidateQueue) Close() error {
	if q.lock == nil {
		return nil
	}
	lock := q.lock
	q.lock = nil
	var err error
	if q.db != nil {
		err = q.db.Close()
	}
	if q.legacyLock != nil {
		err = errors.Join(err, q.legacyLock.Close())
	}
	return errors.Join(err, lock.Close())
}

func (q *CandidateQueue) transaction(ctx context.Context, run func(*sql.Tx) error) error {
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := run(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func validCandidateKind(kind string) bool {
	return kind == TopicCandidate || kind == IssueCandidate
}

func (c CandidateKey) valid() bool {
	return validCandidateKind(c.Kind) && c.ID != ""
}

func queueVersion(version time.Time) string {
	if version.IsZero() {
		return ""
	}
	return version.UTC().Format(queueTimestampLayout)
}

const upsertCandidateSQL = `
INSERT INTO candidate (kind, source_id, version, ready_at)
VALUES (?, ?, ?, ?)
ON CONFLICT (kind, source_id) DO UPDATE SET
    version = MAX(candidate.version, excluded.version),
    epoch = candidate.epoch + ?
WHERE excluded.version > candidate.version OR ? = 1`

func enqueueCandidate(ctx context.Context, tx *sql.Tx, c Candidate, now time.Time, force int) error {
	if !c.CandidateKey.valid() {
		return errors.New("invalid candidate key")
	}
	_, err := tx.ExecContext(ctx, upsertCandidateSQL, c.Kind, c.ID, queueVersion(c.Version), now.UnixNano(), force, force)
	return err
}

// Enqueue ensures that work exists, including a parent required by a child.
// A duplicate or newer discovery preserves an existing candidate's retry time.
func (q *CandidateQueue) Enqueue(ctx context.Context, candidate Candidate) error {
	return q.enqueue(ctx, candidate, time.Now())
}

func (q *CandidateQueue) enqueue(ctx context.Context, candidate Candidate, readyAt time.Time) error {
	return q.transaction(ctx, func(tx *sql.Tx) error {
		return enqueueCandidate(ctx, tx, candidate, readyAt, 0)
	})
}

// Requeue schedules a bounded set again even at the same business version,
// such as children of a rebuilt parent. A running claim cannot consume it.
func (q *CandidateQueue) Requeue(ctx context.Context, candidates []Candidate) error {
	return q.requeue(ctx, candidates, time.Now())
}

func (q *CandidateQueue) requeue(ctx context.Context, candidates []Candidate, readyAt time.Time) error {
	return q.transaction(ctx, func(tx *sql.Tx) error {
		for _, candidate := range candidates {
			if err := enqueueCandidate(ctx, tx, candidate, readyAt, 1); err != nil {
				return err
			}
		}
		return nil
	})
}

// ClaimDue takes the oldest eligible candidate. It returns nil when all work
// is claimed or delayed. Resolve each claim with Complete or Retry.
func (q *CandidateQueue) ClaimDue(ctx context.Context, now time.Time) (*CandidateClaim, error) {
	var claim *CandidateClaim
	err := q.transaction(ctx, func(tx *sql.Tx) error {
		c := CandidateClaim{token: rand.Text()}
		var version string
		err := tx.QueryRowContext(ctx, `
UPDATE candidate SET claim = ?
WHERE (kind, source_id) = (
    SELECT kind, source_id FROM candidate
    WHERE claim = '' AND ready_at <= ?
    ORDER BY ready_at, kind DESC, source_id LIMIT 1
)
RETURNING kind, source_id, version, epoch, attempts, intent_kind, intent_phase, report_id`, c.token, now.UnixNano()).
			Scan(&c.Kind, &c.ID, &version, &c.epoch, &c.Attempts, &c.Intent.Kind, &c.Intent.Phase, &c.Intent.ReportID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if version != "" {
			c.Version, err = time.Parse(queueTimestampLayout, version)
			if err != nil {
				return err
			}
		}
		claim = &c
		return nil
	})
	if err != nil {
		return nil, err
	}
	return claim, nil
}

// Complete releases the claim and deletes the row if the confirmed version and
// claim epoch cover the queued work. Its bool reports whether a row was removed.
func (q *CandidateQueue) Complete(ctx context.Context, claim CandidateClaim, processedVersion time.Time) (bool, error) {
	if processedVersion.Before(claim.Version) {
		return false, errors.New("processed version is older than the claimed candidate")
	}
	var removed bool
	err := q.transaction(ctx, func(tx *sql.Tx) error {
		var version, intent string
		var epoch int64
		err := tx.QueryRowContext(ctx, `
SELECT version, epoch, intent_kind FROM candidate WHERE kind = ? AND source_id = ? AND claim = ? AND claim <> ''`,
			claim.Kind, claim.ID, claim.token).Scan(&version, &epoch, &intent)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrCandidateClaimLost
		}
		if err != nil {
			return err
		}
		if intent != "" {
			return ErrCandidateIntentPending
		}
		if version <= queueVersion(processedVersion) && epoch == claim.epoch {
			_, err := tx.ExecContext(ctx, "DELETE FROM candidate WHERE kind = ? AND source_id = ?", claim.Kind, claim.ID)
			removed = err == nil
			return err
		}
		_, err = tx.ExecContext(ctx, `
UPDATE candidate SET claim = '', attempts = 0, failure_stage = '', failure_category = '', ready_at = ?
WHERE kind = ? AND source_id = ?`, time.Now().UnixNano(), claim.Kind, claim.ID)
		return err
	})
	return removed && err == nil, err
}

// Retry releases a claim with bounded exponential backoff. Stage and category
// are short, non-sensitive codes owned by the caller, never raw errors.
func (q *CandidateQueue) Retry(ctx context.Context, claim CandidateClaim, now time.Time, stage, category string) (time.Time, error) {
	if !queueFailureCode(stage) || !queueFailureCode(category) {
		return time.Time{}, errors.New("invalid candidate failure stage or category")
	}
	delay := min(time.Second<<min(max(claim.Attempts, 0), 9), 5*time.Minute)
	next := now.Add(delay)
	result, err := q.db.ExecContext(ctx, `
UPDATE candidate SET claim = '', attempts = MIN(attempts + 1, 10), failure_stage = ?, failure_category = ?, ready_at = ?
WHERE kind = ? AND source_id = ? AND claim = ? AND claim <> ''`,
		stage, category, next.UnixNano(), claim.Kind, claim.ID, claim.token)
	if err := requireCandidateClaim(result, err); err != nil {
		return time.Time{}, err
	}
	return next, nil
}

func queueFailureCode(code string) bool {
	if len(code) == 0 || len(code) > 48 {
		return false
	}
	for _, character := range code {
		if (character < 'a' || character > 'z') && (character < '0' || character > '9') && character != '_' && character != '-' {
			return false
		}
	}
	return true
}

func requireCandidateClaim(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count == 0 {
		return ErrCandidateClaimLost
	}
	return err
}
